package controller

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ModelMetaMutationRequest is the allowlisted public create/update body for
// registry metadata. Extra fields such as sync_official, authority_level, and
// runtime projections are ignored by design.
type ModelMetaMutationRequest struct {
	Id          int    `json:"id"`
	ModelName   string `json:"model_name"`
	Description string `json:"description"`
	Icon        string `json:"icon"`
	Tags        string `json:"tags"`
	VendorID    int    `json:"vendor_id"`
	Endpoints   string `json:"endpoints"`
	// PricingConfig is accepted only as a combined-editor pricing input and is
	// never treated as metadata provenance or included in content_hash.
	PricingConfig string `json:"pricing_config"`
	Status        int    `json:"status"`
	NameRule      int    `json:"name_rule"`
}

func (req ModelMetaMutationRequest) toModel() model.Model {
	return model.Model{
		Id:            req.Id,
		ModelName:     req.ModelName,
		Description:   req.Description,
		Icon:          req.Icon,
		Tags:          req.Tags,
		VendorID:      req.VendorID,
		Endpoints:     req.Endpoints,
		PricingConfig: req.PricingConfig,
		Status:        req.Status,
		NameRule:      req.NameRule,
	}
}

// ModelMetaResponse is the public metadata API contract. Pricing fields are a
// separate projection for editor compatibility and are not metadata provenance.
type ModelMetaResponse struct {
	Id             int                  `json:"id"`
	ModelName      string               `json:"model_name"`
	Description    string               `json:"description,omitempty"`
	Icon           string               `json:"icon,omitempty"`
	Tags           string               `json:"tags,omitempty"`
	VendorID       int                  `json:"vendor_id,omitempty"`
	Endpoints      string               `json:"endpoints,omitempty"`
	Status         int                  `json:"status"`
	Source         string               `json:"source"`
	AuthorityLevel model.AuthorityLevel `json:"authority_level"`
	ContentHash    string               `json:"content_hash"`
	CreatedTime    int64                `json:"created_time"`
	UpdatedTime    int64                `json:"updated_time"`
	NameRule       int                  `json:"name_rule"`

	PricingConfig                  string               `json:"pricing_config,omitempty"`
	PricingAuthority               model.AuthorityLevel `json:"pricing_authority,omitempty"`
	PricingOfficialStale           bool                 `json:"pricing_official_stale,omitempty"`
	PricingOfficialLastConfirmedAt int64                `json:"pricing_official_last_confirmed_at,omitempty"`

	BoundChannels []model.BoundChannel `json:"bound_channels,omitempty"`
	EnableGroups  []string             `json:"enable_groups,omitempty"`
	QuotaTypes    []int                `json:"quota_types,omitempty"`
	MatchedModels []string             `json:"matched_models,omitempty"`
	MatchedCount  int                  `json:"matched_count,omitempty"`
}

func buildModelMetaResponse(m *model.Model, persistedEndpoints string) (ModelMetaResponse, error) {
	if m == nil {
		return ModelMetaResponse{}, fmt.Errorf("cannot build model metadata response from nil model")
	}
	hashSource := *m
	hashSource.Endpoints = persistedEndpoints
	hash, err := hashSource.MetadataContentHash()
	if err != nil {
		return ModelMetaResponse{}, err
	}
	return ModelMetaResponse{
		Id:                             m.Id,
		ModelName:                      m.ModelName,
		Description:                    m.Description,
		Icon:                           m.Icon,
		Tags:                           m.Tags,
		VendorID:                       m.VendorID,
		Endpoints:                      m.Endpoints,
		Status:                         m.Status,
		Source:                         model.MetadataSourceLocal,
		AuthorityLevel:                 model.AuthorityLevelLocal,
		ContentHash:                    hash,
		CreatedTime:                    m.CreatedTime,
		UpdatedTime:                    m.UpdatedTime,
		NameRule:                       m.NameRule,
		PricingConfig:                  m.PricingConfig,
		PricingAuthority:               m.PricingAuthority,
		PricingOfficialStale:           m.PricingOfficialStale,
		PricingOfficialLastConfirmedAt: m.PricingOfficialLastConfirmedAt,
		BoundChannels:                  m.BoundChannels,
		EnableGroups:                   m.EnableGroups,
		QuotaTypes:                     m.QuotaTypes,
		MatchedModels:                  m.MatchedModels,
		MatchedCount:                   m.MatchedCount,
	}, nil
}

