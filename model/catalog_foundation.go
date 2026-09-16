package model

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Catalog foundation tables (Phase B1).
// Additive only: production readers/writers still use active flags and legacy
// option revision until later phases cut over.

const (
	PricingRuntimeStateSingletonID int64 = 1

	CatalogSourceResultUnknown        = "unknown"
	CatalogSourceResultLegacy         = "legacy_backfill"
	CatalogSourceResultSourceDisabled = "source_disabled"
	CatalogSourceResultSucceeded      = "succeeded"
	CatalogSourceResultFailed         = "failed"
	CatalogSourceResultEmpty          = "empty"
	CatalogSourceResultSuspect        = "suspect"

	CatalogSyncRunStatusPending                 = "pending"
	CatalogSyncRunStatusFetching                = "fetching"
	CatalogSyncRunStatusValidated               = "validated"
	CatalogSyncRunStatusSuspect                 = "suspect"
	CatalogSyncRunStatusCommittedPublishPending = "committed_publish_pending"
	CatalogSyncRunStatusSucceeded               = "succeeded"
	CatalogSyncRunStatusSuperseded              = "superseded"
	CatalogSyncRunStatusFailed                  = "failed"

	CatalogAliasMatchExact   = "exact"
	CatalogAliasMatchPattern = "pattern"

	CatalogAliasSourceLegacyGemini   = "legacy_gemini_thinking"
	CatalogAliasSourceLegacyClaude   = "legacy_claude_compat"
	CatalogAliasSourceLegacyDeepSeek = "legacy_deepseek_compat"
	CatalogAliasSourceLocalSelf      = "local_self_canonical"
	CatalogAliasSourceOfficial       = "official"

	BillingModifierPolicySchemaV1 = 1

	// catalogFoundationMigrationOptionKey marks successful foundation backfill.
	// Schema AutoMigrate remains additive and re-runnable; this key only gates
	// one-time data backfill so we do not rewrite operator state.
	catalogFoundationMigrationOptionKey = "CatalogFoundationMigrationVersion"
	catalogFoundationMigrationVersion   = 1
)

// DefaultCatalogSourceProviders is the closed official source set, including Kimi.
// Service-layer descriptors must consume the same keys.
var DefaultCatalogSourceProviders = []string{
	"openai",
	"claude",
	"xai",
	"gemini",
	"glm",
	"deepseek",
	"kimi",
}

// CatalogSourceState is mutable operator/health state for one official provider.
type CatalogSourceState struct {
	Provider                string `json:"provider" gorm:"type:varchar(32);primaryKey"`
	Enabled                 bool   `json:"enabled" gorm:"index"`
	Version                 int64  `json:"version" gorm:"not null;default:1"`
	LastAttemptedAt         int64  `json:"last_attempted_at" gorm:"bigint;index"`
	LastSucceededAt         int64  `json:"last_succeeded_at" gorm:"bigint;index"`
	LastResult              string `json:"last_result" gorm:"type:varchar(64);index"`
	LastError               string `json:"last_error" gorm:"type:text"`
	LastSuccessCount        int    `json:"last_success_count"`
	LastSuccessContentHash  string `json:"last_success_content_hash" gorm:"type:varchar(128)"`
	ApprovedSuspectHash     string `json:"approved_suspect_hash" gorm:"type:varchar(128)"`
	ApprovedSuspectOldCount int    `json:"approved_suspect_old_count"`
	ApprovedSuspectNewCount int    `json:"approved_suspect_new_count"`
	ApprovedSuspectBy       string `json:"approved_suspect_by" gorm:"type:varchar(128)"`
	ApprovedSuspectAt       int64  `json:"approved_suspect_at" gorm:"bigint"`
	UpdatedAt               int64  `json:"updated_at" gorm:"bigint;index"`
	UpdatedBy               string `json:"updated_by" gorm:"type:varchar(128)"`
}

func (CatalogSourceState) TableName() string { return "catalog_source_states" }

func (item *CatalogSourceState) BeforeCreate(_ *gorm.DB) error {
	now := common.GetTimestamp()
	if item.UpdatedAt == 0 {
		item.UpdatedAt = now
	}
	if item.Version == 0 {
		item.Version = 1
	}
	if item.LastResult == "" {
		item.LastResult = CatalogSourceResultUnknown
	}
	return nil
}

