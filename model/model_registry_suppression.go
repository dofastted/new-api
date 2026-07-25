package model

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// registryAuthorityLockHook is an optional test hook around the cross-dialect
// serialization lock used by draft create / official delete+suppress / restore.
// phase is "before_lock" or "locked"; op is "create_drafts", "delete", or "restore".
// Production code never sets this.
var registryAuthorityLockHook func(phase, op string)

// lockModelRegistryAuthorityTx serializes registry suppression lifecycle ops
// across SQLite/MySQL/Postgres by locking the primary pricing_runtime_state
// singleton row until the surrounding transaction ends.
//
// It does NOT bump pricing revision — metadata-only operations must not move
// the pricing generation counter. MySQL gap locks alone are insufficient; the
// existing primary row gives a portable current-read serialization point.
func lockModelRegistryAuthorityTx(tx *gorm.DB, op string) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	if hook := registryAuthorityLockHook; hook != nil {
		hook("before_lock", op)
	}
	if _, err := ensurePricingRuntimeStateRowTx(tx); err != nil {
		return err
	}
	var state PricingRuntimeState
	// Prefer GORM clause.Locking (emits SELECT ... FOR UPDATE on MySQL/Postgres).
	// SQLite accepts/ignores FOR UPDATE while still serializing writers.
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
		return err
	}
	if hook := registryAuthorityLockHook; hook != nil {
		hook("locked", op)
	}
	return nil
}


// ResolveCanonicalModelID maps a requested model/alias name to its canonical
// family ID using the active catalog alias generation. Local-only names resolve
// to themselves (self-canonical).
func ResolveCanonicalModelID(name string) (string, error) {
	return ResolveCanonicalModelIDTx(DB, name)
}

// ResolveCanonicalModelIDTx is the transaction-safe form used by local price
// writers that already hold a primary-DB transaction (SQLite would deadlock if
// we opened a second connection via the global DB handle).
func ResolveCanonicalModelIDTx(tx *gorm.DB, name string) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("transaction is required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("model name is required")
	}
	snapshotID, err := getActiveOfficialPricingSnapshotIDTx(tx)
	if err != nil {
		return "", err
	}
	if snapshotID == "" {
		return name, nil
	}
	var alias CatalogModelAlias
	err = tx.Where(
		"snapshot_id = ? AND normalized_expression = ? AND match_kind = ?",
		snapshotID, strings.ToLower(name), CatalogAliasMatchExact,
	).First(&alias).Error
	if err == nil && strings.TrimSpace(alias.CanonicalModelID) != "" {
		return strings.TrimSpace(alias.CanonicalModelID), nil
	}
	if err != nil && err != gorm.ErrRecordNotFound {
		return "", err
	}
	return name, nil
}

