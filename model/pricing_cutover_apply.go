package model

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

const (
	// PricingMaintenanceLeaseSingletonID is the exclusive cutover/maintenance lease row.
	PricingMaintenanceLeaseSingletonID int64 = 1

	PricingMaintenancePurposeCutover       = "pricing_cutover"
	PricingMaintenancePurposeCatalogSync   = "catalog_sync"
	PricingMaintenancePurposeLocalPricing  = "local_pricing"
	PricingMaintenancePurposeChannelImport = "channel_import"

	AppliedPricingManifestStatusSucceeded               = "succeeded"
	AppliedPricingManifestStatusCommittedPublishPending = "committed_publish_pending"
	AppliedPricingManifestStatusRollbackPublishPending  = "rollback_publish_pending"
	AppliedPricingManifestStatusRolledBack              = "rolled_back"
	AppliedPricingManifestStatusFailed                  = "failed"
	AppliedPricingManifestStatusPrepared                = "prepared"
	AppliedPricingManifestStatusSuperseded              = "superseded"

	// PricingCutoverConfirmationPhrase is the exact operator confirmation required for Apply.
	PricingCutoverConfirmationPhrase = "I_CONFIRM_LOCAL_PRICING_CUTOVER"

	// Default maintenance lease TTL when caller does not specify one.
	PricingMaintenanceLeaseDefaultTTLSeconds int64 = 15 * 60

	ModelPricingOverrideOriginCutover       = "cutover"
	ModelPricingRevisionReasonCutover       = "cutover_apply"
	ModelPricingRevisionReasonRollback      = "cutover_rollback"
	ModelPricingRevisionReasonChannelImport = "channel_import"
)