// CatalogSyncRun persists one idempotent catalog sync execution.
type CatalogSyncRun struct {
	ID                       int64  `json:"id" gorm:"primary_key"`
	RunID                    string `json:"run_id" gorm:"type:varchar(64);uniqueIndex"`
	RequestHash              string `json:"request_hash" gorm:"type:varchar(128);index"`
	Mode                     string `json:"mode" gorm:"type:varchar(32);index"`
	Trigger                  string `json:"trigger" gorm:"type:varchar(64);index"`
	RequestedBy              string `json:"requested_by" gorm:"type:varchar(128);index"`
	Status                   string `json:"status" gorm:"type:varchar(64);index"`
	CandidateHash            string `json:"candidate_hash" gorm:"type:varchar(128);index"`
	SourceManifest           string `json:"source_manifest" gorm:"type:text"`
	DiffJSON                 string `json:"diff_json" gorm:"type:text"`
	ErrorDetails             string `json:"error_details" gorm:"type:text"`
	EntriesCount             int    `json:"entries_count"`
	PreviousSnapshotID       string `json:"previous_snapshot_id" gorm:"type:varchar(64);index"`
	CommittedSnapshotID      string `json:"committed_snapshot_id" gorm:"type:varchar(64);index"`
	CommittedPricingRevision int64  `json:"committed_pricing_revision" gorm:"bigint;index"`
	CreatedAt                int64  `json:"created_at" gorm:"bigint;index"`
	UpdatedAt                int64  `json:"updated_at" gorm:"bigint;index"`
	CompletedAt              int64  `json:"completed_at" gorm:"bigint;index"`
}

func (CatalogSyncRun) TableName() string { return "catalog_sync_runs" }

func (item *CatalogSyncRun) BeforeCreate(_ *gorm.DB) error {
	now := common.GetTimestamp()
	if item.CreatedAt == 0 {
		item.CreatedAt = now
	}
	if item.UpdatedAt == 0 {
		item.UpdatedAt = now
	}
	if item.Status == "" {
		item.Status = CatalogSyncRunStatusPending
	}
	return nil
}

func (item *CatalogSyncRun) BeforeUpdate(_ *gorm.DB) error {
	item.UpdatedAt = common.GetTimestamp()
	return nil
}

// PricingRuntimeState is the singleton active official pointer + integer revision.
type PricingRuntimeState struct {
	ID                       int64  `json:"id" gorm:"primary_key"`
	ActiveOfficialSnapshotID string `json:"active_official_snapshot_id" gorm:"type:varchar(64);index"`
	Revision                 int64  `json:"revision" gorm:"bigint;not null;default:0;index"`
	UpdatedAt                int64  `json:"updated_at" gorm:"bigint;index"`
}

func (PricingRuntimeState) TableName() string { return "pricing_runtime_state" }

// CatalogModelAlias is generation-bound alias metadata selected with the active
// official snapshot pointer. Local name_rule remains metadata projection only.
type CatalogModelAlias struct {
	ID                   int64  `json:"id" gorm:"primary_key"`
	SnapshotID           string `json:"snapshot_id" gorm:"type:varchar(64);uniqueIndex:idx_catalog_alias_generation,priority:1;index"`
	NormalizedExpression string `json:"normalized_expression" gorm:"type:varchar(191);uniqueIndex:idx_catalog_alias_generation,priority:2;index"`
	MatchKind            string `json:"match_kind" gorm:"type:varchar(16);uniqueIndex:idx_catalog_alias_generation,priority:3;index"`
	CanonicalModelID     string `json:"canonical_model_id" gorm:"type:varchar(191);index"`
	Provider             string `json:"provider" gorm:"type:varchar(32);index"`
	Source               string `json:"source" gorm:"type:varchar(64);index"`
	Evidence             string `json:"evidence" gorm:"type:text"`
	Lifecycle            string `json:"lifecycle" gorm:"type:varchar(32);index"`
	Precedence           int    `json:"precedence"`
	CreatedAt            int64  `json:"created_at" gorm:"bigint;index"`
}

func (CatalogModelAlias) TableName() string { return "catalog_model_aliases" }

func (item *CatalogModelAlias) BeforeCreate(_ *gorm.DB) error {
	if item.CreatedAt == 0 {
		item.CreatedAt = common.GetTimestamp()
	}
	if item.MatchKind == "" {
		item.MatchKind = CatalogAliasMatchExact
	}
	if item.Lifecycle == "" {
		item.Lifecycle = "active"
	}
	return nil
}

// ModelRegistrySuppression prevents auto-recreation of deleted official drafts.
// Keyed by canonical model ID. Soft-delete of an official-discovered local
// registry row upserts an active tombstone; later catalog activation never
// recreates the draft until an explicit restore marks status=restored (evidence
// is retained). A later delete may re-activate the same row with fresh evidence.
const (
	ModelRegistrySuppressionStatusActive   = "active"
	ModelRegistrySuppressionStatusRestored = "restored"
)

type ModelRegistrySuppression struct {
	ID                  int64  `json:"id" gorm:"primary_key"`
	CanonicalModelID    string `json:"canonical_model_id" gorm:"type:varchar(191);uniqueIndex"`
	ModelName           string `json:"model_name" gorm:"type:varchar(191);index"`
	Status              string `json:"status" gorm:"type:varchar(16);index;default:active"`
	Actor               string `json:"actor" gorm:"type:varchar(128)"` // delete actor
	Reason              string `json:"reason" gorm:"type:text"`
	SourceSnapshotID    string `json:"source_snapshot_id" gorm:"type:varchar(64);index"`
	SourceCandidateHash string `json:"source_candidate_hash" gorm:"type:varchar(128);index"`
	SourceRevision      int64  `json:"source_revision" gorm:"bigint;index"`
	RestoredBy          string `json:"restored_by" gorm:"type:varchar(128)"`
	RestoredAt          int64  `json:"restored_at" gorm:"bigint;index"`
	CreatedAt           int64  `json:"created_at" gorm:"bigint;index"`
	UpdatedAt           int64  `json:"updated_at" gorm:"bigint;index"`
}