// IsOfficialDiscoveredCanonical reports whether the canonical ID currently has
// an official catalog price row (any lifecycle). Local-only self-canonical IDs
// without official discovery return false and must not invent suppressions.
func IsOfficialDiscoveredCanonical(canonical string) (bool, error) {
	canonical = strings.TrimSpace(canonical)
	if canonical == "" {
		return false, nil
	}
	var count int64
	err := DB.Model(&OfficialModelPrice{}).
		Where("active = ? AND model_name = ?", true, canonical).
		Count(&count).Error
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// OfficialSuppressionEvidence captures generation evidence written with a
// suppression tombstone so restores/audits can explain the source.
type OfficialSuppressionEvidence struct {
	SourceSnapshotID    string
	SourceCandidateHash string
	SourceRevision      int64
}

// LoadOfficialSuppressionEvidence loads active generation metadata for a
// canonical model at suppression time.
func LoadOfficialSuppressionEvidence(canonical string) (OfficialSuppressionEvidence, error) {
	var out OfficialSuppressionEvidence
	snapshotID, err := GetActiveOfficialPricingSnapshotID()
	if err != nil {
		return out, err
	}
	out.SourceSnapshotID = snapshotID
	if rev, revErr := GetPricingRuntimeRevision(); revErr == nil {
		out.SourceRevision = rev
	}
	if snapshotID == "" {
		return out, nil
	}
	var snap OfficialPricingSnapshot
	if err := DB.Where("snapshot_id = ?", snapshotID).First(&snap).Error; err == nil {
		out.SourceCandidateHash = snap.CandidateHash
	}
	// Prefer row-level content hash when present.
	var row OfficialModelPrice
	if err := DB.Where("active = ? AND model_name = ?", true, canonical).First(&row).Error; err == nil {
		if row.ContentHash != "" {
			out.SourceCandidateHash = row.ContentHash
		}
		if row.SnapshotID != "" {
			out.SourceSnapshotID = row.SnapshotID
		}
	}
	return out, nil
}

// UpsertModelRegistrySuppressionTx writes/refreshes an active canonical
// suppression in the same transaction as a soft-delete. Idempotent on
// canonical key. Re-delete after restore re-activates and records new evidence.
// Caller must already hold lockModelRegistryAuthorityTx.
func UpsertModelRegistrySuppressionTx(tx *gorm.DB, suppression *ModelRegistrySuppression) error {
	if tx == nil {
		tx = DB
	}
	if suppression == nil {
		return fmt.Errorf("suppression is required")
	}
	suppression.CanonicalModelID = strings.TrimSpace(suppression.CanonicalModelID)
	if suppression.CanonicalModelID == "" {
		return fmt.Errorf("canonical_model_id is required")
	}
	if strings.TrimSpace(suppression.ModelName) == "" {
		suppression.ModelName = suppression.CanonicalModelID
	}
	now := common.GetTimestamp()
	if suppression.CreatedAt == 0 {
		suppression.CreatedAt = now
	}
	suppression.UpdatedAt = now
	suppression.Status = ModelRegistrySuppressionStatusActive
	// Fresh delete evidence; clear any prior restore markers.
	suppression.RestoredBy = ""
	suppression.RestoredAt = 0

	var existing ModelRegistrySuppression
	err := tx.Where("canonical_model_id = ?", suppression.CanonicalModelID).First(&existing).Error
	if err == nil {
		suppression.ID = existing.ID
		suppression.CreatedAt = existing.CreatedAt
		return tx.Model(&existing).Select(
			"model_name", "status", "actor", "reason",
			"source_snapshot_id", "source_candidate_hash", "source_revision",
			"restored_by", "restored_at", "updated_at",
		).Updates(map[string]any{
			"model_name":            suppression.ModelName,
			"status":                ModelRegistrySuppressionStatusActive,
			"actor":                 suppression.Actor,
			"reason":                suppression.Reason,
			"source_snapshot_id":    suppression.SourceSnapshotID,
			"source_candidate_hash": suppression.SourceCandidateHash,
			"source_revision":       suppression.SourceRevision,
			"restored_by":           "",
			"restored_at":           0,
			"updated_at":            suppression.UpdatedAt,
		}).Error
	}
	if err != gorm.ErrRecordNotFound {
		return err
	}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "canonical_model_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"model_name", "status", "actor", "reason",
			"source_snapshot_id", "source_candidate_hash", "source_revision",
			"restored_by", "restored_at", "updated_at",
		}),
	}).Create(suppression).Error
}

// DeleteModelRegistryWithOptionalSuppression soft-deletes a registry row and,
// when the model is official-discovered, upserts an active canonical suppression
// in the same transaction under the registry authority lock. Does not touch
// official prices, aliases, abilities, channels, or logs. Local pricing
// overrides are left to the caller.
func DeleteModelRegistryWithOptionalSuppression(tx *gorm.DB, item *Model, actor, reason string) (suppressed bool, err error) {
	if tx == nil {
		return false, fmt.Errorf("transaction is required")
	}
	if item == nil || item.Id == 0 {
		return false, fmt.Errorf("model is required")
	}
	// Resolve + evidence reads use the global DB and must run BEFORE the
	// authority lock. Taking the singleton FOR UPDATE on `tx` then touching
	// pricing_runtime_state via another connection deadlocks SQLite and can
	// stall MySQL/Postgres under connection pools.
	canonical, err := ResolveCanonicalModelID(item.ModelName)
	if err != nil {
		return false, err
	}
	official, err := IsOfficialDiscoveredCanonical(canonical)
	if err != nil {
		return false, err
	}
	var evidence OfficialSuppressionEvidence
	if official {
		evidence, err = LoadOfficialSuppressionEvidence(canonical)
		if err != nil {
			return false, err
		}
		if reason == "" {
			reason = "admin_delete"
		}
	}

	if err := lockModelRegistryAuthorityTx(tx, "delete"); err != nil {
		return false, err
	}
	if official {
		suppression := &ModelRegistrySuppression{
			CanonicalModelID:    canonical,
			ModelName:           item.ModelName,
			Status:              ModelRegistrySuppressionStatusActive,
			Actor:               actor,
			Reason:              reason,
			SourceSnapshotID:    evidence.SourceSnapshotID,
			SourceCandidateHash: evidence.SourceCandidateHash,
			SourceRevision:      evidence.SourceRevision,
		}
		if err := UpsertModelRegistrySuppressionTx(tx, suppression); err != nil {
			return false, err
		}
		suppressed = true
	}
	if err := tx.Delete(item).Error; err != nil {
		return false, err
	}
	return suppressed, nil
}

