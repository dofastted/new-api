package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func CodexNativeChannelID() int {
	return common.GetEnvOrDefault("CODEX_NATIVE_CHANNEL_ID", 0)
}

type codexNativeOperation struct {
	path        string
	model       string
	method      string
	fileID      string
	downloadURL string
}

func codexNativeError(status int, code types.ErrorCode, message string) *types.NewAPIError {
	return types.NewOpenAIError(errors.New(message), code, status, types.ErrOptionWithSkipRetry())
}

func parseCodexNativeOperation(ctx *gin.Context, body []byte) (*codexNativeOperation, *types.NewAPIError) {
	invalid := codexNativeError(http.StatusBadRequest, types.ErrorCodeInvalidRequest, "Invalid Codex native request")
	var payload map[string]any
	if common.Unmarshal(body, &payload) != nil || payload == nil || payload["model"] != nil {
		return nil, invalid
	}
	if id := ctx.Param("file_id"); id != "" {
		if !validCodexFileID(id) || payload["file_id"] != nil || payload["download_url"] != nil {
			return nil, invalid
		}
		return &codexNativeOperation{path: "/files/" + id + "/uploaded", fileID: id}, nil
	}
	if strings.HasSuffix(ctx.FullPath(), "/files") {
		name, _ := payload["file_name"].(string)
		size, sizeErr := strconv.ParseUint(gjson.GetBytes(body, "file_size").Raw, 10, 64)
		if strings.TrimSpace(name) == "" || sizeErr != nil || size == 0 || payload["use_case"] != "codex" || payload["content_base64"] != nil {
			return nil, invalid
		}
		requested, _ := payload["codex_model"].(string)
		if _, present := payload["codex_model"]; present && strings.TrimSpace(requested) == "" {
			return nil, invalid
		}
		return &codexNativeOperation{path: "/files", model: requested}, nil
	}
	method, _ := payload["method"].(string)
	operation := &codexNativeOperation{path: "/ps/mcp", method: method}
	if payload["jsonrpc"] != "2.0" {
		return nil, invalid
	}
	switch method {
	case "notifications/initialized":
		if _, present := payload["id"]; present {
			return nil, invalid
		}
		return operation, nil
	case "initialize", "ping", "tools/list":
	case "tools/call":
		params, _ := payload["params"].(map[string]any)
		arguments, _ := params["arguments"].(map[string]any)
		switch params["name"] {
		case "video_understanding.get_metadata":
			path, _ := arguments["path"].(map[string]any)
			operation.fileID, _ = path["file_id"].(string)
			operation.downloadURL, _ = path["download_url"].(string)
			if operation.downloadURL == "" || arguments["source_ref"] != nil {
				return nil, invalid
			}
		case "video_understanding.video_view":
			reference, _ := arguments["source_ref"].(string)
			if !strings.HasPrefix(reference, "sediment://") || arguments["path"] != nil {
				return nil, invalid
			}
			operation.fileID = strings.TrimPrefix(reference, "sediment://")
		default:
			return nil, invalid
		}
		if !validCodexFileID(operation.fileID) {
			return nil, invalid
		}
	default:
		return nil, invalid
	}
	id := gjson.GetBytes(body, "id")
	if id.Type == gjson.String {
		return operation, nil
	}
	if _, err := strconv.ParseInt(id.Raw, 10, 64); err != nil {
		return nil, invalid
	}
	return operation, nil
}

func codexNativeQuota(ctx *gin.Context, group string) (bool, error) {
	settings, _ := common.GetContextKeyType[dto.UserSetting](ctx, constant.ContextKeyUserSetting)
	pref := common.NormalizeBillingPreference(settings.BillingPreference)
	wallet := common.GetContextKeyInt(ctx, constant.ContextKeyUserQuota) > 0
	if pref == "wallet_only" || (pref == "wallet_first" && wallet) {
		return wallet, nil
	}
	subscriptions, err := model.GetAllActiveUserSubscriptions(ctx.GetInt("id"))
	if err != nil {
		return false, err
	}
	for _, summary := range subscriptions {
		sub := summary.Subscription
		if !sub.ProviderGroups.Allows(group) {
			continue
		}
		if sub.AmountTotal <= 0 || sub.AmountUsed < sub.AmountTotal {
			return true, nil
		}
		if !sub.AllowWalletOverflow {
			wallet = false
		}
	}
	return pref != "subscription_only" && wallet, nil
}