func (ModelRegistrySuppression) TableName() string { return "model_registry_suppressions" }

func (item *ModelRegistrySuppression) BeforeCreate(_ *gorm.DB) error {
	now := common.GetTimestamp()
	if item.CreatedAt == 0 {
		item.CreatedAt = now
	}
	if item.UpdatedAt == 0 {
		item.UpdatedAt = now
	}
	if item.ModelName == "" {
		item.ModelName = item.CanonicalModelID
	}
	if strings.TrimSpace(item.Status) == "" {
		item.Status = ModelRegistrySuppressionStatusActive
	}
	return nil
}

// ModelPricingRevision is an immutable local price audit row.
type ModelPricingRevision struct {
	ID               int64  `json:"id" gorm:"primary_key"`
	CanonicalModelID string `json:"canonical_model_id" gorm:"type:varchar(191);index"`
	PricingRevision  int64  `json:"pricing_revision" gorm:"bigint;index"`
	OldConfig        string `json:"old_config" gorm:"type:text"`
	NewConfig        string `json:"new_config" gorm:"type:text"`
	OldConfigHash    string `json:"old_config_hash" gorm:"type:varchar(128)"`
	NewConfigHash    string `json:"new_config_hash" gorm:"type:varchar(128)"`
	Origin           string `json:"origin" gorm:"type:varchar(32);index"`
	Actor            string `json:"actor" gorm:"type:varchar(128);index"`
	ChannelID        *int   `json:"channel_id,omitempty" gorm:"index"`
	CandidateHash    string `json:"candidate_hash" gorm:"type:varchar(128)"`
	Reason           string `json:"reason" gorm:"type:varchar(64);index"`
	CreatedAt        int64  `json:"created_at" gorm:"bigint;index"`
}

func (ModelPricingRevision) TableName() string { return "model_pricing_revisions" }

func (item *ModelPricingRevision) BeforeCreate(_ *gorm.DB) error {
	if item.CreatedAt == 0 {
		item.CreatedAt = common.GetTimestamp()
	}
	return nil
}

// BillingModifierPolicy stores schema-versioned local tool/task/quality/size policy.
type BillingModifierPolicy struct {
	ID            int64  `json:"id" gorm:"primary_key"`
	PolicyKey     string `json:"policy_key" gorm:"type:varchar(64);uniqueIndex"`
	SchemaVersion int    `json:"schema_version"`
	PolicyJSON    string `json:"policy_json" gorm:"type:text"`
	PolicyHash    string `json:"policy_hash" gorm:"type:varchar(128);index"`
	Version       int64  `json:"version" gorm:"not null;default:1"`
	Actor         string `json:"actor" gorm:"type:varchar(128)"`
	CreatedAt     int64  `json:"created_at" gorm:"bigint;index"`
	UpdatedAt     int64  `json:"updated_at" gorm:"bigint;index"`
}

func (BillingModifierPolicy) TableName() string { return "billing_modifier_policies" }

func (item *BillingModifierPolicy) BeforeCreate(_ *gorm.DB) error {
	now := common.GetTimestamp()
	if item.CreatedAt == 0 {
		item.CreatedAt = now
	}
	if item.UpdatedAt == 0 {
		item.UpdatedAt = now
	}
	if item.SchemaVersion == 0 {
		item.SchemaVersion = BillingModifierPolicySchemaV1
	}
	if item.Version == 0 {
		item.Version = 1
	}
	return nil
}

// BillingModifierPolicyRevision is an immutable policy audit row.
type BillingModifierPolicyRevision struct {
	ID              int64  `json:"id" gorm:"primary_key"`
	PolicyKey       string `json:"policy_key" gorm:"type:varchar(64);index"`
	SchemaVersion   int    `json:"schema_version"`
	OldPolicyJSON   string `json:"old_policy_json" gorm:"type:text"`
	NewPolicyJSON   string `json:"new_policy_json" gorm:"type:text"`
	OldPolicyHash   string `json:"old_policy_hash" gorm:"type:varchar(128)"`
	NewPolicyHash   string `json:"new_policy_hash" gorm:"type:varchar(128)"`
	PricingRevision int64  `json:"pricing_revision" gorm:"bigint;index"`
	Actor           string `json:"actor" gorm:"type:varchar(128);index"`
	Reason          string `json:"reason" gorm:"type:varchar(64)"`
	CreatedAt       int64  `json:"created_at" gorm:"bigint;index"`
}

func (BillingModifierPolicyRevision) TableName() string { return "billing_modifier_policy_revisions" }

func (item *BillingModifierPolicyRevision) BeforeCreate(_ *gorm.DB) error {
	if item.CreatedAt == 0 {
		item.CreatedAt = common.GetTimestamp()
	}
	return nil
}