func enrichAndBuildModelMetaResponses(models []*model.Model) ([]ModelMetaResponse, error) {
	persistedEndpoints := make([]string, len(models))
	for i, m := range models {
		if m != nil {
			persistedEndpoints[i] = m.Endpoints
		}
	}
	if err := enrichModels(models); err != nil {
		return nil, err
	}
	out := make([]ModelMetaResponse, 0, len(models))
	for i, m := range models {
		item, err := buildModelMetaResponse(m, persistedEndpoints[i])
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func respondModelMeta(c *gin.Context, m *model.Model) {
	items, err := enrichAndBuildModelMetaResponses([]*model.Model{m})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, items[0])
}

// GetAllModelsMeta 获取模型列表（分页）
func GetAllModelsMeta(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	modelsMeta, err := model.GetAllModels(pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	items, err := enrichAndBuildModelMetaResponses(modelsMeta)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	var total int64
	model.DB.Model(&model.Model{}).Count(&total)

	vendorCounts, _ := model.GetVendorModelCounts()

	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, gin.H{
		"items":         items,
		"total":         total,
		"page":          pageInfo.GetPage(),
		"page_size":     pageInfo.GetPageSize(),
		"vendor_counts": vendorCounts,
	})
}

// SearchModelsMeta 搜索模型列表
func SearchModelsMeta(c *gin.Context) {
	keyword := c.Query("keyword")
	vendor := c.Query("vendor")
	pageInfo := common.GetPageQuery(c)

	modelsMeta, total, err := model.SearchModels(keyword, vendor, pageInfo.GetStartIdx(), pageInfo.GetPageSize())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	items, err := enrichAndBuildModelMetaResponses(modelsMeta)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(items)
	common.ApiSuccess(c, pageInfo)
}

// GetModelMeta 根据 ID 获取单条模型信息
func GetModelMeta(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	var m model.Model
	if err := model.DB.First(&m, id).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	respondModelMeta(c, &m)
}

func refreshModelMetadataPricing() error {
	if err := model.RefreshPricingRuntime(); err != nil {
		return fmt.Errorf("model metadata was committed, but pricing runtime refresh failed; automatic retry is pending: %w", err)
	}
	return nil
}

func buildModelMetadataPricingRequest(modelName string, rawConfig string, current *service.ModelPricingView) (service.ModelPricingBatchRequest, error) {
	cfg, valid, err := model.ParseModelPricingConfig(rawConfig)
	if err != nil {
		return service.ModelPricingBatchRequest{}, err
	}
	if current == nil {
		if !valid {
			return service.ModelPricingBatchRequest{}, nil
		}
		return service.ModelPricingBatchRequest{Upserts: []service.ModelPricingMutation{{ModelName: modelName, Config: cfg}}}, nil
	}
	if valid && reflect.DeepEqual(cfg, current.EffectiveConfig) {
		return service.ModelPricingBatchRequest{}, nil
	}
	if valid {
		return service.ModelPricingBatchRequest{Upserts: []service.ModelPricingMutation{{ModelName: modelName, Config: cfg}}}, nil
	}
	if current.Authority == model.AuthorityLevelManual {
		return service.ModelPricingBatchRequest{Restore: []string{modelName}}, nil
	}
	return service.ModelPricingBatchRequest{}, nil
}

func loadModelPricingViews(ctx context.Context) (map[string]service.ModelPricingView, error) {
	views, err := service.ListModelPricing(ctx)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]service.ModelPricingView, len(views))
	for _, view := range views {
		byName[view.ModelName] = view
	}
	return byName, nil
}

