package model

import (
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
)

const (
	ModelPricingOverrideOriginAdmin         = "admin"
	ModelPricingOverrideOriginLegacyOption  = "legacy_option"
	ModelPricingOverrideOriginModelMetadata = "model_metadata"
	ModelPricingOverrideOriginChannelImport = "channel_import"

	ModelPricingRevisionReasonUpsert  = "upsert"
	ModelPricingRevisionReasonRestore = "restore"
	ModelPricingRevisionReasonMigrate = "migrate"

	modelPricingOverrideMigrationVersionKey = "ModelPricingOverrideMigrationVersion"
	modelPricingOverrideMigrationVersion    = 1
	PricingRuntimeRevisionOptionKey         = "PricingRuntimeRevision"
)

// ErrLocalPriceVersionConflict is returned when expected hash/version CAS fails.
var ErrLocalPriceVersionConflict = fmt.Errorf("local price version conflict")

// ErrAliasSpecificLocalPrice is returned when a write would create a new
// alias-specific current row instead of the canonical family snapshot.
var ErrAliasSpecificLocalPrice = fmt.Errorf("alias-specific local price rows are not allowed")

var loadedPricingRuntimeRevision atomic.Int64
var pricingRuntimeCompatibilityReady atomic.Bool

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

// LocalPriceWriteOptions controls CAS, provenance, and audit for one family write.
type LocalPriceWriteOptions struct {
	CanonicalModelID   string
	Config             ModelPricingConfig
	Origin             string
	Actor              string
	ChannelID          *int
	CandidateHash      string
	ExpectedConfigHash string
	ExpectedVersion    int64
	Reason             string
	// AllowSparse is only for legacy migration/test fixtures. Admin edit path
	// must leave this false so complete validation is enforced.
	AllowSparse bool
	// AllowAliasKey permits writing under a non-canonical alias key. Only the
	// migration-specific entry WriteLegacyAliasLocalPriceTx may set this; ordinary
	// writers must target the generation-bound canonical identity.
	AllowAliasKey bool
	// skipRevisionBump lets cutover bulk writers materialize many rows inside one
	// primary transaction that performs a single CAS +1 at the end. Unexported so
	// ordinary service/admin callers cannot bypass the single-bump contract; only
	// cutover helpers in this package set it via withCutoverRevisionDeferral.
	skipRevisionBump bool
	// auditPricingRevision is used when skipRevisionBump is true so immutable
	// audits still bind to the generation that will be committed by CAS.
	auditPricingRevision int64
}

// UpsertModelPricingOverrideTx writes a local price under modelName.
// Prefer WriteLocalCompletePriceTx for admin edit flow (canonical + complete + CAS + audit).
// This helper remains for migration/tests and may write historical alias keys via
// WriteLegacyAliasLocalPriceTx; ordinary admin writers must not use it to bypass
// the canonical boundary.
func UpsertModelPricingOverrideTx(tx *gorm.DB, modelName string, cfg ModelPricingConfig, origin string) error {
	_, err := WriteLegacyAliasLocalPriceTx(tx, LocalPriceWriteOptions{
		CanonicalModelID: modelName,
		Config:           cfg,
		Origin:           origin,
		Reason:           ModelPricingRevisionReasonUpsert,
		AllowSparse:      true,
	})
	return err
}

// WriteLegacyAliasLocalPriceTx is the migration-only entry that may read/write
// historical alias-keyed current rows. Ordinary admin/service writers must use
// WriteLocalCompletePriceTx, which rejects non-canonical keys.
func WriteLegacyAliasLocalPriceTx(tx *gorm.DB, opts LocalPriceWriteOptions) (*ModelPricingOverride, error) {
	opts.AllowAliasKey = true
	return WriteLocalCompletePriceTx(tx, opts)
}