// ChannelPricingImportCandidate is a short-lived server-side channel import store.
// Apply must never trust client-supplied prices.
type ChannelPricingImportCandidate struct {
	ID                    int64  `json:"id" gorm:"primary_key"`
	CandidateID           string `json:"candidate_id" gorm:"type:varchar(64);uniqueIndex"`
	ChannelID             int    `json:"channel_id" gorm:"index"`
	ChannelName           string `json:"channel_name" gorm:"type:varchar(191)"`
	ChannelIdentityHash   string `json:"channel_identity_hash" gorm:"type:varchar(128);index"`
	Actor                 string `json:"actor" gorm:"type:varchar(128);index"`
	CandidateHash         string `json:"candidate_hash" gorm:"type:varchar(128);index"`
	PayloadJSON           string `json:"payload_json" gorm:"type:text"`
	ObservedAuthorityJSON string `json:"observed_authority_json" gorm:"type:text"`
	PricingRevision       int64  `json:"pricing_revision" gorm:"bigint;index"`
	FetchedAt             int64  `json:"fetched_at" gorm:"bigint;index"`
	ExpiresAt             int64  `json:"expires_at" gorm:"bigint;index"`
	AppliedSelectionHash  string `json:"applied_selection_hash" gorm:"type:varchar(128);index"`
	AppliedRevision       int64  `json:"applied_revision" gorm:"bigint;index"`
	AppliedAt             int64  `json:"applied_at" gorm:"bigint;index"`
	CreatedAt             int64  `json:"created_at" gorm:"bigint;index"`
}

func (ChannelPricingImportCandidate) TableName() string {
	return "channel_pricing_import_candidates"
}

func (item *ChannelPricingImportCandidate) BeforeCreate(_ *gorm.DB) error {
	now := common.GetTimestamp()
	if item.CreatedAt == 0 {
		item.CreatedAt = now
	}
	if item.FetchedAt == 0 {
		item.FetchedAt = now
	}
	return nil
}

// CatalogFoundationModels returns every additive foundation model for AutoMigrate.
// Apply-only tables (lease / applied manifests) live in PricingCutoverApplyModels
// and are migrated by EnsurePricingCutoverApplySchema — not foundation preflight.
func CatalogFoundationModels() []any {
	return []any{
		&CatalogSourceState{},
		&CatalogSyncRun{},
		&PricingRuntimeState{},
		&CatalogModelAlias{},
		&ModelRegistrySuppression{},
		&ModelPricingRevision{},
		&BillingModifierPolicy{},
		&BillingModifierPolicyRevision{},
		&ChannelPricingImportCandidate{},
	}
}

// EnsureCatalogFoundation migrates schema and performs idempotent data backfill.
//
// Rollback note: destructive reversal is not automatic. Operators must restore
// a pre-migration backup (or manually drop the additive tables/columns) and
// redeploy the previous application revision. Live pricing revision never
// moves backward; a rollback generation is a new strictly larger revision.
func EnsureCatalogFoundation() error {
	if DB == nil {
		return fmt.Errorf("database is not initialized")
	}
	for _, m := range CatalogFoundationModels() {
		if err := DB.AutoMigrate(m); err != nil {
			return fmt.Errorf("automigrate catalog foundation %T: %w", m, err)
		}
	}
	// Ensure additive columns on existing tables are present.
	if err := DB.AutoMigrate(&OfficialPricingSnapshot{}, &ModelPricingOverride{}); err != nil {
		return fmt.Errorf("automigrate additive pricing columns: %w", err)
	}
	if err := migrateCatalogFoundationData(); err != nil {
		return err
	}
	// Seed migration-template billing modifier policy for shadow parity. Does not
	// cut runtime readers over; skips if operator already has a default policy.
	return EnsureDefaultBillingModifierPolicyTemplate()
}

