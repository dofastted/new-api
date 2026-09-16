package model

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"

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
	// SQLite ignores FOR UPDATE. A no-op singleton update acquires its write
	// reservation so another pointer writer cannot pass this authority fence.
	// Repeating it in one transaction is safe for nested pricing helpers.
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		if err := tx.Exec(
			"UPDATE pricing_runtime_state SET updated_at = updated_at WHERE id = ?",
			PricingRuntimeStateSingletonID,
		).Error; err != nil {
			return err
		}
	}
	// GORM emits SELECT ... FOR UPDATE on MySQL/Postgres.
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

// ResolveCanonicalModelIDTx resolves against the authoritative singleton pointer
// and its generation-bound aliases within the caller's transaction. Exact aliases
// win before canonically ordered patterns; local-only names remain self-canonical.
func ResolveCanonicalModelIDTx(tx *gorm.DB, name string) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("transaction is required")
	}
	var state PricingRuntimeState
	if err := tx.First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
		return "", err
	}
	return resolveCanonicalModelIDForStateTx(tx, name, state)
}

// ResolveCanonicalModelIDForStateTx resolves using a runtime state already
// captured under the caller's pricing authority lock.
func ResolveCanonicalModelIDForStateTx(tx *gorm.DB, name string, state PricingRuntimeState) (string, error) {
	return resolveCanonicalModelIDForStateTx(tx, name, state)
}

func resolveCanonicalModelIDForStateTx(tx *gorm.DB, name string, state PricingRuntimeState) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("transaction is required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("model name is required")
	}
	snapshotID := strings.TrimSpace(state.ActiveOfficialSnapshotID)
	if snapshotID == "" {
		return name, nil
	}
	var aliases []CatalogModelAlias
	if err := tx.Where("snapshot_id = ?", snapshotID).Find(&aliases).Error; err != nil {
		return "", err
	}
	normalized := strings.ToLower(name)
	patterns := make([]pricingruntime.AliasBinding, 0, len(aliases))
	for _, alias := range aliases {
		expression := strings.ToLower(strings.TrimSpace(alias.NormalizedExpression))
		canonical := strings.TrimSpace(alias.CanonicalModelID)
		if expression == "" || canonical == "" {
			return "", fmt.Errorf("catalog alias has empty expression or canonical id")
		}
		switch strings.TrimSpace(alias.MatchKind) {
		case CatalogAliasMatchExact:
			if expression == normalized {
				return canonical, nil
			}
		case CatalogAliasMatchPattern:
			patterns = append(patterns, pricingruntime.AliasBinding{
				Expression: expression, MatchKind: pricingruntime.MatchPattern,
				CanonicalModelID: canonical, Provider: strings.TrimSpace(alias.Provider),
				Source: strings.TrimSpace(alias.Source), Evidence: strings.TrimSpace(alias.Evidence),
				Lifecycle: strings.TrimSpace(alias.Lifecycle), Precedence: alias.Precedence,
			})
		default:
			return "", fmt.Errorf("catalog alias %q has unsupported match kind %q", expression, alias.MatchKind)
		}
	}
	pricingruntime.SortPatternAliases(patterns)
	if err := pricingruntime.ValidatePatternAliasOverlaps(patterns); err != nil {
		return "", err
	}
	for _, alias := range patterns {
		if pricingruntime.MatchPatternAlias(alias.Expression, normalized) {
			return alias.CanonicalModelID, nil
		}
	}
	return name, nil
}

// OfficialSuppressionEvidence captures generation evidence written with a
// suppression tombstone so restores/audits can explain the source.
type OfficialSuppressionEvidence struct {
	SourceSnapshotID    string
	SourceCandidateHash string
	SourceRevision      int64
}

type officialSuppressionPointerEvidence struct {
	Official bool
	Evidence OfficialSuppressionEvidence
}

// loadOfficialSuppressionPointerEvidence binds classification and evidence to
// one singleton pointer read and one row from that exact immutable snapshot.
// It intentionally never consults active flags. An empty pointer or a canonical
// absent from the selected snapshot is non-official and has no evidence.
func loadOfficialSuppressionPointerEvidence(canonical string) (officialSuppressionPointerEvidence, error) {
	var state PricingRuntimeState
	if err := DB.First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
		return officialSuppressionPointerEvidence{}, err
	}
	return loadOfficialSuppressionPointerEvidenceTx(DB, canonical, state)
}

func loadOfficialSuppressionPointerEvidenceTx(tx *gorm.DB, canonical string, state PricingRuntimeState) (officialSuppressionPointerEvidence, error) {
	var out officialSuppressionPointerEvidence
	if tx == nil {
		return out, fmt.Errorf("transaction is required")
	}
	canonical = strings.TrimSpace(canonical)
	if canonical == "" {
		return out, nil
	}
	snapshotID := strings.TrimSpace(state.ActiveOfficialSnapshotID)
	if snapshotID == "" {
		return out, nil
	}

	var row OfficialModelPrice
	err := tx.Where("snapshot_id = ? AND model_name = ?", snapshotID, canonical).
		Order("id ASC").First(&row).Error
	if err == gorm.ErrRecordNotFound {
		return out, nil
	}
	if err != nil {
		return out, err
	}

	out.Official = true
	out.Evidence = OfficialSuppressionEvidence{
		SourceSnapshotID:    snapshotID,
		SourceCandidateHash: strings.TrimSpace(row.ContentHash),
		SourceRevision:      state.Revision,
	}
	if out.Evidence.SourceCandidateHash == "" {
		var snapshot OfficialPricingSnapshot
		err = tx.Where("snapshot_id = ?", snapshotID).First(&snapshot).Error
		if err != nil && err != gorm.ErrRecordNotFound {
			return officialSuppressionPointerEvidence{}, err
		}
		if err == nil {
			out.Evidence.SourceCandidateHash = strings.TrimSpace(snapshot.CandidateHash)
		}
	}
	return out, nil
}

// IsOfficialDiscoveredCanonical reports whether the canonical ID has an
// official catalog price row in the singleton pointer-selected snapshot (any
// lifecycle). Local-only self-canonical IDs must not invent suppressions.
func IsOfficialDiscoveredCanonical(canonical string) (bool, error) {
	decision, err := loadOfficialSuppressionPointerEvidence(canonical)
	return decision.Official, err
}

// LoadOfficialSuppressionEvidence loads pointer-selected generation metadata
// for a canonical model at suppression time. Missing pointer/row returns zero
// evidence and never falls back to active-row selectors.
func LoadOfficialSuppressionEvidence(canonical string) (OfficialSuppressionEvidence, error) {
	decision, err := loadOfficialSuppressionPointerEvidence(canonical)
	return decision.Evidence, err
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
	if err := lockModelRegistryAuthorityTx(tx, "delete"); err != nil {
		return false, err
	}
	var state PricingRuntimeState
	if err := tx.First(&state, PricingRuntimeStateSingletonID).Error; err != nil {
		return false, err
	}
	canonical, err := resolveCanonicalModelIDForStateTx(tx, item.ModelName, state)
	if err != nil {
		return false, err
	}
	decision, err := loadOfficialSuppressionPointerEvidenceTx(tx, canonical, state)
	if err != nil {
		return false, err
	}
	official := decision.Official
	evidence := decision.Evidence
	if official && reason == "" {
		reason = "admin_delete"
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