// WriteLocalCompletePriceTx persists one current local price for a canonical family
// with immutable old/new audit and atomic pricing revision bump in the same tx.
// Expected hash/version CAS is evaluated before any no-op short-circuit so stale
// concurrent writers still fail closed. Unchanged content returns the current row
// without audit/revision writes.
func WriteLocalCompletePriceTx(tx *gorm.DB, opts LocalPriceWriteOptions) (*ModelPricingOverride, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction is required")
	}
	if err := lockModelRegistryAuthorityTx(tx, "local_pricing_write"); err != nil {
		return nil, err
	}
	if !opts.skipRevisionBump {
		if err := CheckPricingMaintenanceAvailabilityTx(tx, PricingMaintenancePurposeLocalPricing, "", ""); err != nil {
			return nil, err
		}
	}
	canonical := strings.TrimSpace(opts.CanonicalModelID)
	if canonical == "" {
		return nil, fmt.Errorf("canonical model id is required")
	}
	if !opts.AllowAliasKey {
		resolved, err := ResolveCanonicalModelIDTx(tx, canonical)
		if err != nil {
			return nil, err
		}
		if resolved != canonical {
			return nil, ErrAliasSpecificLocalPrice
		}
	}
	origin := strings.TrimSpace(opts.Origin)
	if origin == "" {
		origin = ModelPricingOverrideOriginAdmin
	}
	reason := strings.TrimSpace(opts.Reason)
	if reason == "" {
		reason = ModelPricingRevisionReasonUpsert
	}

	cfg := opts.Config
	var err error
	if opts.AllowSparse {
		if err := ValidateModelPricingConfigValue(cfg); err != nil {
			return nil, err
		}
		cfg = normalizeModelPricingConfig(cfg)
	} else {
		cfg, err = NormalizeCompleteModelPricingConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("incomplete local pricing for %s: %w", canonical, err)
		}
	}

	newHash, err := ModelPricingConfigHash(cfg)
	if err != nil {
		return nil, err
	}
	payload, err := common.Marshal(cfg)
	if err != nil {
		return nil, err
	}

	var existing ModelPricingOverride
	err = tx.Where("model_name = ?", canonical).First(&existing).Error
	if err != nil && err != gorm.ErrRecordNotFound {
		return nil, err
	}
	found := err == nil

	// CAS first: stale expected must fail even when the payload would no-op.
	if found {
		if opts.ExpectedVersion > 0 && existing.Version != opts.ExpectedVersion {
			return nil, ErrLocalPriceVersionConflict
		}
		if hash := strings.TrimSpace(opts.ExpectedConfigHash); hash != "" {
			currentHash := strings.TrimSpace(existing.ConfigHash)
			if currentHash == "" {
				oldCfg, ok, parseErr := ParseModelPricingConfig(existing.PricingConfig)
				if parseErr != nil {
					return nil, parseErr
				}
				if ok {
					currentHash, parseErr = ModelPricingConfigHash(oldCfg)
					if parseErr != nil {
						return nil, parseErr
					}
				}
			}
			if currentHash != hash {
				return nil, ErrLocalPriceVersionConflict
			}
		}
	} else if opts.ExpectedVersion > 0 || strings.TrimSpace(opts.ExpectedConfigHash) != "" {
		return nil, ErrLocalPriceVersionConflict
	}

	// No-op only after CAS: unchanged content must not write current/audit/revision.
	if found {
		currentHash := strings.TrimSpace(existing.ConfigHash)
		if currentHash == "" {
			if oldCfg, ok, parseErr := ParseModelPricingConfig(existing.PricingConfig); parseErr == nil && ok {
				if h, hashErr := ModelPricingConfigHash(oldCfg); hashErr == nil {
					currentHash = h
				}
			}
		}
		if currentHash == newHash {
			return &existing, nil
		}
		if oldCfg, ok, parseErr := ParseModelPricingConfig(existing.PricingConfig); parseErr == nil && ok {
			if ModelPricingConfigsEqual(oldCfg, cfg) {
				return &existing, nil
			}
		}
	}

	now := common.GetTimestamp()
	oldConfig := ""
	oldHash := ""
	version := int64(1)
	if found {
		oldConfig = existing.PricingConfig
		oldHash = strings.TrimSpace(existing.ConfigHash)
		if oldHash == "" {
			if oldCfg, ok, parseErr := ParseModelPricingConfig(oldConfig); parseErr == nil && ok {
				if h, hashErr := ModelPricingConfigHash(oldCfg); hashErr == nil {
					oldHash = h
				}
			}
		}
		version = existing.Version + 1
	}

	item := ModelPricingOverride{
		ModelName:     canonical,
		PricingConfig: string(payload),
		ConfigHash:    newHash,
		Origin:        origin,
		Actor:         strings.TrimSpace(opts.Actor),
		ChannelID:     opts.ChannelID,
		CandidateHash: strings.TrimSpace(opts.CandidateHash),
		Version:       version,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if found {
		item.ID = existing.ID
		item.CreatedAt = existing.CreatedAt
		item.ReviewedOfficialHash = existing.ReviewedOfficialHash
		item.ReviewedOfficialAt = existing.ReviewedOfficialAt
		result := tx.Model(&ModelPricingOverride{}).
			Where("id = ? AND version = ?", existing.ID, existing.Version).
			Updates(map[string]any{
				"pricing_config": item.PricingConfig,
				"config_hash":    item.ConfigHash,
				"origin":         item.Origin,
				"actor":          item.Actor,
				"channel_id":     item.ChannelID,
				"candidate_hash": item.CandidateHash,
				"version":        item.Version,
				"updated_at":     now,
			})
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected == 0 {
			return nil, ErrLocalPriceVersionConflict
		}
		var after ModelPricingOverride
		if err := tx.Where("id = ?", existing.ID).First(&after).Error; err != nil {
			return nil, err
		}
		item = after
	} else {
		if err := tx.Create(&item).Error; err != nil {
			return nil, err
		}
	}

	var revision int64
	if opts.skipRevisionBump {
		revision = opts.auditPricingRevision
		if revision < 0 {
			return nil, fmt.Errorf("audit pricing revision must be non-negative when skipRevisionBump is set")
		}
	} else {
		var errBump error
		revision, errBump = BumpPricingRuntimeRevisionTx(tx)
		if errBump != nil {
			return nil, errBump
		}
	}
	audit := ModelPricingRevision{
		CanonicalModelID: canonical,
		PricingRevision:  revision,
		OldConfig:        oldConfig,
		NewConfig:        string(payload),
		OldConfigHash:    oldHash,
		NewConfigHash:    newHash,
		Origin:           origin,
		Actor:            strings.TrimSpace(opts.Actor),
		ChannelID:        opts.ChannelID,
		CandidateHash:    strings.TrimSpace(opts.CandidateHash),
		Reason:           reason,
		CreatedAt:        now,
	}
	if err := tx.Create(&audit).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

// DeleteLocalCompletePriceTx deletes the canonical family local price, writes an
// immutable restore audit row, and bumps the pricing revision in the same tx.
func DeleteLocalCompletePriceTx(tx *gorm.DB, canonicalModelID string, actor string, expectedConfigHash string, expectedVersion int64) (int64, error) {
	if tx == nil {
		return 0, fmt.Errorf("transaction is required")
	}
	if err := lockModelRegistryAuthorityTx(tx, "local_pricing_delete"); err != nil {
		return 0, err
	}
	if err := CheckPricingMaintenanceAvailabilityTx(tx, PricingMaintenancePurposeLocalPricing, "", ""); err != nil {
		return 0, err
	}
	canonical := strings.TrimSpace(canonicalModelID)
	if canonical == "" {
		return 0, fmt.Errorf("canonical model id is required")
	}
	var existing ModelPricingOverride
	err := tx.Where("model_name = ?", canonical).First(&existing).Error
	if err == gorm.ErrRecordNotFound {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if expectedVersion > 0 && existing.Version != expectedVersion {
		return 0, ErrLocalPriceVersionConflict
	}
	if hash := strings.TrimSpace(expectedConfigHash); hash != "" {
		currentHash := strings.TrimSpace(existing.ConfigHash)
		if currentHash == "" {
			if cfg, ok, parseErr := ParseModelPricingConfig(existing.PricingConfig); parseErr == nil && ok {
				currentHash, _ = ModelPricingConfigHash(cfg)
			}
		}
		if currentHash != hash {
			return 0, ErrLocalPriceVersionConflict
		}
	}

	result := tx.Where("id = ? AND version = ?", existing.ID, existing.Version).Delete(&ModelPricingOverride{})
	if result.Error != nil {
		return 0, result.Error
	}
	if result.RowsAffected == 0 {
		return 0, ErrLocalPriceVersionConflict
	}

	revision, err := BumpPricingRuntimeRevisionTx(tx)
	if err != nil {
		return 0, err
	}
	oldHash := strings.TrimSpace(existing.ConfigHash)
	if oldHash == "" {
		if cfg, ok, parseErr := ParseModelPricingConfig(existing.PricingConfig); parseErr == nil && ok {
			oldHash, _ = ModelPricingConfigHash(cfg)
		}
	}
	audit := ModelPricingRevision{
		CanonicalModelID: canonical,
		PricingRevision:  revision,
		OldConfig:        existing.PricingConfig,
		NewConfig:        "",
		OldConfigHash:    oldHash,
		NewConfigHash:    "",
		Origin:           existing.Origin,
		Actor:            strings.TrimSpace(actor),
		Reason:           ModelPricingRevisionReasonRestore,
		CreatedAt:        common.GetTimestamp(),
	}
	if err := tx.Create(&audit).Error; err != nil {
		return 0, err
	}
	return result.RowsAffected, nil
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
	if tx == nil {
		return 0, fmt.Errorf("transaction is required")
	}
	if err := lockModelRegistryAuthorityTx(tx, "local_pricing_bulk_delete"); err != nil {
		return 0, err
	}
	if err := CheckPricingMaintenanceAvailabilityTx(tx, PricingMaintenancePurposeLocalPricing, "", ""); err != nil {
		return 0, err
	}
	modelNames = normalizeLookupValues(modelNames)
	if len(modelNames) == 0 {
		return 0, nil
	}
	// Bulk path used by cleanup/tests: no per-row CAS. Family restore with audit
	// uses DeleteLocalCompletePriceTx from the admin Save path.
	result := tx.Where("model_name IN ?", modelNames).Delete(&ModelPricingOverride{})
	return result.RowsAffected, result.Error
}

// DeleteModelPricingOverridesByNames deletes overrides outside a transaction.
func DeleteModelPricingOverridesByNames(modelNames []string) (deleted int64, err error) {
	err = DB.Transaction(func(tx *gorm.DB) error {
		var txErr error
		deleted, txErr = DeleteModelPricingOverridesTx(tx, modelNames)
		return txErr
	})
	return deleted, err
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
	pricingRuntimeCompatibilityReady.Store(false)
	gen, err := BuildShadowPricingGeneration()
	if err != nil {
		return err
	}
	if err := PublishShadowPricingGeneration(gen); err != nil {
		return err
	}

	// The published generation is the sole runtime pricing authority. Legacy
	// ratio_setting maps remain available only as migration/audit input and are
	// never refreshed during startup or ordinary runtime reloads.
	loadedPricingRuntimeRevision.Store(gen.Revision)
	pricingRuntimeCompatibilityReady.Store(true)
	return nil
}

func ReloadPricingRuntimeIfRevisionChanged() error {
	revision, err := GetPricingRuntimeRevision()
	if err != nil {
		return err
	}
	loaded := pricingruntime.Global.Load()
	if pricingRuntimeCompatibilityReady.Load() && loaded != nil && loaded.Revision == revision && revision == loadedPricingRuntimeRevision.Load() {
		return nil
	}
	return RefreshPricingRuntime()
}

// MarkPricingRuntimeLoadedRevision advances the process-local marker only after
// callers have completed authoritative publication for the supplied revision.
func MarkPricingRuntimeLoadedRevision(revision int64) error {
	if revision < 0 {
		return fmt.Errorf("revision must be non-negative")
	}
	loadedPricingRuntimeRevision.Store(revision)
	pricingRuntimeCompatibilityReady.Store(true)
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