// RequireCatalogFoundationSchema verifies the additive catalog/pricing tables
// already exist. It is read-only: no AutoMigrate, no seed, no foundation write.
// Maintenance tools (pricing cutover inventory) must call this instead of
// EnsureCatalogFoundation so generation cannot mutate the operator database.
func RequireCatalogFoundationSchema() error {
	if DB == nil {
		return fmt.Errorf("database is not initialized")
	}
	required := []any{
		&PricingRuntimeState{},
		&ModelPricingOverride{},
		&OfficialModelPrice{},
		&OfficialPricingSnapshot{},
		&CatalogModelAlias{},
		&ModelPricingRevision{},
		&BillingModifierPolicy{},
		&BillingModifierPolicyRevision{},
		&Ability{},
		&Option{},
		// Apply-only tables (lease/applied records) are checked by
		// RequirePricingCutoverApplySchema, not inventory preflight.
	}
	missing := make([]string, 0)
	for _, m := range required {
		if !DB.Migrator().HasTable(m) {
			// Prefer table name from statement when available.
			stmt := &gorm.Statement{DB: DB}
			_ = stmt.Parse(m)
			name := stmt.Schema.Table
			if name == "" {
				name = fmt.Sprintf("%T", m)
			}
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("catalog foundation schema missing tables: %s; run application migration before pricing-cutover-manifest", strings.Join(missing, ", "))
	}
	return nil
}

// RequireCatalogFoundation runs the production additive foundation migration on
// the current global DB. Isolated tests that exercise pricing/catalog paths must
// call this after AutoMigrate of legacy tables so they match production schema.
// It fails closed: missing DB or migrate errors surface to the caller/test.
func RequireCatalogFoundation() error {
	return EnsureCatalogFoundation()
}

func migrateCatalogFoundationData() error {
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := seedCatalogSourceStatesTx(tx); err != nil {
			return err
		}
		if err := ensurePricingRuntimeStateBackfillTx(tx); err != nil {
			return err
		}
		completed, err := catalogFoundationMigrationCompletedTx(tx)
		if err != nil {
			return err
		}
		if completed {
			return nil
		}
		if err := backfillLocalPricingProvenanceTx(tx); err != nil {
			return err
		}
		if err := backfillGenerationBoundAliasesTx(tx); err != nil {
			return err
		}
		return markCatalogFoundationMigrationCompletedTx(tx)
	})
}

func catalogFoundationMigrationCompletedTx(tx *gorm.DB) (bool, error) {
	var option Option
	if err := tx.Where("key = ?", catalogFoundationMigrationOptionKey).First(&option).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	version, err := strconv.Atoi(strings.TrimSpace(option.Value))
	if err != nil {
		return false, nil
	}
	return version >= catalogFoundationMigrationVersion, nil
}

func markCatalogFoundationMigrationCompletedTx(tx *gorm.DB) error {
	option := Option{Key: catalogFoundationMigrationOptionKey}
	if err := tx.FirstOrCreate(&option, Option{Key: catalogFoundationMigrationOptionKey}).Error; err != nil {
		return err
	}
	option.Value = strconv.Itoa(catalogFoundationMigrationVersion)
	return tx.Save(&option).Error
}

func seedCatalogSourceStatesTx(tx *gorm.DB) error {
	now := common.GetTimestamp()
	for _, provider := range DefaultCatalogSourceProviders {
		item := CatalogSourceState{
			Provider:   provider,
			Enabled:    true,
			Version:    1,
			LastResult: CatalogSourceResultLegacy,
			UpdatedAt:  now,
			UpdatedBy:  "system_backfill",
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "provider"}},
			DoNothing: true,
		}).Create(&item).Error; err != nil {
			return fmt.Errorf("seed catalog source state %s: %w", provider, err)
		}
	}
	return nil
}
func ensurePricingRuntimeStateBackfillTx(tx *gorm.DB) error {
	state, err := ensurePricingRuntimeStateRowTx(tx)
	if err != nil {
		return err
	}
	return mirrorPricingRuntimeRevisionOptionTx(tx, state.Revision)
}

// ensurePricingRuntimeStateRowTx creates the singleton if needed without
// writing the legacy option mirror on the hot bump path.
func ensurePricingRuntimeStateRowTx(tx *gorm.DB) (*PricingRuntimeState, error) {
	var state PricingRuntimeState
	err := tx.First(&state, PricingRuntimeStateSingletonID).Error
	if err == nil {
		return &state, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	activeSnapshotID, snapErr := getActiveOfficialPricingSnapshotIDTx(tx)
	if snapErr != nil {
		return nil, snapErr
	}
	revision, revErr := readLegacyPricingRuntimeRevisionTx(tx)
	if revErr != nil {
		return nil, revErr
	}
	// Prefer a non-negative starting revision. Wall-clock values remain valid as
	// a floor; subsequent writers only use atomic +1 on this integer.
	if revision < 0 {
		revision = 0
	}
	state = PricingRuntimeState{
		ID:                       PricingRuntimeStateSingletonID,
		ActiveOfficialSnapshotID: activeSnapshotID,
		Revision:                 revision,
		UpdatedAt:                common.GetTimestamp(),
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "id"}},
		DoNothing: true,
	}).Create(&state).Error; err != nil {
		return nil, err
	}
	// Reload after potential concurrent create.
	if err := tx.First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
		return nil, err
	}
	return &state, nil
}

func getActiveOfficialPricingSnapshotIDTx(tx *gorm.DB) (string, error) {
	var state PricingRuntimeState
	if err := tx.First(&state, PricingRuntimeStateSingletonID).Error; err == nil {
		if id := strings.TrimSpace(state.ActiveOfficialSnapshotID); id != "" {
			return id, nil
		}
	} else if err != gorm.ErrRecordNotFound {
		return "", err
	}
	var snapshotID string
	err := tx.Model(&OfficialModelPrice{}).
		Select("snapshot_id").
		Where("active = ?", true).
		Limit(1).
		Scan(&snapshotID).Error
	if err != nil {
		return "", err
	}
	return snapshotID, nil
}

