package model

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ModelPricingOverrideOriginAdmin         = "admin"
	ModelPricingOverrideOriginLegacyOption  = "legacy_option"
	ModelPricingOverrideOriginModelMetadata = "model_metadata"
	ModelPricingOverrideOriginChannelImport = "channel_import"

	modelPricingOverrideMigrationVersionKey = "ModelPricingOverrideMigrationVersion"
	modelPricingOverrideMigrationVersion    = 1
	PricingRuntimeRevisionOptionKey         = "PricingRuntimeRevision"
)

var loadedPricingRuntimeRevision atomic.Int64

// ModelPricingOverride is the single persisted source of manual model pricing.
// The row's existence means official pricing must not change this model's price.
// Phase B1 adds provenance/version/hash fields without cutting over readers.
type ModelPricingOverride struct {
	ID                   int64  `json:"id" gorm:"primary_key"`
	ModelName            string `json:"model_name" gorm:"type:varchar(191);uniqueIndex"`
	PricingConfig        string `json:"pricing_config" gorm:"type:text"`
	ConfigHash           string `json:"config_hash" gorm:"type:varchar(128);index"`
	Origin               string `json:"origin" gorm:"type:varchar(32);index"`
	Actor                string `json:"actor" gorm:"type:varchar(128);index"`
	ChannelID            *int   `json:"channel_id,omitempty" gorm:"index"`
	CandidateHash        string `json:"candidate_hash" gorm:"type:varchar(128);index"`
	Version              int64  `json:"version" gorm:"not null;default:1"`
	ReviewedOfficialHash string `json:"reviewed_official_hash" gorm:"type:varchar(64);index"`
	ReviewedOfficialAt   int64  `json:"reviewed_official_at" gorm:"bigint;index"`
	CreatedAt            int64  `json:"created_at" gorm:"bigint;index"`
	UpdatedAt            int64  `json:"updated_at" gorm:"bigint;index"`
}

func (item *ModelPricingOverride) BeforeCreate(_ *gorm.DB) error {
	now := common.GetTimestamp()
	if item.CreatedAt == 0 {
		item.CreatedAt = now
	}
	if item.UpdatedAt == 0 {
		item.UpdatedAt = now
	}
	if item.Version == 0 {
		item.Version = 1
	}
	return nil
}

func (item *ModelPricingOverride) BeforeUpdate(_ *gorm.DB) error {
	item.UpdatedAt = common.GetTimestamp()
	return nil
}

func GetAllModelPricingOverrides() ([]ModelPricingOverride, error) {
	var overrides []ModelPricingOverride
	err := DB.Order("model_name ASC").Find(&overrides).Error
	return overrides, err
}

func GetModelPricingOverridesByNames(modelNames []string) (map[string]ModelPricingOverride, error) {
	result := make(map[string]ModelPricingOverride)
	modelNames = normalizeLookupValues(modelNames)
	if len(modelNames) == 0 {
		return result, nil
	}
	var overrides []ModelPricingOverride
	if err := DB.Where("model_name IN ?", modelNames).Find(&overrides).Error; err != nil {
		return nil, err
	}
	for _, item := range overrides {
		result[item.ModelName] = item
	}
	return result, nil
}

func UpsertModelPricingOverrideTx(tx *gorm.DB, modelName string, cfg ModelPricingConfig, origin string) error {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return fmt.Errorf("model name is required")
	}
	if origin == "" {
		origin = ModelPricingOverrideOriginAdmin
	}
	payload, err := common.Marshal(cfg)
	if err != nil {
		return err
	}
	now := common.GetTimestamp()
	item := ModelPricingOverride{
		ModelName:            modelName,
		PricingConfig:        string(payload),
		Origin:               origin,
		ReviewedOfficialHash: "",
		ReviewedOfficialAt:   0,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "model_name"}},
		DoUpdates: clause.Assignments(map[string]any{
			"pricing_config":         item.PricingConfig,
			"origin":                 item.Origin,
			"reviewed_official_hash": "",
			"reviewed_official_at":   0,
			"updated_at":             now,
		}),
	}).Create(&item).Error
}

func ReviewModelPricingOverrideTx(tx *gorm.DB, modelName string, officialHash string) error {
	modelName = strings.TrimSpace(modelName)
	officialHash = strings.TrimSpace(officialHash)
	if modelName == "" || officialHash == "" {
		return fmt.Errorf("model name and official pricing hash are required")
	}
	return tx.Model(&ModelPricingOverride{}).
		Where("model_name = ?", modelName).
		Updates(map[string]any{
			"reviewed_official_hash": officialHash,
			"reviewed_official_at":   common.GetTimestamp(),
			"updated_at":             common.GetTimestamp(),
		}).Error
}

func DeleteModelPricingOverridesTx(tx *gorm.DB, modelNames []string) (int64, error) {
	modelNames = normalizeLookupValues(modelNames)
	if len(modelNames) == 0 {
		return 0, nil
	}
	result := tx.Where("model_name IN ?", modelNames).Delete(&ModelPricingOverride{})
	return result.RowsAffected, result.Error
}

// DeleteModelPricingOverridesByNames deletes overrides outside a transaction.
func DeleteModelPricingOverridesByNames(modelNames []string) (int64, error) {
	return DeleteModelPricingOverridesTx(DB, modelNames)
}