var (
	ErrPricingMaintenanceLeaseHeld          = errors.New("pricing maintenance lease is held")
	ErrPricingMaintenanceLeaseTokenMismatch = errors.New("pricing maintenance lease token mismatch")
	ErrPricingCutoverConfirmation           = errors.New("pricing cutover confirmation rejected")
	ErrPricingCutoverBackupReference        = errors.New("pricing cutover backup reference invalid")
	ErrPricingCutoverManifestDrift          = errors.New("pricing cutover manifest or primary state drift")
	ErrPricingCutoverSelection              = errors.New("pricing cutover selection rejected")
	ErrPricingCutoverIdempotent             = errors.New("pricing cutover already applied")
	ErrPricingCutoverLogEvidence            = errors.New("pricing cutover log evidence failed")
	ErrPricingCutoverNotFound               = errors.New("applied pricing manifest not found")
	ErrPricingCutoverRollback               = errors.New("pricing cutover rollback rejected")

	backupReferencePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:@+-]{7,511}$`)
)

// PricingMaintenanceLease is a singleton exclusive maintenance coordination row.
// It conflicts with catalog sync / local pricing / channel import owners while held.
type PricingMaintenanceLease struct {
	ID          int64  `json:"id" gorm:"primary_key"`
	Purpose     string `json:"purpose" gorm:"type:varchar(64);index"`
	Owner       string `json:"owner" gorm:"type:varchar(128);index"`
	LeaseToken  string `json:"lease_token" gorm:"type:varchar(128);index"`
	LockedUntil int64  `json:"locked_until" gorm:"bigint;index"`
	Reason      string `json:"reason" gorm:"type:varchar(255)"`
	CreatedAt   int64  `json:"created_at" gorm:"bigint;index"`
	UpdatedAt   int64  `json:"updated_at" gorm:"bigint;index"`
}

func (PricingMaintenanceLease) TableName() string { return "pricing_maintenance_leases" }

// PricingCutoverRollbackSnapshotJSON stores rollback snapshot JSON as a string.
type PricingCutoverRollbackSnapshotJSON string

func (PricingCutoverRollbackSnapshotJSON) GormDataType() string { return "text" }

func (PricingCutoverRollbackSnapshotJSON) GormDBDataType(db *gorm.DB, _ *schema.Field) string {
	if db != nil && db.Config != nil && db.Dialector != nil && db.Dialector.Name() == "mysql" {
		return "longtext"
	}
	return "text"
}

// AppliedPricingManifest records one confirmed cutover apply (or rollback provenance).
type AppliedPricingManifest struct {
	ID                       int64                              `json:"id" gorm:"primary_key"`
	ManifestHash             string                             `json:"manifest_hash" gorm:"type:varchar(128);uniqueIndex"`
	SchemaVersion            int                                `json:"schema_version"`
	BackupReference          string                             `json:"backup_reference" gorm:"type:varchar(512)"`
	SelectionHash            string                             `json:"selection_hash" gorm:"type:varchar(128);index"`
	Status                   string                             `json:"status" gorm:"type:varchar(64);index"`
	Actor                    string                             `json:"actor" gorm:"type:varchar(128);index"`
	Reason                   string                             `json:"reason" gorm:"type:varchar(255)"`
	EvidenceJSON             string                             `json:"evidence_json" gorm:"type:text"`
	CountsJSON               string                             `json:"counts_json" gorm:"type:text"`
	RollbackSnapshotJSON     PricingCutoverRollbackSnapshotJSON `json:"rollback_snapshot_json" gorm:"column:rollback_snapshot_json"`
	SourceDBFingerprint      string                             `json:"source_db_fingerprint" gorm:"type:varchar(128)"`
	LogDBFingerprint         string                             `json:"log_db_fingerprint" gorm:"type:varchar(128)"`
	ExpectedPricingRevision  int64                              `json:"expected_pricing_revision" gorm:"bigint;index"`
	CommittedPricingRevision int64                              `json:"committed_pricing_revision" gorm:"bigint;index"`
	OfficialSnapshotID       string                             `json:"official_snapshot_id" gorm:"type:varchar(64);index"`
	PublishError             string                             `json:"publish_error" gorm:"type:text"`
	RolledBackByManifestID   int64                              `json:"rolled_back_by_manifest_id" gorm:"bigint;index"`
	CreatedAt                int64                              `json:"created_at" gorm:"bigint;index"`
	UpdatedAt                int64                              `json:"updated_at" gorm:"bigint;index"`
	CompletedAt              int64                              `json:"completed_at" gorm:"bigint;index"`
}

func (AppliedPricingManifest) TableName() string { return "applied_pricing_manifests" }

func (item *AppliedPricingManifest) BeforeCreate(_ *gorm.DB) error {
	now := common.GetTimestamp()
	if item.CreatedAt == 0 {
		item.CreatedAt = now
	}
	if item.UpdatedAt == 0 {
		item.UpdatedAt = now
	}
	return nil
}

func (item *AppliedPricingManifest) BeforeUpdate(_ *gorm.DB) error {
	item.UpdatedAt = common.GetTimestamp()
	return nil
}

// PricingCutoverRollbackSnapshot captures exact pre-apply primary state for data rollback.
type PricingCutoverRollbackSnapshot struct {
	PricingRevision     int64                       `json:"pricing_revision"`
	OfficialSnapshotID  string                      `json:"official_snapshot_id"`
	Overrides           []ModelPricingOverride      `json:"overrides"`
	Policies            []BillingModifierPolicy     `json:"policies"`
	PolicyRevisionsNote string                      `json:"policy_revisions_note,omitempty"`
	TaskCaptures        []PricingCutoverTaskCapture `json:"task_captures"`
	DeletedAliasKeys    []string                    `json:"deleted_alias_keys"`
	MaterializedModels  []string                    `json:"materialized_models"`
	PointerProvenance   string                      `json:"pointer_provenance"`
}

// PricingCutoverTaskCapture freezes the complete F2 settlement identity for an unfinished task.
type PricingCutoverTaskCapture struct {
	TaskRowID            int64  `json:"task_row_id"`
	TaskID               string `json:"task_id"`
	ModelName            string `json:"model_name"`
	RequestedModelID     string `json:"requested_model_id"`
	OriginModelName      string `json:"origin_model_name"`
	CanonicalModelID     string `json:"canonical_model_id"`
	Authority            string `json:"authority"`
	ConfigJSON           string `json:"config_json"`
	ConfigHash           string `json:"config_hash"`
	PolicyKey            string `json:"policy_key"`
	PolicyJSON           string `json:"policy_json"`
	PolicyHash           string `json:"policy_hash"`
	ExpectedTaskHash     string `json:"expected_task_hash"`
	PricingRevision      int64  `json:"pricing_revision"`
	OfficialSnapshotID   string `json:"official_snapshot_id,omitempty"`
	GenerationInputsHash string `json:"generation_inputs_hash"`
	ManifestHash         string `json:"manifest_hash"`
	PreviousBillingJSON  string `json:"previous_billing_json,omitempty"`
}

// PricingCutoverApplyEvidence is stored on the applied record for audit.
type PricingCutoverApplyEvidence struct {
	BackupReference       string `json:"backup_reference"`
	ConfirmationPhrase    string `json:"confirmation_phrase"`
	ConfirmationToken     string `json:"confirmation_token,omitempty"`
	QuiescenceMode        string `json:"quiescence_mode"`
	UsageIndexFingerprint string `json:"usage_index_fingerprint,omitempty"`
	LogWatermark          string `json:"log_watermark,omitempty"`
	LogFingerprintBefore  string `json:"log_fingerprint_before"`
	LogFingerprintFinal   string `json:"log_fingerprint_final"`
	PrimaryFingerprint    string `json:"primary_fingerprint"`
	LeaseOwner            string `json:"lease_owner"`
	LeaseToken            string `json:"lease_token"`
	Actor                 string `json:"actor"`
	Reason                string `json:"reason"`
}

// ValidatePricingCutoverBackupReference enforces non-empty structured backup refs.
func ValidatePricingCutoverBackupReference(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("%w: empty", ErrPricingCutoverBackupReference)
	}
	if !backupReferencePattern.MatchString(ref) {
		return fmt.Errorf("%w: must be 8-512 chars of [A-Za-z0-9_./:@+-] starting alphanumeric", ErrPricingCutoverBackupReference)
	}
	return nil
}

// ValidatePricingCutoverConfirmation requires the exact phrase and a non-empty token.
func ValidatePricingCutoverConfirmation(phrase, token string) error {
	if strings.TrimSpace(phrase) != PricingCutoverConfirmationPhrase {
		return fmt.Errorf("%w: phrase", ErrPricingCutoverConfirmation)
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("%w: token required", ErrPricingCutoverConfirmation)
	}
	return nil
}

// PricingCutoverApplyModels returns apply-only tables (not foundation preflight).
func PricingCutoverApplyModels() []any {
	return []any{
		&PricingMaintenanceLease{},
		&PricingUsageFence{},
		&AppliedPricingManifest{},
	}
}

// EnsurePricingCutoverApplySchema migrates apply/lease tables (additive only).
func EnsurePricingCutoverApplySchema() error {
	if DB == nil {
		return fmt.Errorf("database is not initialized")
	}
	for _, m := range PricingCutoverApplyModels() {
		if err := DB.AutoMigrate(m); err != nil {
			return fmt.Errorf("automigrate pricing cutover apply %T: %w", m, err)
		}
	}
	if err := DB.Transaction(func(tx *gorm.DB) error {
		_, err := ensurePricingUsageFenceRowTx(tx)
		return err
	}); err != nil {
		return fmt.Errorf("initialize pricing usage fence singleton: %w", err)
	}
	return nil
}

// RequirePricingCutoverApplySchema is the read-only existence check for maintenance tools.
func RequirePricingCutoverApplySchema() error {
	if DB == nil {
		return fmt.Errorf("database is not initialized")
	}
	missing := make([]string, 0)
	for _, m := range PricingCutoverApplyModels() {
		if !DB.Migrator().HasTable(m) {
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
		return fmt.Errorf("pricing cutover apply schema missing tables: %s", strings.Join(missing, ", "))
	}
	return nil
}

// AcquirePricingMaintenanceLease obtains the exclusive cutover lease.
// Conflicts with an unexpired lease held by another owner/purpose and with an
// active system-task lock for catalog_sync.
func AcquirePricingMaintenanceLease(owner, purpose, reason string, ttlSeconds int64) (*PricingMaintenanceLease, error) {
	owner = strings.TrimSpace(owner)
	purpose = strings.TrimSpace(purpose)
	if owner == "" {
		return nil, fmt.Errorf("lease owner is required")
	}
	if purpose == "" {
		purpose = PricingMaintenancePurposeCutover
	}
	if ttlSeconds <= 0 {
		ttlSeconds = PricingMaintenanceLeaseDefaultTTLSeconds
	}
	token, err := common.GenerateRandomCharsKey(24)
	if err != nil {
		return nil, err
	}
	now := common.GetTimestamp()
	until := now + ttlSeconds

	// Fail closed if catalog sync currently holds a system-task lock.
	var catalogLock SystemTaskLock
	if err := DB.Where("type = ? AND locked_until >= ?", SystemTaskTypeCatalogSync, now).First(&catalogLock).Error; err == nil {
		return nil, fmt.Errorf("%w: catalog_sync system task lock held by %s", ErrPricingMaintenanceLeaseHeld, catalogLock.LockedBy)
	} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	var out *PricingMaintenanceLease
	err = DB.Transaction(func(tx *gorm.DB) error {
		if _, err := ensurePricingRuntimeStateRowTx(tx); err != nil {
			return err
		}
		// Serialize lease acquisition against pricing writers via the singleton.
		var state PricingRuntimeState
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
			return err
		}

		var lease PricingMaintenanceLease
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&lease, PricingMaintenanceLeaseSingletonID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			lease = PricingMaintenanceLease{
				ID:          PricingMaintenanceLeaseSingletonID,
				Purpose:     purpose,
				Owner:       owner,
				LeaseToken:  token,
				LockedUntil: until,
				Reason:      strings.TrimSpace(reason),
				CreatedAt:   now,
				UpdatedAt:   now,
			}
			if err := tx.Create(&lease).Error; err != nil {
				return err
			}
			out = &lease
			return nil
		}
		if err != nil {
			return err
		}
		// Expired or same owner renew is allowed.
		if lease.LockedUntil >= now && lease.Owner != owner {
			return fmt.Errorf("%w: purpose=%s owner=%s until=%d", ErrPricingMaintenanceLeaseHeld, lease.Purpose, lease.Owner, lease.LockedUntil)
		}
		// Conflicting purposes still held by same owner should renew, not dual-run.
		lease.Purpose = purpose
		lease.Owner = owner
		lease.LeaseToken = token
		lease.LockedUntil = until
		lease.Reason = strings.TrimSpace(reason)
		lease.UpdatedAt = now
		if err := tx.Save(&lease).Error; err != nil {
			return err
		}
		out = &lease
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RenewPricingMaintenanceLease extends an unexpired lease only for matching owner+token.
func RenewPricingMaintenanceLease(owner, token string, ttlSeconds int64) (*PricingMaintenanceLease, error) {
	owner = strings.TrimSpace(owner)
	token = strings.TrimSpace(token)
	if owner == "" || token == "" {
		return nil, fmt.Errorf("owner and lease token are required")
	}
	if ttlSeconds <= 0 {
		ttlSeconds = PricingMaintenanceLeaseDefaultTTLSeconds
	}
	now := common.GetTimestamp()
	until := now + ttlSeconds
	var out *PricingMaintenanceLease
	err := DB.Transaction(func(tx *gorm.DB) error {
		var lease PricingMaintenanceLease
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&lease, PricingMaintenanceLeaseSingletonID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrPricingMaintenanceLeaseTokenMismatch
		}
		if err != nil {
			return err
		}
		if lease.Owner != owner || lease.LeaseToken != token || lease.LockedUntil < now {
			return ErrPricingMaintenanceLeaseTokenMismatch
		}
		lease.LockedUntil = until
		lease.UpdatedAt = now
		if err := tx.Save(&lease).Error; err != nil {
			return err
		}
		out = &lease
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ReleasePricingMaintenanceLease releases the lease only for the matching owner+token.
func ReleasePricingMaintenanceLease(owner, token string) error {
	owner = strings.TrimSpace(owner)
	token = strings.TrimSpace(token)
	if owner == "" || token == "" {
		return fmt.Errorf("owner and lease token are required")
	}
	now := common.GetTimestamp()
	result := DB.Model(&PricingMaintenanceLease{}).
		Where("id = ? AND owner = ? AND lease_token = ?", PricingMaintenanceLeaseSingletonID, owner, token).
		Updates(map[string]any{
			"purpose":      "",
			"owner":        "",
			"lease_token":  "",
			"locked_until": 0,
			"reason":       "released",
			"updated_at":   now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrPricingMaintenanceLeaseTokenMismatch
	}
	return nil
}

// CheckPricingMaintenanceAvailability is the standalone form used by callers
// that do not already own a pricing writer transaction.
func CheckPricingMaintenanceAvailability(purpose string) error {
	if DB == nil {
		return fmt.Errorf("database is not initialized")
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		if err := lockModelRegistryAuthorityTx(tx, "pricing_maintenance_check"); err != nil {
			return err
		}
		return CheckPricingMaintenanceAvailabilityTx(tx, purpose, "", "")
	})
}

// CheckPricingMaintenanceAvailabilityTx must run immediately after the caller
// locks pricing_runtime_state and before its first effective-pricing mutation.
// A missing lease table is the only pre-E3 no-op. Once schema exists, SQL errors
// fail closed. owner+token is reserved for the cutover transaction that already
// holds the matching lease.
func CheckPricingMaintenanceAvailabilityTx(tx *gorm.DB, purpose, owner, token string) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	if !tx.Migrator().HasTable(&PricingMaintenanceLease{}) {
		return nil
	}
	purpose = strings.TrimSpace(purpose)
	if purpose == "" {
		purpose = PricingMaintenancePurposeCutover
	}
	now := common.GetTimestamp()
	var catalogLock SystemTaskLock
	if err := tx.Where("type = ? AND locked_until >= ?", SystemTaskTypeCatalogSync, now).First(&catalogLock).Error; err == nil {
		if purpose != PricingMaintenancePurposeCatalogSync {
			return fmt.Errorf("%w: effective pricing writer blocked", ErrPricingMaintenanceLeaseHeld)
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	var lease PricingMaintenanceLease
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&lease, PricingMaintenanceLeaseSingletonID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if lease.LockedUntil < now || strings.TrimSpace(lease.Owner) == "" {
		return nil
	}
	if strings.TrimSpace(owner) != "" && strings.TrimSpace(token) != "" &&
		lease.Owner == strings.TrimSpace(owner) && lease.LeaseToken == strings.TrimSpace(token) {
		return nil
	}
	return fmt.Errorf("%w: effective pricing writer blocked", ErrPricingMaintenanceLeaseHeld)
}

// withCutoverRevisionDeferral marks opts for bulk cutover writes that defer the
// single CAS revision bump to the caller. Unexported capability — only this file.
func withCutoverRevisionDeferral(opts LocalPriceWriteOptions, auditRevision int64) LocalPriceWriteOptions {
	opts.skipRevisionBump = true
	opts.auditPricingRevision = auditRevision
	return opts
}

// GetAppliedPricingManifestByHash returns the applied record for a manifest hash.
func GetAppliedPricingManifestByHash(manifestHash string) (*AppliedPricingManifest, error) {
	manifestHash = strings.TrimSpace(manifestHash)
	if manifestHash == "" {
		return nil, fmt.Errorf("manifest hash is required")
	}
	var item AppliedPricingManifest
	err := DB.Where("manifest_hash = ?", manifestHash).First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrPricingCutoverNotFound
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// ListCommittedPublishPendingAppliedManifests returns apply or rollback records
// needing publish-only recovery.
func ListCommittedPublishPendingAppliedManifests(limit int) ([]AppliedPricingManifest, error) {
	if limit <= 0 {
		limit = 20
	}
	var rows []AppliedPricingManifest
	err := DB.Where("status IN ?", []string{
		AppliedPricingManifestStatusCommittedPublishPending,
		AppliedPricingManifestStatusRollbackPublishPending,
	}).Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// MarkAppliedPricingManifestPublishResult updates publish status without re-applying data.
// Rollback publish recovery returns to rolled_back rather than succeeded.
func MarkAppliedPricingManifestPublishResult(manifestHash string, published bool, publishErr string) error {
	manifestHash = strings.TrimSpace(manifestHash)
	if manifestHash == "" {
		return fmt.Errorf("manifest hash is required")
	}
	var current AppliedPricingManifest
	if err := DB.Where("manifest_hash = ?", manifestHash).First(&current).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrPricingCutoverNotFound
		}
		return err
	}
	now := common.GetTimestamp()
	fields := map[string]any{
		"updated_at": now,
	}
	if published {
		if current.Status == AppliedPricingManifestStatusRollbackPublishPending {
			fields["status"] = AppliedPricingManifestStatusRolledBack
		} else {
			fields["status"] = AppliedPricingManifestStatusSucceeded
		}
		fields["publish_error"] = ""
		fields["completed_at"] = now
	} else {
		if current.Status == AppliedPricingManifestStatusRollbackPublishPending || current.Status == AppliedPricingManifestStatusRolledBack {
			fields["status"] = AppliedPricingManifestStatusRollbackPublishPending
		} else {
			fields["status"] = AppliedPricingManifestStatusCommittedPublishPending
		}
		fields["publish_error"] = strings.TrimSpace(publishErr)
	}
	result := DB.Model(&AppliedPricingManifest{}).
		Where("id = ? AND status = ?", current.ID, current.Status).
		Updates(fields)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrPricingCutoverManifestDrift
	}
	return nil
}

// LockPricingRuntimeAuthorityTx exports the singleton FOR UPDATE fence for cutover txs.
func LockPricingRuntimeAuthorityTx(tx *gorm.DB, op string) error {
	return lockModelRegistryAuthorityTx(tx, op)
}

// WriteLocalCompletePriceForCutoverTx materializes one complete local row without
// bumping revision (caller performs a single CAS +1 at the end of the cutover tx).
func WriteLocalCompletePriceForCutoverTx(tx *gorm.DB, opts LocalPriceWriteOptions, auditRevision int64) (*ModelPricingOverride, error) {
	opts = withCutoverRevisionDeferral(opts, auditRevision)
	if strings.TrimSpace(opts.Origin) == "" {
		opts.Origin = ModelPricingOverrideOriginCutover
	}
	if strings.TrimSpace(opts.Reason) == "" {
		opts.Reason = ModelPricingRevisionReasonCutover
	}
	return WriteLocalCompletePriceTx(tx, opts)
}

// DeleteLocalPriceForCutoverTx deletes an alias/local row without revision bump.
func DeleteLocalPriceForCutoverTx(tx *gorm.DB, modelName, actor string, auditRevision int64) (*ModelPricingOverride, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction is required")
	}
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return nil, fmt.Errorf("model name is required")
	}
	var existing ModelPricingOverride
	err := tx.Where("model_name = ?", modelName).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	result := tx.Where("id = ?", existing.ID).Delete(&ModelPricingOverride{})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, nil
	}
	oldHash := strings.TrimSpace(existing.ConfigHash)
	if oldHash == "" {
		if cfg, ok, parseErr := ParseModelPricingConfig(existing.PricingConfig); parseErr == nil && ok {
			oldHash, _ = ModelPricingConfigHash(cfg)
		}
	}
	audit := ModelPricingRevision{
		CanonicalModelID: modelName,
		PricingRevision:  auditRevision,
		OldConfig:        existing.PricingConfig,
		NewConfig:        "",
		OldConfigHash:    oldHash,
		NewConfigHash:    "",
		Origin:           existing.Origin,
		Actor:            strings.TrimSpace(actor),
		Reason:           ModelPricingRevisionReasonCutover,
		CreatedAt:        common.GetTimestamp(),
	}
	if err := tx.Create(&audit).Error; err != nil {
		return nil, err
	}
	return &existing, nil
}

// CaptureOverridesSnapshotTx loads all current local price rows for rollback.
func CaptureOverridesSnapshotTx(tx *gorm.DB) ([]ModelPricingOverride, error) {
	var rows []ModelPricingOverride
	if err := tx.Order("model_name ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// CapturePoliciesSnapshotTx loads billing modifier policies for rollback.
func CapturePoliciesSnapshotTx(tx *gorm.DB) ([]BillingModifierPolicy, error) {
	var rows []BillingModifierPolicy
	if err := tx.Order("policy_key ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// UpsertBillingModifierPolicyForCutoverTx writes/updates the live policy with audit,
// without bumping pricing revision (cutover CAS owns the single bump).
func UpsertBillingModifierPolicyForCutoverTx(tx *gorm.DB, doc BillingModifierPolicyDocument, actor string, auditRevision int64) (*BillingModifierPolicy, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction is required")
	}
	payload, hash, err := MarshalBillingModifierPolicyDocument(doc)
	if err != nil {
		return nil, err
	}
	now := common.GetTimestamp()
	var existing BillingModifierPolicy
	err = tx.Where("policy_key = ?", BillingModifierPolicyKeyDefault).First(&existing).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if err == nil {
		if existing.PolicyHash == hash {
			return &existing, nil
		}
		oldJSON := existing.PolicyJSON
		oldHash := existing.PolicyHash
		existing.SchemaVersion = BillingModifierPolicySchemaV1
		existing.PolicyJSON = payload
		existing.PolicyHash = hash
		existing.Version = existing.Version + 1
		existing.Actor = strings.TrimSpace(actor)
		existing.UpdatedAt = now
		if err := tx.Save(&existing).Error; err != nil {
			return nil, err
		}
		audit := BillingModifierPolicyRevision{
			PolicyKey:       BillingModifierPolicyKeyDefault,
			SchemaVersion:   BillingModifierPolicySchemaV1,
			OldPolicyJSON:   oldJSON,
			NewPolicyJSON:   payload,
			OldPolicyHash:   oldHash,
			NewPolicyHash:   hash,
			PricingRevision: auditRevision,
			Actor:           strings.TrimSpace(actor),
			Reason:          ModelPricingRevisionReasonCutover,
			CreatedAt:       now,
		}
		if err := tx.Create(&audit).Error; err != nil {
			return nil, err
		}
		return &existing, nil
	}

	item := BillingModifierPolicy{
		PolicyKey:     BillingModifierPolicyKeyDefault,
		SchemaVersion: BillingModifierPolicySchemaV1,
		PolicyJSON:    payload,
		PolicyHash:    hash,
		Version:       1,
		Actor:         strings.TrimSpace(actor),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := tx.Create(&item).Error; err != nil {
		return nil, err
	}
	audit := BillingModifierPolicyRevision{
		PolicyKey:       BillingModifierPolicyKeyDefault,
		SchemaVersion:   BillingModifierPolicySchemaV1,
		OldPolicyJSON:   "",
		NewPolicyJSON:   payload,
		OldPolicyHash:   "",
		NewPolicyHash:   hash,
		PricingRevision: auditRevision,
		Actor:           strings.TrimSpace(actor),
		Reason:          ModelPricingRevisionReasonCutover,
		CreatedAt:       now,
	}
	if err := tx.Create(&audit).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

// ApplyTaskSettlementCaptureTx freezes the complete F2 billing decision on an unfinished task.
func ApplyTaskSettlementCaptureTx(tx *gorm.DB, capture PricingCutoverTaskCapture) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	required := []struct{ name, value string }{
		{"requested model id", capture.RequestedModelID}, {"origin model name", capture.OriginModelName},
		{"canonical model id", capture.CanonicalModelID}, {"authority", capture.Authority},
		{"config JSON", capture.ConfigJSON}, {"config hash", capture.ConfigHash},
		{"policy key", capture.PolicyKey}, {"policy JSON", capture.PolicyJSON},
		{"policy hash", capture.PolicyHash}, {"generation inputs hash", capture.GenerationInputsHash},
		{"manifest hash", capture.ManifestHash},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("pricing cutover task capture %s is required", field.name)
		}
	}
	if capture.Authority != "local" && capture.Authority != "official" {
		return fmt.Errorf("pricing cutover task capture authority %q is invalid", capture.Authority)
	}
	if capture.PricingRevision <= 0 {
		return fmt.Errorf("pricing cutover task capture revision must be positive")
	}
	configSum := sha256.Sum256([]byte(capture.ConfigJSON))
	if fmt.Sprintf("%x", configSum) != strings.TrimSpace(capture.ConfigHash) {
		return fmt.Errorf("pricing cutover task capture config hash mismatch")
	}
	config, ok, err := ParseModelPricingConfig(capture.ConfigJSON)
	if err != nil || !ok || ValidateCompleteModelPricingConfig(config) != nil {
		return fmt.Errorf("pricing cutover task capture config is invalid")
	}
	policySum := sha256.Sum256([]byte(capture.PolicyJSON))
	if fmt.Sprintf("%x", policySum) != strings.TrimSpace(capture.PolicyHash) {
		return fmt.Errorf("pricing cutover task capture policy hash mismatch")
	}
	var policyEnvelope struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal([]byte(capture.PolicyJSON), &policyEnvelope); err != nil || policyEnvelope.SchemaVersion <= 0 {
		return fmt.Errorf("pricing cutover task capture policy is invalid")
	}

	var task Task
	if err := tx.Where("id = ?", capture.TaskRowID).First(&task).Error; err != nil {
		return err
	}
	if task.PrivateData.BillingContext == nil {
		task.PrivateData.BillingContext = &TaskBillingContext{}
	}
	bc := task.PrivateData.BillingContext
	bc.RequestedModelID = strings.TrimSpace(capture.RequestedModelID)
	bc.OriginModelName = strings.TrimSpace(capture.OriginModelName)
	bc.CanonicalModelID = strings.TrimSpace(capture.CanonicalModelID)
	bc.Authority = capture.Authority
	bc.ConfigJSON = capture.ConfigJSON
	bc.ConfigHash = strings.TrimSpace(capture.ConfigHash)
	bc.PolicyKey = strings.TrimSpace(capture.PolicyKey)
	bc.PolicyJSON = capture.PolicyJSON
	bc.PolicyHash = strings.TrimSpace(capture.PolicyHash)
	bc.Revision = capture.PricingRevision
	bc.OfficialSnapshotID = strings.TrimSpace(capture.OfficialSnapshotID)
	bc.GenerationInputsHash = strings.TrimSpace(capture.GenerationInputsHash)
	bc.CapturedConfigHash, bc.CapturedPolicyHash, bc.CapturedPricingRevision = bc.ConfigHash, bc.PolicyHash, bc.Revision
	switch config.Mode {
	case ModelPricingModePerRequest:
		bc.ModelPrice, bc.ModelRatio, bc.PerCallBilling = *config.Price, 0, true
	case ModelPricingModePerToken:
		bc.ModelPrice, bc.ModelRatio, bc.PerCallBilling = 0, *config.Ratio, false
	}
	task.UpdatedAt = common.GetTimestamp()
	return tx.Model(&Task{}).Where("id = ?", task.ID).Updates(map[string]any{
		"private_data": task.PrivateData, "updated_at": task.UpdatedAt,
	}).Error
}

// RestoreTaskBillingContextTx restores a previous billing context JSON snapshot.
func RestoreTaskBillingContextTx(tx *gorm.DB, taskRowID int64, previousJSON string) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	var private TaskPrivateData
	if strings.TrimSpace(previousJSON) != "" {
		if err := common.Unmarshal([]byte(previousJSON), &private); err != nil {
			return err
		}
	}
	return tx.Model(&Task{}).Where("id = ?", taskRowID).Updates(map[string]any{
		"private_data": private,
		"updated_at":   common.GetTimestamp(),
	}).Error
}

// BuildPricingCutoverGenerationInputsHashTx derives the exact post-write generation identity.
func BuildPricingCutoverGenerationInputsHashTx(tx *gorm.DB, revision int64, officialSnapshotID string) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("transaction is required")
	}
	officialSnapshotID = strings.TrimSpace(officialSnapshotID)
	var officialRows []OfficialModelPrice
	if officialSnapshotID != "" {
		if err := tx.Where("snapshot_id = ?", officialSnapshotID).Find(&officialRows).Error; err != nil {
			return "", err
		}
		if len(officialRows) == 0 {
			return "", fmt.Errorf("official pricing snapshot %q has no rows", officialSnapshotID)
		}
	}
	var aliases []CatalogModelAlias
	if officialSnapshotID != "" {
		if err := tx.Where("snapshot_id = ?", officialSnapshotID).Order("precedence DESC, id ASC").Find(&aliases).Error; err != nil {
			return "", err
		}
	}
	var overrides []ModelPricingOverride
	if err := tx.Order("model_name ASC").Find(&overrides).Error; err != nil {
		return "", err
	}
	var policies []BillingModifierPolicy
	if err := tx.Order("policy_key ASC").Find(&policies).Error; err != nil {
		return "", err
	}
	gen, err := buildShadowPricingGenerationFromInputs(revision, officialSnapshotID, officialRows, aliases, overrides, policies)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(gen.BuiltFromInputsHash) == "" {
		return "", fmt.Errorf("pricing cutover generation inputs hash is empty")
	}
	return gen.BuiltFromInputsHash, nil
}

// RestoreOverridesSnapshotTx replaces current overrides with the exact snapshot set.
// It does not bump revision; caller owns CAS.
func RestoreOverridesSnapshotTx(tx *gorm.DB, snapshot []ModelPricingOverride, actor string, auditRevision int64) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	var current []ModelPricingOverride
	if err := tx.Find(&current).Error; err != nil {
		return err
	}
	want := make(map[string]ModelPricingOverride, len(snapshot))
	for _, row := range snapshot {
		want[row.ModelName] = row
	}
	// Delete rows not in snapshot.
	for _, cur := range current {
		if _, ok := want[cur.ModelName]; ok {
			continue
		}
		if _, err := DeleteLocalPriceForCutoverTx(tx, cur.ModelName, actor, auditRevision); err != nil {
			return err
		}
	}
	// Upsert snapshot rows (including historical alias keys).
	for _, row := range snapshot {
		cfg, ok, err := ParseModelPricingConfig(row.PricingConfig)
		if err != nil {
			return err
		}
		if !ok {
			// Preserve opaque payload if parse fails: raw write.
			var existing ModelPricingOverride
			err := tx.Where("model_name = ?", row.ModelName).First(&existing).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				item := row
				item.ID = 0
				if err := tx.Create(&item).Error; err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if err := tx.Model(&existing).Updates(map[string]any{
				"pricing_config": row.PricingConfig,
				"config_hash":    row.ConfigHash,
				"origin":         row.Origin,
				"actor":          row.Actor,
				"version":        row.Version,
				"updated_at":     common.GetTimestamp(),
			}).Error; err != nil {
				return err
			}
			continue
		}
		opts := withCutoverRevisionDeferral(LocalPriceWriteOptions{
			CanonicalModelID: row.ModelName,
			Config:           cfg,
			Origin:           row.Origin,
			Actor:            actor,
			Reason:           ModelPricingRevisionReasonRollback,
			AllowSparse:      true,
			AllowAliasKey:    true,
		}, auditRevision)
		if _, err := WriteLocalCompletePriceTx(tx, opts); err != nil {
			return err
		}
	}
	// The helper writes above create immutable rollback audits. Replace the live
	// rows once more from the captured snapshot so provenance, versions, IDs,
	// and timestamps are restored byte-for-byte rather than rewritten as new state.
	if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&ModelPricingOverride{}).Error; err != nil {
		return err
	}
	for _, row := range snapshot {
		item := row
		if err := tx.Create(&item).Error; err != nil {
			return err
		}
	}
	return nil
}

// RestorePoliciesSnapshotTx restores policy rows exactly (no revision bump).
func RestorePoliciesSnapshotTx(tx *gorm.DB, snapshot []BillingModifierPolicy, actor string, auditRevision int64) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	var current []BillingModifierPolicy
	if err := tx.Find(&current).Error; err != nil {
		return err
	}
	want := make(map[string]BillingModifierPolicy, len(snapshot))
	for _, row := range snapshot {
		want[row.PolicyKey] = row
	}
	for _, cur := range current {
		if _, ok := want[cur.PolicyKey]; ok {
			continue
		}
		if err := tx.Where("id = ?", cur.ID).Delete(&BillingModifierPolicy{}).Error; err != nil {
			return err
		}
	}
	now := common.GetTimestamp()
	for _, row := range snapshot {
		var existing BillingModifierPolicy
		err := tx.Where("policy_key = ?", row.PolicyKey).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			item := row
			item.ID = 0
			item.CreatedAt = now
			item.UpdatedAt = now
			if err := tx.Create(&item).Error; err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		oldJSON, oldHash := existing.PolicyJSON, existing.PolicyHash
		if err := tx.Model(&existing).Updates(map[string]any{
			"schema_version": row.SchemaVersion,
			"policy_json":    row.PolicyJSON,
			"policy_hash":    row.PolicyHash,
			"version":        row.Version,
			"actor":          strings.TrimSpace(actor),
			"updated_at":     now,
		}).Error; err != nil {
			return err
		}
		if oldHash != row.PolicyHash {
			audit := BillingModifierPolicyRevision{
				PolicyKey:       row.PolicyKey,
				SchemaVersion:   row.SchemaVersion,
				OldPolicyJSON:   oldJSON,
				NewPolicyJSON:   row.PolicyJSON,
				OldPolicyHash:   oldHash,
				NewPolicyHash:   row.PolicyHash,
				PricingRevision: auditRevision,
				Actor:           strings.TrimSpace(actor),
				Reason:          ModelPricingRevisionReasonRollback,
				CreatedAt:       now,
			}
			if err := tx.Create(&audit).Error; err != nil {
				return err
			}
		}
	}
	// Preserve the immutable audits emitted above, then restore the live policy
	// rows exactly, including original actor, version, IDs, and timestamps.
	if err := tx.Session(&gorm.Session{AllowGlobalUpdate: true}).Delete(&BillingModifierPolicy{}).Error; err != nil {
		return err
	}
	for _, row := range snapshot {
		item := row
		if err := tx.Create(&item).Error; err != nil {
			return err
		}
	}
	return nil
}

// MarshalRollbackSnapshot encodes a rollback snapshot for persistence.
func MarshalRollbackSnapshot(snap PricingCutoverRollbackSnapshot) (string, error) {
	payload, err := common.Marshal(snap)
	if err != nil {
		return "", err
	}
	return string(payload), nil
}

// UnmarshalRollbackSnapshot decodes a stored rollback snapshot.
func UnmarshalRollbackSnapshot(raw string) (PricingCutoverRollbackSnapshot, error) {
	var snap PricingCutoverRollbackSnapshot
	if strings.TrimSpace(raw) == "" {
		return snap, fmt.Errorf("empty rollback snapshot")
	}
	if err := common.Unmarshal([]byte(raw), &snap); err != nil {
		return snap, err
	}
	return snap, nil
}

// SelectionHashFromIDs builds a stable hash of selected candidate IDs + alias resolutions.
func SelectionHashFromIDs(candidateIDs []string, aliasResolutions map[string]string) string {
	ids := append([]string(nil), candidateIDs...)
	sort.Strings(ids)
	parts := make([]string, 0, len(ids)+len(aliasResolutions)+1)
	parts = append(parts, "ids="+strings.Join(ids, ","))
	if len(aliasResolutions) > 0 {
		keys := make([]string, 0, len(aliasResolutions))
		for k := range aliasResolutions {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, "alias:"+k+"="+aliasResolutions[k])
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return fmt.Sprintf("%x", sum)
}

// HashPricingCutoverEvidence is a helper for tests/audit.
func HashPricingCutoverEvidence(ev PricingCutoverApplyEvidence) (string, error) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum), nil
}

// LeaseStillHeld reports whether the lease is currently valid for owner+token.
func LeaseStillHeld(owner, token string) (bool, error) {
	var lease PricingMaintenanceLease
	err := DB.First(&lease, PricingMaintenanceLeaseSingletonID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	now := common.GetTimestamp()
	if lease.LockedUntil < now {
		return false, nil
	}
	return lease.Owner == strings.TrimSpace(owner) && lease.LeaseToken == strings.TrimSpace(token), nil
}

// EnsurePricingMaintenanceLeaseRow creates an empty singleton for tests.
func EnsurePricingMaintenanceLeaseRow() error {
	var lease PricingMaintenanceLease
	err := DB.First(&lease, PricingMaintenanceLeaseSingletonID).Error
	if err == nil {
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return DB.Create(&PricingMaintenanceLease{
		ID:        PricingMaintenanceLeaseSingletonID,
		CreatedAt: time.Now().Unix(),
		UpdatedAt: time.Now().Unix(),
	}).Error
}