func readLegacyPricingRuntimeRevisionTx(tx *gorm.DB) (int64, error) {
	var option Option
	if err := tx.Where("key = ?", PricingRuntimeRevisionOptionKey).First(&option).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, err
	}
	revision, err := strconv.ParseInt(strings.TrimSpace(option.Value), 10, 64)
	if err != nil {
		// Unparseable legacy value is treated as zero; do not invent evidence.
		return 0, nil
	}
	return revision, nil
}

func mirrorPricingRuntimeRevisionOptionTx(tx *gorm.DB, revision int64) error {
	option := Option{
		Key:   PricingRuntimeRevisionOptionKey,
		Value: strconv.FormatInt(revision, 10),
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.Assignments(map[string]any{"value": option.Value}),
	}).Create(&option).Error
}

func isSQLiteLockError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "deadlocked") ||
		strings.Contains(msg, "busy")
}

// withSQLiteLockRetry retries a primary-DB mutation that can hit SQLITE_BUSY /
// shared-cache lock under concurrent writers. MySQL/Postgres complete in one try.
func withSQLiteLockRetry(op func() error) error {
	const maxAttempts = 64
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		lastErr = op()
		if lastErr == nil {
			return nil
		}
		if !common.UsingMainDatabase(common.DatabaseTypeSQLite) || !isSQLiteLockError(lastErr) {
			return lastErr
		}
		time.Sleep(time.Duration(attempt+1) * time.Millisecond)
	}
	return lastErr
}

// ErrCatalogSourceVersionConflict is returned on optimistic version mismatch.
var ErrCatalogSourceVersionConflict = errors.New("catalog source version conflict")

// ErrCatalogSourceLastEnabled prevents disabling the final enabled provider.
var ErrCatalogSourceLastEnabled = errors.New("at least one catalog source must remain enabled")

// SetCatalogSourceEnabled updates one provider with optimistic concurrency and
// enforces the at-least-one-enabled invariant.
func SetCatalogSourceEnabled(provider string, enabled bool, expectedVersion int64, actor string) error {
	provider = strings.TrimSpace(strings.ToLower(provider))
	if provider == "" {
		return fmt.Errorf("provider is required")
	}
	if err := seedCatalogSourceStatesTx(DB); err != nil {
		return err
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var state CatalogSourceState
		if err := tx.Where("provider = ?", provider).First(&state).Error; err != nil {
			return err
		}
		if expectedVersion > 0 && state.Version != expectedVersion {
			return ErrCatalogSourceVersionConflict
		}
		if !enabled && state.Enabled {
			var enabledCount int64
			if err := tx.Model(&CatalogSourceState{}).Where("enabled = ?", true).Count(&enabledCount).Error; err != nil {
				return err
			}
			if enabledCount <= 1 {
				return ErrCatalogSourceLastEnabled
			}
		}
		now := common.GetTimestamp()
		result := tx.Model(&CatalogSourceState{}).
			Where("provider = ? AND version = ?", provider, state.Version).
			Updates(map[string]any{
				"enabled":    enabled,
				"version":    state.Version + 1,
				"updated_at": now,
				"updated_by": actor,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrCatalogSourceVersionConflict
		}
		return nil
	})
}

// UpsertCatalogSyncRun inserts or updates a run row by run_id.
func UpsertCatalogSyncRun(run *CatalogSyncRun) error {
	if run == nil || strings.TrimSpace(run.RunID) == "" {
		return fmt.Errorf("catalog sync run_id is required")
	}
	now := common.GetTimestamp()
	if run.CreatedAt == 0 {
		run.CreatedAt = now
	}
	run.UpdatedAt = now
	if run.Status == "" {
		run.Status = CatalogSyncRunStatusPending
	}
	return DB.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "run_id"}},
		DoUpdates: clause.Assignments(map[string]any{
			"request_hash": run.RequestHash,
			"mode":         run.Mode,
			"trigger":      run.Trigger,
			"requested_by": run.RequestedBy,
			"status":       run.Status,
			"updated_at":   run.UpdatedAt,
		}),
	}).Create(run).Error
}

// UpdateCatalogSyncRunStatus updates lifecycle fields for a run_id.
func UpdateCatalogSyncRunStatus(runID string, status string, fields map[string]any) error {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return fmt.Errorf("run_id is required")
	}
	if fields == nil {
		fields = map[string]any{}
	}
	fields["status"] = status
	fields["updated_at"] = common.GetTimestamp()
	if status == CatalogSyncRunStatusSucceeded ||
		status == CatalogSyncRunStatusFailed ||
		status == CatalogSyncRunStatusSuperseded {
		if _, ok := fields["completed_at"]; !ok {
			fields["completed_at"] = common.GetTimestamp()
		}
	}
	return DB.Model(&CatalogSyncRun{}).Where("run_id = ?", runID).Updates(fields).Error
}