// CreateModelMeta 新建模型
func CreateModelMeta(c *gin.Context) {
	var req ModelMetaMutationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ApiError(c, err)
		return
	}
	m := req.toModel()
	if m.ModelName == "" {
		common.ApiErrorMsg(c, "模型名称不能为空")
		return
	}
	// 名称冲突检查
	if dup, err := model.IsModelNameDuplicated(0, m.ModelName); err != nil {
		common.ApiError(c, err)
		return
	} else if dup {
		common.ApiErrorMsg(c, "模型名称已存在")
		return
	}
	if err := model.ValidateModelPricingConfig(m.PricingConfig); err != nil {
		common.ApiErrorMsg(c, "模型定价配置无效: "+err.Error())
		return
	}

	pricingRequest, err := buildModelMetadataPricingRequest(m.ModelName, m.PricingConfig, nil)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	m.PricingConfig = ""
	if err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := m.InsertTx(tx); err != nil {
			return err
		}
		_, err := service.SaveModelPricingBatchTx(tx, pricingRequest)
		return err
	}); err != nil {
		common.ApiError(c, err)
		return
	}
	if err := refreshModelMetadataPricing(); err != nil {
		common.ApiError(c, err)
		return
	}
	respondModelMeta(c, &m)
}

// UpdateModelMeta 更新模型
func UpdateModelMeta(c *gin.Context) {
	statusOnly := c.Query("status_only") == "true"

	var req ModelMetaMutationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ApiError(c, err)
		return
	}
	if req.Id == 0 {
		common.ApiErrorMsg(c, "缺少模型 ID")
		return
	}

	if statusOnly {
		// 只更新状态，防止误清空其他字段；状态与 provenance 时间戳原子写入。
		updatedTime := common.GetTimestamp()
		if err := model.DB.Model(&model.Model{}).Where("id = ?", req.Id).Updates(map[string]interface{}{
			"status":       req.Status,
			"updated_time": updatedTime,
		}).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		if err := refreshModelMetadataPricing(); err != nil {
			common.ApiError(c, err)
			return
		}
		var updated model.Model
		if err := model.DB.First(&updated, req.Id).Error; err != nil {
			common.ApiError(c, err)
			return
		}
		respondModelMeta(c, &updated)
		return
	}

	m := req.toModel()
	if dup, err := model.IsModelNameDuplicated(m.Id, m.ModelName); err != nil {
		common.ApiError(c, err)
		return
	} else if dup {
		common.ApiErrorMsg(c, "模型名称已存在")
		return
	}
	if err := model.ValidateModelPricingConfig(m.PricingConfig); err != nil {
		common.ApiErrorMsg(c, "模型定价配置无效: "+err.Error())
		return
	}

	var existing model.Model
	if err := model.DB.First(&existing, m.Id).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	pricingViews, err := loadModelPricingViews(c.Request.Context())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	current, hasCurrent := pricingViews[existing.ModelName]
	var currentPtr *service.ModelPricingView
	if hasCurrent {
		currentPtr = &current
	}
	incomingPricingConfig := m.PricingConfig
	pricingRequest, err := buildModelMetadataPricingRequest(m.ModelName, incomingPricingConfig, currentPtr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if existing.ModelName != m.ModelName {
		pricingRequest.Restore = append(pricingRequest.Restore, existing.ModelName)
		cfg, valid, err := model.ParseModelPricingConfig(incomingPricingConfig)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if valid {
			pricingRequest.Upserts = []service.ModelPricingMutation{{ModelName: m.ModelName, Config: cfg}}
		}
	}
	// Keep legacy models.pricing_config column untouched by pricing projection edits.
	m.PricingConfig = existing.PricingConfig

	if err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := m.UpdateTx(tx); err != nil {
			return err
		}
		_, err := service.SaveModelPricingBatchTx(tx, pricingRequest)
		return err
	}); err != nil {
		common.ApiError(c, err)
		return
	}
	if err := refreshModelMetadataPricing(); err != nil {
		common.ApiError(c, err)
		return
	}
	// Reload so response timestamps/hash match persisted local metadata.
	var updated model.Model
	if err := model.DB.First(&updated, m.Id).Error; err != nil {
		common.ApiError(c, err)
		return
	}
	respondModelMeta(c, &updated)
}

