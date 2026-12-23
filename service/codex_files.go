package service

import (
	"bytes"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
	"github.com/tidwall/gjson"
)

type codexFile struct {
	Owner        string
	Model        string
	DownloadHash string
}

var codexFiles = sync.OnceValue(func() *cachex.HybridCache[codexFile] {
	return cachex.NewHybridCache[codexFile](cachex.HybridCacheConfig[codexFile]{
		Namespace:  "codex:native:files:v1",
		Redis:      common.RDB,
		RedisCodec: cachex.JSONCodec[codexFile]{},
		Memory: func() *hot.HotCache[string, codexFile] {
			return hot.NewHotCache[string, codexFile](hot.LRU, 10000).Build()
		},
	})
})

var codexFileIDPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,256}$`)

func validCodexFileID(id string) bool {
	return id != "." && id != ".." && codexFileIDPattern.MatchString(id)
}

func codexFileBinding(ctx *gin.Context, channelID int, key, baseURL string) codexFile {
	identity := fmt.Sprintf("%d:%d:%d:%s:%s", ctx.GetInt("id"), ctx.GetInt("token_id"), channelID, ctx.GetString("token_key"), baseURL)
	return codexFile{Owner: common.HmacSha256(identity, key)}
}

func (binding codexFile) lookup(id string, confirmed bool, downloadURL string) (codexFile, *types.NewAPIError) {
	file, found, err := codexFiles().Get(id)
	if err != nil {
		return codexFile{}, NewServiceTemporarilyUnavailableError(types.ErrorCodeQueryDataError)
	}
	wrongURL := downloadURL != "" && file.DownloadHash != common.HmacSha256(downloadURL, binding.Owner)
	if !found || file.Owner != binding.Owner || (confirmed && file.DownloadHash == "") || wrongURL {
		return codexFile{}, codexNativeError(http.StatusNotFound, "video_file_unavailable", "Codex file unavailable")
	}
	return file, nil
}

func (file codexFile) record(id string, data []byte) *types.NewAPIError {
	invalid := codexNativeError(http.StatusBadGateway, types.ErrorCodeBadResponse, "Invalid Codex file response")
	if id == "" {
		id = gjson.GetBytes(data, "file_id").Str
		if !validCodexFileID(id) || gjson.GetBytes(data, "upload_url").Str == "" {
			return invalid
		}
	} else {
		status := gjson.GetBytes(data, "status").String()
		if status == "retry" {
			return nil
		}
		downloadURL := gjson.GetBytes(data, "download_url").Str
		if status != "success" || downloadURL == "" {
			return invalid
		}
		file.DownloadHash = common.HmacSha256(downloadURL, file.Owner)
	}
	if err := codexFiles().SetWithTTL(id, file, 24*time.Hour); err != nil {
		return NewServiceTemporarilyUnavailableError(types.ErrorCodeUpdateDataError)
	}
	return nil
}

func CheckCodexFileReferences(ctx *gin.Context, storage common.BodyStorage) *types.NewAPIError {
	nativeID := CodexNativeChannelID()
	if nativeID <= 0 || !strings.HasPrefix(ctx.GetHeader("Content-Type"), "application/json") {
		return nil
	}
	body, err := storage.Bytes()
	if err != nil {
		return NewServiceTemporarilyUnavailableError(types.ErrorCodeReadRequestBodyFailed)
	}
	if !bytes.Contains(body, []byte("file_id")) && !bytes.Contains(body, []byte(`\u`)) && !bytes.Contains(body, []byte(":/")) && !bytes.Contains(body, []byte(`:\/`)) {
		return nil
	}
	ids := make(map[string]struct{})
	if !collectCodexFileReferences(gjson.ParseBytes(body), "", ids, 0, false) {
		return codexNativeError(http.StatusBadRequest, types.ErrorCodeInvalidRequest, "File reference limits exceeded")
	}
	if len(ids) == 0 {
		return nil
	}
	channelID := common.GetContextKeyInt(ctx, constant.ContextKeyChannelId)
	key := common.GetContextKeyString(ctx, constant.ContextKeyChannelKey)
	baseURL := common.GetContextKeyString(ctx, constant.ContextKeyChannelBaseUrl)
	binding := codexFileBinding(ctx, channelID, key, baseURL)
	for id := range ids {
		if !validCodexFileID(id) {
			if channelID == nativeID {
				return codexNativeError(http.StatusBadRequest, types.ErrorCodeInvalidRequest, "Invalid Codex file ID")
			}
			continue
		}
		file, found, err := codexFiles().Get(id)
		if err != nil {
			return NewServiceTemporarilyUnavailableError(types.ErrorCodeQueryDataError)
		}
		if !found && channelID != nativeID {
			continue
		}
		if !found || file.DownloadHash == "" || file.Owner != binding.Owner {
			return codexNativeError(http.StatusNotFound, "video_file_unavailable", "Codex file unavailable")
		}
	}
	return nil
}

func collectCodexFileReferences(value gjson.Result, field string, ids map[string]struct{}, depth int, prompt bool) bool {
	if depth > 96 {
		return false
	}
	if value.Type == gjson.String {
		raw := strings.TrimSpace(value.Str)
		if len(raw) >= len("sediment://") && strings.EqualFold(raw[:len("sediment://")], "sediment://") {
			switch field {
			case "text", "content", "output", "input", "prompt", "instructions", "description", "stdout", "stderr":
				return true
			}
			ids[strings.TrimSpace(raw[len("sediment://"):])] = struct{}{}
		} else if (field == "file_id" || field == "file_ids") && raw != "" {
			ids[raw] = struct{}{}
		}
		return len(ids) <= 32
	}
	if value.Type != gjson.JSON {
		return true
	}
	valid := true
	value.ForEach(func(key, child gjson.Result) bool {
		name := field
		if key.Type == gjson.String {
			name = key.String()
			if depth == 0 && (name == "metadata" || name == "client_metadata") {
				return true
			}
			if depth > 0 && !prompt {
				switch name {
				case "parameters", "input_schema", "schema", "arguments", "annotations":
					return true
				case "results":
					if value.Get("type").Str == "file_search_call" {
						return true
					}
				}
			}
		}
		valid = collectCodexFileReferences(child, name, ids, depth+1, prompt || depth == 0 && name == "prompt")
		return valid
	})
	return valid
}