// UpdateCatalogSyncRunFields updates non-status fields for a run without changing
// its lifecycle status. Used when a committed_publish_pending run must keep its
// recoverable status while recording publish error details.
func UpdateCatalogSyncRunFields(runID string, fields map[string]any) error {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return fmt.Errorf("run_id is required")
	}
	if len(fields) == 0 {
		return nil
	}
	// Defensive: never allow callers to flip status through this path.
	delete(fields, "status")
	fields["updated_at"] = common.GetTimestamp()
	return DB.Model(&CatalogSyncRun{}).Where("run_id = ?", runID).Updates(fields).Error
}

func backfillLocalPricingProvenanceTx(tx *gorm.DB) error {
	var overrides []ModelPricingOverride
	if err := tx.Find(&overrides).Error; err != nil {
		return err
	}
	now := common.GetTimestamp()
	for _, item := range overrides {
		updates := map[string]any{}
		if item.Version == 0 {
			updates["version"] = 1
		}
		if strings.TrimSpace(item.ConfigHash) == "" {
			cfg, ok, err := ParseModelPricingConfig(item.PricingConfig)
			if err != nil {
				// Keep legacy row readable; mark unknown hash without failing migration.
				updates["config_hash"] = "legacy_unparsed"
			} else if ok {
				hash, hashErr := ModelPricingConfigHash(cfg)
				if hashErr != nil {
					updates["config_hash"] = "legacy_hash_error"
				} else {
					updates["config_hash"] = hash
				}
			} else {
				updates["config_hash"] = "legacy_empty"
			}
		}
		if strings.TrimSpace(item.Actor) == "" {
			updates["actor"] = "legacy_backfill"
		}
		if item.UpdatedAt == 0 {
			updates["updated_at"] = now
		}
		if len(updates) == 0 {
			continue
		}
		if err := tx.Model(&ModelPricingOverride{}).Where("id = ?", item.ID).Updates(updates).Error; err != nil {
			return err
		}
	}
	return nil
}

func backfillGenerationBoundAliasesTx(tx *gorm.DB) error {
	activeSnapshotID, err := getActiveOfficialPricingSnapshotIDTx(tx)
	if err != nil {
		return err
	}
	if strings.TrimSpace(activeSnapshotID) == "" {
		return nil
	}
	var rows []OfficialModelPrice
	if err := tx.Where("active = ?", true).Find(&rows).Error; err != nil {
		return err
	}
	now := common.GetTimestamp()
	seen := map[string]struct{}{}
	for _, row := range rows {
		canonical := strings.TrimSpace(row.ModelName)
		if canonical == "" {
			continue
		}
		// Exact self mapping so local-only and official exact IDs resolve
		// through the same registry shape.
		if err := insertAliasIfAbsentTx(tx, CatalogModelAlias{
			SnapshotID:           activeSnapshotID,
			NormalizedExpression: strings.ToLower(canonical),
			MatchKind:            CatalogAliasMatchExact,
			CanonicalModelID:     canonical,
			Provider:             row.Provider,
			Source:               CatalogAliasSourceOfficial,
			Evidence:             "legacy_active_official_row",
			Lifecycle:            "active",
			Precedence:           100,
			CreatedAt:            now,
		}, seen); err != nil {
			return err
		}
		for _, alias := range ratio_setting.PricingAliases(canonical) {
			matchKind := CatalogAliasMatchExact
			if strings.Contains(alias, "*") {
				matchKind = CatalogAliasMatchPattern
			}
			if err := insertAliasIfAbsentTx(tx, CatalogModelAlias{
				SnapshotID:           activeSnapshotID,
				NormalizedExpression: strings.ToLower(strings.TrimSpace(alias)),
				MatchKind:            matchKind,
				CanonicalModelID:     canonical,
				Provider:             row.Provider,
				Source:               CatalogAliasSourceLegacyGemini,
				Evidence:             "ratio_setting.PricingAliases",
				Lifecycle:            "active",
				Precedence:           50,
				CreatedAt:            now,
			}, seen); err != nil {
				return err
			}
		}
		for _, alias := range legacyClaudeCompatAliases(canonical) {
			if err := insertAliasIfAbsentTx(tx, CatalogModelAlias{
				SnapshotID:           activeSnapshotID,
				NormalizedExpression: strings.ToLower(alias),
				MatchKind:            CatalogAliasMatchExact,
				CanonicalModelID:     canonical,
				Provider:             row.Provider,
				Source:               CatalogAliasSourceLegacyClaude,
				Evidence:             "legacy_claude_compat_expansion",
				Lifecycle:            "active",
				Precedence:           40,
				CreatedAt:            now,
			}, seen); err != nil {
				return err
			}
		}
		for _, alias := range legacyDeepSeekCompatAliases(canonical) {
			if err := insertAliasIfAbsentTx(tx, CatalogModelAlias{
				SnapshotID:           activeSnapshotID,
				NormalizedExpression: strings.ToLower(alias),
				MatchKind:            CatalogAliasMatchExact,
				CanonicalModelID:     canonical,
				Provider:             row.Provider,
				Source:               CatalogAliasSourceLegacyDeepSeek,
				Evidence:             "legacy_deepseek_compat_expansion",
				Lifecycle:            "active",
				Precedence:           40,
				CreatedAt:            now,
			}, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

func insertAliasIfAbsentTx(tx *gorm.DB, alias CatalogModelAlias, seen map[string]struct{}) error {
	alias.NormalizedExpression = strings.TrimSpace(alias.NormalizedExpression)
	if alias.NormalizedExpression == "" || alias.CanonicalModelID == "" {
		return nil
	}
	key := alias.SnapshotID + "|" + alias.MatchKind + "|" + alias.NormalizedExpression
	if _, ok := seen[key]; ok {
		return nil
	}
	seen[key] = struct{}{}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "snapshot_id"},
			{Name: "normalized_expression"},
			{Name: "match_kind"},
		},
		DoNothing: true,
	}).Create(&alias).Error
}