// DeleteModelMeta 删除模型。
// Official-discovered registry rows write a canonical suppression tombstone in
// the same transaction so later catalog activation cannot recreate the draft.
// Official prices, aliases, abilities, channels, and logs are never deleted.
func DeleteModelMeta(c *gin.Context) {
	idStr := c.Param("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	actor := c.GetString("username")
	if actor == "" {
		actor = "admin"
	}
	var deletedModel model.Model
	var suppressed bool
	var canonical string
	if err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&deletedModel, id).Error; err != nil {
			return err
		}
		var resolveErr error
		canonical, resolveErr = model.ResolveCanonicalModelID(deletedModel.ModelName)
		if resolveErr != nil {
			return resolveErr
		}
		var delErr error
		suppressed, delErr = model.DeleteModelRegistryWithOptionalSuppression(tx, &deletedModel, actor, "admin_delete")
		if delErr != nil {
			return delErr
		}
		// Clear local price override only; official catalog price remains.
		_, err := service.SaveModelPricingBatchTx(tx, service.ModelPricingBatchRequest{
			Restore: []string{deletedModel.ModelName},
		})
		return err
	}); err != nil {
		common.ApiError(c, err)
		return
	}
	if err := refreshModelMetadataPricing(); err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{
		"suppressed":         suppressed,
		"model_name":         deletedModel.ModelName,
		"canonical_model_id": canonical,
	})
}