func LoadManualPricingOverridesIntoRuntime() error {
	overrides, err := GetAllModelPricingOverrides()
	if err != nil {
		return err
	}
	entries := make(map[string]ratio_setting.ModelMetadataPricingValues, len(overrides))
	for _, item := range overrides {
		cfg, ok, err := ParseModelPricingConfig(item.PricingConfig)
		if err != nil {
			return fmt.Errorf("parse manual pricing override for %s: %w", item.ModelName, err)
		}
		if !ok {
			continue
		}
		values, hasValues := cfg.metadataValues()
		if hasValues {
			entries[item.ModelName] = values
		}
	}
	ratio_setting.ReplaceModelMetadataPricing(entries)
	return nil
}

func RefreshPricingRuntime() error {
	migrationCompleted, err := modelPricingOverrideMigrationCompleted()
	if err != nil {
		return err
	}
	if migrationCompleted {
		ratio_setting.ResetFallbackPricingToDefaults()
	}
	if err := LoadActiveOfficialPricingIntoRuntime(); err != nil {
		return err
	}
	if err := LoadManualPricingOverridesIntoRuntime(); err != nil {
		return err
	}
	RefreshPricing()
	revision, err := GetPricingRuntimeRevision()
	if err != nil {
		return err
	}
	loadedPricingRuntimeRevision.Store(revision)
	// Shadow generation is best-effort and non-authoritative. Failure must not
	// roll back the legacy map load used by current billing readers.
	if _, shadowErr := RebuildAndPublishShadowPricingGeneration(); shadowErr != nil {
		common.SysLog(fmt.Sprintf("shadow pricing generation rebuild skipped: %v", shadowErr))
	}
	return nil
}

func ReloadPricingRuntimeIfRevisionChanged() error {
	revision, err := GetPricingRuntimeRevision()
	if err != nil {
		return err
	}
	if revision == loadedPricingRuntimeRevision.Load() {
		return nil
	}
	return RefreshPricingRuntime()
}

// MarkPricingRuntimeLoadedRevision advances the process-local loaded revision
// only after a successful generation publish/recovery.
func MarkPricingRuntimeLoadedRevision(revision int64) error {
	if revision < 0 {
		return fmt.Errorf("revision must be non-negative")
	}
	loadedPricingRuntimeRevision.Store(revision)
	return nil
}

func GetPricingRuntimeRevision() (int64, error) {
	state, err := GetPricingRuntimeState()
	if err != nil {
		return 0, err
	}
	return state.Revision, nil
}

// BumpPricingRuntimeRevisionTx atomically increments the singleton integer
// revision using a primary-DB update (not wall-clock UnixNano). All official,
// local, channel-import, and cleanup writers must share this counter.
func BumpPricingRuntimeRevisionTx(tx *gorm.DB) (int64, error) {
	if tx == nil {
		return 0, fmt.Errorf("transaction is required")
	}
	if _, err := ensurePricingRuntimeStateRowTx(tx); err != nil {
		return 0, err
	}
	now := common.GetTimestamp()
	result := tx.Exec(
		"UPDATE pricing_runtime_state SET revision = revision + 1, updated_at = ? WHERE id = ?",
		now,
		PricingRuntimeStateSingletonID,
	)
	if result.Error != nil {
		return 0, result.Error
	}
	if result.RowsAffected == 0 {
		return 0, fmt.Errorf("pricing runtime state singleton missing")
	}
	var state PricingRuntimeState
	if err := tx.First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
		return 0, err
	}
	return state.Revision, nil
}

// CompareAndSwapPricingRuntimeRevisionTx increments only when the expected
// revision still matches. Used by generation activation CAS paths.
func CompareAndSwapPricingRuntimeRevisionTx(tx *gorm.DB, expected int64, activeSnapshotID string) (int64, bool, error) {
	if tx == nil {
		return 0, false, fmt.Errorf("transaction is required")
	}
	if _, err := ensurePricingRuntimeStateRowTx(tx); err != nil {
		return 0, false, err
	}
	now := common.GetTimestamp()
	updates := map[string]any{
		"revision":   gorm.Expr("revision + 1"),
		"updated_at": now,
	}
	if strings.TrimSpace(activeSnapshotID) != "" {
		updates["active_official_snapshot_id"] = strings.TrimSpace(activeSnapshotID)
	}
	result := tx.Model(&PricingRuntimeState{}).
		Where("id = ? AND revision = ?", PricingRuntimeStateSingletonID, expected).
		Updates(updates)
	if result.Error != nil {
		return 0, false, result.Error
	}
	if result.RowsAffected == 0 {
		return 0, false, nil
	}
	var state PricingRuntimeState
	if err := tx.First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
		return 0, false, err
	}
	return state.Revision, true, nil
}

func modelPricingOverrideMigrationCompleted() (bool, error) {
	var option Option
	if err := DB.Where("key = ?", modelPricingOverrideMigrationVersionKey).First(&option).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return false, nil
		}
		return false, err
	}
	version, err := strconv.Atoi(strings.TrimSpace(option.Value))
	if err != nil {
		return false, nil
	}
	return version >= modelPricingOverrideMigrationVersion, nil
}

func markModelPricingOverrideMigrationCompletedTx(tx *gorm.DB) error {
	option := Option{Key: modelPricingOverrideMigrationVersionKey}
	if err := tx.FirstOrCreate(&option, Option{Key: modelPricingOverrideMigrationVersionKey}).Error; err != nil {
		return err
	}
	option.Value = strconv.Itoa(modelPricingOverrideMigrationVersion)
	return tx.Save(&option).Error
}