func authorizeCodexNative(ctx *gin.Context, channel *model.Channel, requested string) *types.NewAPIError {
	denied := codexNativeError(http.StatusForbidden, types.ErrorCodeAccessDenied, "Codex native access denied")
	if selected := common.GetContextKeyString(ctx, constant.ContextKeyTokenSpecificChannelId); selected != "" && selected != strconv.Itoa(channel.Id) {
		return denied
	}
	group := common.GetContextKeyString(ctx, constant.ContextKeyUsingGroup)
	groups := []string{group}
	requireResponses := false
	if group == "auto" {
		var err error
		groups, requireResponses, err = model.CodexNativeAutoGroups()
		if err != nil {
			return NewServiceTemporarilyUnavailableError(types.ErrorCodeQueryDataError)
		}
		if requireResponses && !model.ChannelSupportsRequestPath(channel, "/v1/responses") {
			return denied
		}
		userGroup := common.GetContextKeyString(ctx, constant.ContextKeyUserGroup)
		groups = filterRouteAutoGroups(ctx, filterAutoGroupsByRequestFamily(ctx, filterAccessibleProviderGroups(ctx, userGroup, groups)))
	}
	limited := common.GetContextKeyBool(ctx, constant.ContextKeyTokenModelLimitEnabled)
	limits, _ := common.GetContextKeyType[map[string]bool](ctx, constant.ContextKeyTokenModelLimit)
	for _, candidate := range groups {
		if accessErr := ProviderGroupAccessError(ctx, candidate); accessErr != nil {
			return accessErr
		}
		models, err := model.CodexNativeModels(candidate, channel.Id, requireResponses)
		if err != nil {
			return NewServiceTemporarilyUnavailableError(types.ErrorCodeQueryDataError)
		}
		for _, name := range models {
			if (requested != "" && requested != name) || (limited && !limits[ratio_setting.FormatMatchingModelName(name)]) {
				continue
			}
			allowed, err := codexNativeQuota(ctx, candidate)
			if err != nil {
				return NewServiceTemporarilyUnavailableError(types.ErrorCodeQueryDataError)
			}
			if allowed {
				common.SetContextKey(ctx, constant.ContextKeyUsingGroup, candidate)
				common.SetContextKey(ctx, constant.ContextKeyChannelId, channel.Id)
				return nil
			}
			break
		}
	}
	return denied
}

func RelayCodexNative(ctx *gin.Context, body []byte) (int, []byte, *types.NewAPIError) {
	operation, apiErr := parseCodexNativeOperation(ctx, body)
	if apiErr != nil {
		return 0, nil, apiErr
	}
	channel, err := model.GetChannelById(CodexNativeChannelID(), true)
	if err != nil || channel.Type != constant.ChannelTypeOpenAI || channel.Status != common.ChannelStatusEnabled || IsChannelCircuitOpen(channel.Id) {
		return 0, nil, NewServiceTemporarilyUnavailableError(types.ErrorCodeGetChannelFailed)
	}
	if channel.ChannelInfo.IsMultiKey || strings.TrimSpace(channel.Key) == "" || channel.BaseURL == nil || !model.ChannelSupportsRequestPath(channel, ctx.Request.URL.Path) {
		return 0, nil, NewServiceTemporarilyUnavailableError(types.ErrorCodeGetChannelFailed)
	}
	baseURL := *channel.BaseURL
	endpoint, found, err := SelectChannelEndpoint(channel)
	if err != nil {
		return 0, nil, NewServiceTemporarilyUnavailableError(types.ErrorCodeGetChannelFailed)
	}
	if found {
		baseURL = endpoint.URL
	}
	base, err := url.Parse(strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1"))
	if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" || (base.Scheme != "https" && base.Scheme != "http") {
		return 0, nil, NewServiceTemporarilyUnavailableError(types.ErrorCodeGetChannelFailed)
	}
	file := codexFileBinding(ctx, channel.Id, channel.Key, baseURL)
	file.Model = operation.model
	if operation.fileID != "" {
		file, apiErr = file.lookup(operation.fileID, operation.method == "tools/call", operation.downloadURL)
		if apiErr != nil {
			return 0, nil, apiErr
		}
	}
	if file.Model == "" && (operation.path == "/files" || operation.fileID != "") && common.GetContextKeyBool(ctx, constant.ContextKeyTokenModelLimitEnabled) {
		return 0, nil, codexNativeError(http.StatusForbidden, types.ErrorCodeAccessDenied, "A model-limited token requires codex_model on file creation")
	}
	if apiErr := authorizeCodexNative(ctx, channel, file.Model); apiErr != nil {
		return 0, nil, apiErr
	}
	if !ChannelSlotAvailable(channel) {
		return 0, nil, codexNativeError(http.StatusTooManyRequests, "rate_limit_exceeded", ChannelRateLimitBusyMessage())
	}
	return operation.forward(ctx, channel, base.String(), body, file)
}

