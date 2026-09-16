package model

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
)

const (
	NameRuleExact = iota
	NameRulePrefix
	NameRuleContains
	NameRuleSuffix

	// MetadataSourceLocal is the only metadata provenance. Official catalog never
	// owns registry display/operational fields.
	MetadataSourceLocal = "local"
)

type AuthorityLevel string

const (
	AuthorityLevelManual   AuthorityLevel = "manual"
	AuthorityLevelLocal    AuthorityLevel = "local"
	AuthorityLevelOfficial AuthorityLevel = "official"
	AuthorityLevelFallback AuthorityLevel = "fallback"
)

type BoundChannel struct {
	Name string `json:"name"`
	Type int    `json:"type"`
}

type Model struct {
	Id            int            `json:"id"`
	ModelName     string         `json:"model_name" gorm:"size:128;not null;uniqueIndex:uk_model_name_delete_at,priority:1"`
	Description   string         `json:"description,omitempty" gorm:"type:text"`
	Icon          string         `json:"icon,omitempty" gorm:"type:varchar(128)"`
	Tags          string         `json:"tags,omitempty" gorm:"type:varchar(255)"`
	VendorID      int            `json:"vendor_id,omitempty" gorm:"index"`
	Endpoints     string         `json:"endpoints,omitempty" gorm:"type:text"`
	PricingConfig string         `json:"pricing_config,omitempty" gorm:"type:text"`
	Status        int            `json:"status" gorm:"default:1"`
	SyncOfficial  int            `json:"-" gorm:"default:1"` // Legacy inert column; metadata is always local-owned.
	CreatedTime   int64          `json:"created_time" gorm:"bigint"`
	UpdatedTime   int64          `json:"updated_time" gorm:"bigint"`
	DeletedAt     gorm.DeletedAt `json:"-" gorm:"index;uniqueIndex:uk_model_name_delete_at,priority:2"`

	AuthorityLevel                 AuthorityLevel `json:"authority_level,omitempty" gorm:"-"`
	BoundChannels                  []BoundChannel `json:"bound_channels,omitempty" gorm:"-"`
	PricingAuthority               AuthorityLevel `json:"pricing_authority,omitempty" gorm:"-"`
	PricingOfficialStale           bool           `json:"pricing_official_stale,omitempty" gorm:"-"`
	PricingOfficialLastConfirmedAt int64          `json:"pricing_official_last_confirmed_at,omitempty" gorm:"-"`
	EnableGroups                   []string       `json:"enable_groups,omitempty" gorm:"-"`
	QuotaTypes                     []int          `json:"quota_types,omitempty" gorm:"-"`
	NameRule                       int            `json:"name_rule" gorm:"default:0"`

	MatchedModels []string `json:"matched_models,omitempty" gorm:"-"`
	MatchedCount  int      `json:"matched_count,omitempty" gorm:"-"`
}

func (mi *Model) ResolveAuthorityLevel() AuthorityLevel {
	if mi == nil {
		return AuthorityLevelFallback
	}
	if mi.AuthorityLevel != "" {
		return mi.AuthorityLevel
	}
	return AuthorityLevelLocal
}

// MetadataSource returns the fixed local provenance for registry metadata.
func (mi *Model) MetadataSource() string {
	return MetadataSourceLocal
}

// metadataContentHashPayload is the canonical local-owned metadata contract.
// Pricing projection, operational enrichments, timestamps, and sync_official
// are intentionally excluded so the hash is stable across those changes.
type metadataContentHashPayload struct {
	ModelName   string `json:"model_name"`
	Description string `json:"description"`
	Icon        string `json:"icon"`
	Tags        string `json:"tags"`
	VendorID    int    `json:"vendor_id"`
	Endpoints   string `json:"endpoints"`
	Status      int    `json:"status"`
	NameRule    int    `json:"name_rule"`
}