// legacyClaudeCompatAliases maps known dated/thinking variants onto a canonical
// family ID when the active official row already uses that family id. Exact
// self IDs are skipped by the caller uniqueness set.
func legacyClaudeCompatAliases(canonical string) []string {
	switch strings.ToLower(strings.TrimSpace(canonical)) {
	case "claude-opus-4-5":
		return []string{"claude-opus-4-5-20251101", "claude-opus-4-5-20251101-thinking"}
	case "claude-opus-4-1":
		return []string{"claude-opus-4-1-20250805", "claude-opus-4-1-20250805-thinking"}
	case "claude-opus-4":
		return []string{"claude-opus-4-20250514", "claude-opus-4-20250514-thinking"}
	case "claude-sonnet-4-6":
		return []string{"claude-sonnet-4-6-thinking"}
	case "claude-sonnet-4-5":
		return []string{"claude-sonnet-4-5-20250929", "claude-sonnet-4-5-20250929-thinking"}
	case "claude-sonnet-4":
		return []string{"claude-sonnet-4-20250514", "claude-sonnet-4-20250514-thinking"}
	case "claude-haiku-4-5":
		return []string{"claude-haiku-4-5-20251001"}
	case "claude-3-5-haiku":
		return []string{"claude-3-5-haiku-20241022"}
	case "claude-opus-5":
		return []string{"claude-opus-5-thinking", "claude-opus-5-max", "claude-opus-5-high", "claude-opus-5-medium", "claude-opus-5-low", "claude-opus-5-xhigh"}
	case "claude-opus-4-8":
		return []string{"claude-opus-4-8-thinking", "claude-opus-4-8-max", "claude-opus-4-8-high", "claude-opus-4-8-medium", "claude-opus-4-8-low", "claude-opus-4-8-xhigh"}
	case "claude-opus-4-7":
		return []string{"claude-opus-4-7-thinking", "claude-opus-4-7-max", "claude-opus-4-7-high", "claude-opus-4-7-medium", "claude-opus-4-7-low", "claude-opus-4-7-xhigh"}
	case "claude-opus-4-6":
		return []string{"claude-opus-4-6-thinking", "claude-opus-4-6-max", "claude-opus-4-6-high", "claude-opus-4-6-medium", "claude-opus-4-6-low"}
	default:
		// If the active row is already a dated ID, also map thinking sibling.
		if strings.HasPrefix(canonical, "claude-") && !strings.HasSuffix(canonical, "-thinking") {
			return []string{canonical + "-thinking"}
		}
		return nil
	}
}

func legacyDeepSeekCompatAliases(canonical string) []string {
	if strings.EqualFold(strings.TrimSpace(canonical), "deepseek-v4-flash") {
		return []string{"deepseek-chat", "deepseek-reasoner"}
	}
	return nil
}

// GetPricingRuntimeState returns the singleton runtime state row.
func GetPricingRuntimeState() (*PricingRuntimeState, error) {
	if err := ensurePricingRuntimeStateBackfillTx(DB); err != nil {
		return nil, err
	}
	var state PricingRuntimeState
	if err := DB.First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
		return nil, err
	}
	return &state, nil
}

// GetActiveOfficialSnapshotPointer returns the foundation active pointer.
// Production pricing still reads active flags until Phase C cutover.
func GetActiveOfficialSnapshotPointer() (string, error) {
	state, err := GetPricingRuntimeState()
	if err != nil {
		return "", err
	}
	return state.ActiveOfficialSnapshotID, nil
}

// ListCatalogSourceStates returns all persisted source states ordered by provider.
func ListCatalogSourceStates() ([]CatalogSourceState, error) {
	if err := seedCatalogSourceStatesTx(DB); err != nil {
		return nil, err
	}
	var states []CatalogSourceState
	if err := DB.Order("provider ASC").Find(&states).Error; err != nil {
		return nil, err
	}
	return states, nil
}

// GetCatalogSyncRunByRunID loads a durable run by external run_id.
func GetCatalogSyncRunByRunID(runID string) (*CatalogSyncRun, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, nil
	}
	var run CatalogSyncRun
	err := DB.Where("run_id = ?", runID).First(&run).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &run, nil
}

// NewCatalogRunID generates a stable external run identifier.
func NewCatalogRunID() string {
	return fmt.Sprintf("cr_%d", time.Now().UnixNano())
}