// enrichModels 批量填充附加信息：端点、渠道、分组、计费类型，避免 N+1 查询
func enrichModels(models []*model.Model) error {
	if len(models) == 0 {
		return nil
	}
	pricingViews, err := loadModelPricingViews(context.Background())
	if err != nil {
		return err
	}
	for _, m := range models {
		if m == nil {
			continue
		}
		m.AuthorityLevel = m.ResolveAuthorityLevel()
		view, ok := pricingViews[m.ModelName]
		if !ok {
			continue
		}
		payload, err := common.Marshal(view.EffectiveConfig)
		if err != nil {
			return err
		}
		m.PricingConfig = string(payload)
		m.PricingAuthority = view.Authority
		m.PricingOfficialStale = view.OfficialStale
		m.PricingOfficialLastConfirmedAt = view.OfficialLastConfirmedAt
	}

	// 1) 拆分精确与规则匹配
	exactNames := make([]string, 0)
	exactIdx := make(map[string][]int) // modelName -> indices in models
	ruleIndices := make([]int, 0)
	for i, m := range models {
		if m == nil {
			continue
		}
		if m.NameRule == model.NameRuleExact {
			exactNames = append(exactNames, m.ModelName)
			exactIdx[m.ModelName] = append(exactIdx[m.ModelName], i)
		} else {
			ruleIndices = append(ruleIndices, i)
		}
	}

	// 2) 批量查询精确模型的绑定渠道
	channelsByModel, _ := model.GetBoundChannelsByModelsMap(exactNames)

	// 3) 精确模型：端点从缓存、渠道批量映射、分组/计费类型从缓存
	for name, indices := range exactIdx {
		chs := channelsByModel[name]
		for _, idx := range indices {
			mm := models[idx]
			if mm.Endpoints == "" {
				eps := model.GetModelSupportEndpointTypes(mm.ModelName)
				if b, err := common.Marshal(eps); err == nil {
					mm.Endpoints = string(b)
				}
			}
			mm.BoundChannels = chs
			mm.EnableGroups = model.GetModelEnableGroups(mm.ModelName)
			mm.QuotaTypes = model.GetModelQuotaTypes(mm.ModelName)
		}
	}

	if len(ruleIndices) == 0 {
		return nil
	}

	// 4) 一次性读取定价缓存，内存匹配所有规则模型
	pricings := model.GetPricing()

	// 为全部规则模型收集匹配名集合、端点并集、分组并集、配额集合
	matchedNamesByIdx := make(map[int][]string)
	endpointSetByIdx := make(map[int]map[constant.EndpointType]struct{})
	groupSetByIdx := make(map[int]map[string]struct{})
	quotaSetByIdx := make(map[int]map[int]struct{})

	for _, p := range pricings {
		for _, idx := range ruleIndices {
			mm := models[idx]
			var matched bool
			switch mm.NameRule {
			case model.NameRulePrefix:
				matched = strings.HasPrefix(p.ModelName, mm.ModelName)
			case model.NameRuleSuffix:
				matched = strings.HasSuffix(p.ModelName, mm.ModelName)
			case model.NameRuleContains:
				matched = strings.Contains(p.ModelName, mm.ModelName)
			}
			if !matched {
				continue
			}
			matchedNamesByIdx[idx] = append(matchedNamesByIdx[idx], p.ModelName)

			es := endpointSetByIdx[idx]
			if es == nil {
				es = make(map[constant.EndpointType]struct{})
				endpointSetByIdx[idx] = es
			}
			for _, et := range p.SupportedEndpointTypes {
				es[et] = struct{}{}
			}

			gs := groupSetByIdx[idx]
			if gs == nil {
				gs = make(map[string]struct{})
				groupSetByIdx[idx] = gs
			}
			for _, g := range p.EnableGroup {
				gs[g] = struct{}{}
			}

			qs := quotaSetByIdx[idx]
			if qs == nil {
				qs = make(map[int]struct{})
				quotaSetByIdx[idx] = qs
			}
			qs[p.QuotaType] = struct{}{}
		}
	}

	// 5) 汇总所有匹配到的模型名称，批量查询一次渠道
	allMatchedSet := make(map[string]struct{})
	for _, names := range matchedNamesByIdx {
		for _, n := range names {
			allMatchedSet[n] = struct{}{}
		}
	}
	allMatched := make([]string, 0, len(allMatchedSet))
	for n := range allMatchedSet {
		allMatched = append(allMatched, n)
	}
	matchedChannelsByModel, _ := model.GetBoundChannelsByModelsMap(allMatched)

	// 6) 回填每个规则模型的并集信息
	for _, idx := range ruleIndices {
		mm := models[idx]

		// 端点并集 -> 序列化
		if es, ok := endpointSetByIdx[idx]; ok && mm.Endpoints == "" {
			eps := make([]constant.EndpointType, 0, len(es))
			for et := range es {
				eps = append(eps, et)
			}
			if b, err := common.Marshal(eps); err == nil {
				mm.Endpoints = string(b)
			}
		}

		// 分组并集
		if gs, ok := groupSetByIdx[idx]; ok {
			groups := make([]string, 0, len(gs))
			for g := range gs {
				groups = append(groups, g)
			}
			mm.EnableGroups = groups
		}

		// 配额类型集合（保持去重并排序）
		if qs, ok := quotaSetByIdx[idx]; ok {
			arr := make([]int, 0, len(qs))
			for k := range qs {
				arr = append(arr, k)
			}
			sort.Ints(arr)
			mm.QuotaTypes = arr
		}

		// 渠道并集
		names := matchedNamesByIdx[idx]
		channelSet := make(map[string]model.BoundChannel)
		for _, n := range names {
			for _, ch := range matchedChannelsByModel[n] {
				key := ch.Name + "_" + strconv.Itoa(ch.Type)
				channelSet[key] = ch
			}
		}
		if len(channelSet) > 0 {
			chs := make([]model.BoundChannel, 0, len(channelSet))
			for _, ch := range channelSet {
				chs = append(chs, ch)
			}
			mm.BoundChannels = chs
		}

		// 匹配信息
		mm.MatchedModels = names
		mm.MatchedCount = len(names)
	}
	return nil
}