func (operation *codexNativeOperation) forward(ctx *gin.Context, channel *model.Channel, base string, body []byte, file codexFile) (int, []byte, *types.NewAPIError) {
	client, err := GetHttpClientWithProxy(channel.GetSetting().Proxy)
	if err != nil || client == nil {
		return 0, nil, NewServiceTemporarilyUnavailableError(types.ErrorCodeDoRequestFailed)
	}
	deadline, cancel := context.WithTimeout(ctx.Request.Context(), 90*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(deadline, http.MethodPost, base+"/v1/openai/backend-api"+operation.path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, NewServiceTemporarilyUnavailableError(types.ErrorCodeDoRequestFailed)
	}
	request.Header.Set("Authorization", "Bearer "+channel.Key)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	for _, header := range []string{"User-Agent", "Originator", "X-Session-Id", "Session-Id"} {
		if value := ctx.GetHeader(header); value != "" {
			request.Header.Set(header, value)
		}
	}
	upstream := *client
	upstream.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := upstream.Do(request)
	if err != nil {
		return 0, nil, codexNativeError(http.StatusBadGateway, types.ErrorCodeDoRequestFailed, "Codex gateway request failed")
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status == http.StatusAccepted && operation.method == "notifications/initialized" {
		return status, nil, nil
	}
	if status >= 400 {
		code := types.ErrorCode("codex_gateway_error")
		data, readErr := io.ReadAll(io.LimitReader(response.Body, 16<<10))
		if readErr == nil && gjson.ValidBytes(data) {
			switch upstreamCode := gjson.GetBytes(data, "error.code").String(); upstreamCode {
			case "video_file_unavailable", "video_request_failed", "codex_kernel_capability_unsupported", "file_registry_unavailable", "codex_kernel_unavailable":
				code = types.ErrorCode(upstreamCode)
			}
		}
		return 0, nil, codexNativeError(status, code, "Codex gateway rejected the request")
	}
	badReply := codexNativeError(http.StatusBadGateway, types.ErrorCodeBadResponse, "Invalid Codex gateway response")
	if status != http.StatusOK {
		return 0, nil, badReply
	}
	maxReply := int64(8 << 20)
	if operation.method == "tools/call" {
		maxReply = 65 << 20
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxReply+1))
	if err != nil || int64(len(data)) > maxReply || !gjson.ValidBytes(data) {
		return 0, nil, badReply
	}
	if operation.method != "" {
		id, replyID := gjson.GetBytes(body, "id"), gjson.GetBytes(data, "id")
		if gjson.GetBytes(data, "jsonrpc").String() != "2.0" || id.Type != replyID.Type || id.String() != replyID.String() {
			return 0, nil, badReply
		}
		if rpcError := gjson.GetBytes(data, "error"); rpcError.Exists() {
			code, err := strconv.ParseInt(rpcError.Get("code").Raw, 10, 32)
			if err != nil {
				return 0, nil, badReply
			}
			data, err = common.Marshal(gin.H{"jsonrpc": "2.0", "id": json.RawMessage(id.Raw), "error": gin.H{"code": code, "message": "Codex MCP request failed"}})
			if err != nil {
				return 0, nil, badReply
			}
		} else if !gjson.GetBytes(data, "result").Exists() {
			return 0, nil, badReply
		}
	} else if apiErr := file.record(operation.fileID, data); apiErr != nil {
		return 0, nil, apiErr
	}
	return status, data, nil
}