// MetadataContentHash returns a deterministic hash over local-owned metadata only.
func (mi *Model) MetadataContentHash() (string, error) {
	if mi == nil {
		return "", fmt.Errorf("cannot hash nil model metadata")
	}
	payload, err := common.Marshal(metadataContentHashPayload{
		ModelName:   mi.ModelName,
		Description: mi.Description,
		Icon:        mi.Icon,
		Tags:        mi.Tags,
		VendorID:    mi.VendorID,
		Endpoints:   mi.Endpoints,
		Status:      mi.Status,
		NameRule:    mi.NameRule,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum), nil
}

func (mi *Model) Insert() error {
	return mi.InsertTx(DB)
}

func (mi *Model) InsertTx(tx *gorm.DB) error {
	now := common.GetTimestamp()
	mi.CreatedTime = now
	mi.UpdatedTime = now

	// Preserve explicit draft/disabled status and force the legacy ownership
	// column inert for every new local registry row.
	originalStatus := mi.Status
	mi.SyncOfficial = 0

	if err := tx.Create(mi).Error; err != nil {
		return err
	}

	return tx.Model(&Model{}).Where("id = ?", mi.Id).Updates(map[string]interface{}{
		"status":        originalStatus,
		"sync_official": 0,
	}).Error
}

func IsModelNameDuplicated(id int, name string) (bool, error) {
	if name == "" {
		return false, nil
	}
	var cnt int64
	err := DB.Model(&Model{}).Where("model_name = ? AND id <> ?", name, id).Count(&cnt).Error
	return cnt > 0, err
}

func (mi *Model) Update() error {
	return mi.UpdateTx(DB)
}

func (mi *Model) UpdateTx(tx *gorm.DB) error {
	mi.UpdatedTime = common.GetTimestamp()
	// sync_official is a legacy inert column and cannot be changed through the
	// model metadata API. pricing_config remains a transient request/projection
	// field until the dedicated pricing API fully replaces the combined editor.
	return tx.Model(&Model{}).Where("id = ?", mi.Id).
		Select("model_name", "description", "icon", "tags", "vendor_id", "endpoints", "pricing_config", "status", "name_rule", "updated_time").
		Updates(mi).Error
}

func (mi *Model) Delete() error {
	return DB.Delete(mi).Error
}

func GetVendorModelCounts() (map[int64]int64, error) {
	var stats []struct {
		VendorID int64
		Count    int64
	}
	if err := DB.Model(&Model{}).
		Select("vendor_id as vendor_id, count(*) as count").
		Group("vendor_id").
		Scan(&stats).Error; err != nil {
		return nil, err
	}
	m := make(map[int64]int64, len(stats))
	for _, s := range stats {
		m[s.VendorID] = s.Count
	}
	return m, nil
}

func GetAllModels(offset int, limit int) ([]*Model, error) {
	var models []*Model
	err := DB.Order("id DESC").Offset(offset).Limit(limit).Find(&models).Error
	return models, err
}

// ListModelNames returns all non-deleted registry model names.
func ListModelNames() ([]string, error) {
	var names []string
	err := DB.Model(&Model{}).Distinct("model_name").Pluck("model_name", &names).Error
	return names, err
}

func GetBoundChannelsByModelsMap(modelNames []string) (map[string][]BoundChannel, error) {
	result := make(map[string][]BoundChannel)
	if len(modelNames) == 0 {
		return result, nil
	}
	type row struct {
		Model string
		Name  string
		Type  int
	}
	var rows []row
	err := DB.Table("channels").
		Select("abilities.model as model, channels.name as name, channels.type as type").
		Joins("JOIN abilities ON abilities.channel_id = channels.id").
		Where("abilities.model IN ? AND abilities.enabled = ?", modelNames, true).
		Distinct().
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		result[r.Model] = append(result[r.Model], BoundChannel{Name: r.Name, Type: r.Type})
	}
	return result, nil
}

func normalizeLookupValues(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		normalized = append(normalized, value)
	}
	return normalized
}

func GetPreferredModelOwnerChannelTypes(modelNames []string, groups []string) (map[string]int, error) {
	result := make(map[string]int)
	modelNames = normalizeLookupValues(modelNames)
	if len(modelNames) == 0 {
		return result, nil
	}

	type row struct {
		Model       string
		ChannelType int
	}
	var rows []row

	query := DB.Table("abilities").
		Select("abilities.model as model, channels.type as channel_type").
		Joins("JOIN channels ON abilities.channel_id = channels.id").
		Where("abilities.model IN ? AND abilities.enabled = ? AND channels.status = ?", modelNames, true, common.ChannelStatusEnabled).
		Order("COALESCE(abilities.priority, 0) DESC").
		Order("abilities.weight DESC").
		Order("abilities.channel_id ASC")

	groups = normalizeLookupValues(groups)
	if len(groups) > 0 {
		query = query.Where("abilities."+commonGroupCol+" IN ?", groups)
	}

	if err := query.Scan(&rows).Error; err != nil {
		return nil, err
	}

	for _, r := range rows {
		if _, ok := result[r.Model]; ok {
			continue
		}
		result[r.Model] = r.ChannelType
	}
	return result, nil
}

func SearchModels(keyword string, vendor string, offset int, limit int) ([]*Model, int64, error) {
	var models []*Model
	db := DB.Model(&Model{})
	if keyword != "" {
		like := "%" + keyword + "%"
		db = db.Where("model_name LIKE ? OR description LIKE ? OR tags LIKE ?", like, like, like)
	}
	if vendor != "" {
		if vid, err := strconv.Atoi(vendor); err == nil {
			db = db.Where("models.vendor_id = ?", vid)
		} else {
			db = db.Joins("JOIN vendors ON vendors.id = models.vendor_id").Where("vendors.name LIKE ?", "%"+vendor+"%")
		}
	}
	var total int64
	if err := db.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	if err := db.Order("models.id DESC").Offset(offset).Limit(limit).Find(&models).Error; err != nil {
		return nil, 0, err
	}
	return models, total, nil
}