// MarkModelRegistrySuppressionRestoredTx marks matching active suppressions as
// restored without discarding delete actor/reason/source evidence.
func MarkModelRegistrySuppressionRestoredTx(tx *gorm.DB, canonical, actor string) error {
	if tx == nil {
		tx = DB
	}
	canonical = strings.TrimSpace(canonical)
	if canonical == "" {
		return fmt.Errorf("canonical_model_id is required")
	}
	now := common.GetTimestamp()
	return tx.Model(&ModelRegistrySuppression{}).
		Where("(canonical_model_id = ? OR model_name = ?) AND (status = ? OR status = '' OR status IS NULL)",
			canonical, canonical, ModelRegistrySuppressionStatusActive).
		Updates(map[string]any{
			"status":      ModelRegistrySuppressionStatusRestored,
			"restored_by": actor,
			"restored_at": now,
			"updated_at":  now,
		}).Error
}

// ClearModelRegistrySuppressionTx is retained for tests that need a hard wipe.
// Production restore uses MarkModelRegistrySuppressionRestoredTx.
func ClearModelRegistrySuppressionTx(tx *gorm.DB, canonical string) error {
	if tx == nil {
		tx = DB
	}
	canonical = strings.TrimSpace(canonical)
	if canonical == "" {
		return fmt.Errorf("canonical_model_id is required")
	}
	return tx.Where("canonical_model_id = ? OR model_name = ?", canonical, canonical).
		Delete(&ModelRegistrySuppression{}).Error
}

// GetModelRegistrySuppression loads one suppression by canonical or model name
// (any status). Prefer GetActiveModelRegistrySuppression for activation checks.
func GetModelRegistrySuppression(key string) (*ModelRegistrySuppression, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("suppression key is required")
	}
	var item ModelRegistrySuppression
	err := DB.Where("canonical_model_id = ? OR model_name = ?", key, key).First(&item).Error
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// GetActiveModelRegistrySuppression loads an active (or legacy-empty) suppression.
func GetActiveModelRegistrySuppression(key string) (*ModelRegistrySuppression, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("suppression key is required")
	}
	var item ModelRegistrySuppression
	err := DB.Where(
		"(canonical_model_id = ? OR model_name = ?) AND (status = ? OR status = '' OR status IS NULL)",
		key, key, ModelRegistrySuppressionStatusActive,
	).First(&item).Error
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// ListModelRegistrySuppressions returns all suppressions (active + history)
// newest first for audit UI. Callers distinguish status client-side.
func ListModelRegistrySuppressions() ([]ModelRegistrySuppression, error) {
	var items []ModelRegistrySuppression
	err := DB.Order("updated_at DESC, id DESC").Find(&items).Error
	return items, err
}

// ListActiveModelRegistrySuppressions returns only active suppressions.
func ListActiveModelRegistrySuppressions() ([]ModelRegistrySuppression, error) {
	var items []ModelRegistrySuppression
	err := DB.Where("status = ? OR status = '' OR status IS NULL", ModelRegistrySuppressionStatusActive).
		Order("updated_at DESC, id DESC").Find(&items).Error
	return items, err
}

// RestoreModelRegistryDraft marks the suppression restored (retaining delete
// evidence), purges any live/soft-deleted registry row for the canonical family,
// and creates a fresh minimal draft (status=0). It never keeps prior description,
// icon, pricing_config, SyncOfficial, ability, or routing fields.
func RestoreModelRegistryDraft(canonical, actor string) (*Model, error) {
	canonical = strings.TrimSpace(canonical)
	if canonical == "" {
		return nil, fmt.Errorf("canonical_model_id is required")
	}
	if strings.TrimSpace(actor) == "" {
		actor = "root"
	}
	var restored *Model
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := lockModelRegistryAuthorityTx(tx, "restore"); err != nil {
			return err
		}

		// Capture model_name from any existing suppression row for cleanup.
		var existingSup ModelRegistrySuppression
		supErr := tx.Where("canonical_model_id = ? OR model_name = ?", canonical, canonical).
			First(&existingSup).Error
		if supErr != nil && supErr != gorm.ErrRecordNotFound {
			return supErr
		}

		if err := MarkModelRegistrySuppressionRestoredTx(tx, canonical, actor); err != nil {
			return err
		}

		// Always purge live and soft-deleted rows for the canonical (and the
		// originally deleted model_name when it differed, e.g. alias storage).
		purgeNames := []string{canonical}
		if name := strings.TrimSpace(existingSup.ModelName); name != "" && name != canonical {
			purgeNames = append(purgeNames, name)
		}
		if err := tx.Unscoped().Where("model_name IN ?", purgeNames).Delete(&Model{}).Error; err != nil {
			return err
		}

		now := common.GetTimestamp()
		draft := &Model{
			ModelName:    canonical,
			Status:       0,
			SyncOfficial: 0,
			NameRule:     NameRuleExact,
			CreatedTime:  now,
			UpdatedTime:  now,
		}
		if err := draft.InsertTx(tx); err != nil {
			return err
		}
		// InsertTx may leave zero fields as GORM defaults on the in-memory
		// struct; reload authoritative row values for the API response.
		if err := tx.First(draft, draft.Id).Error; err != nil {
			return err
		}
		restored = draft
		return nil
	})
	if err != nil {
		return nil, err
	}
	return restored, nil
}
