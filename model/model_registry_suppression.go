package model

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ResolveCanonicalModelID maps a requested model/alias name to its canonical
// family ID using the active catalog alias generation. Local-only names resolve
// to themselves (self-canonical).
func ResolveCanonicalModelID(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("model name is required")
	}
	snapshotID, err := GetActiveOfficialPricingSnapshotID()
	if err != nil {
		return "", err
	}
	if snapshotID == "" {
		return name, nil
	}
	var alias CatalogModelAlias
	err = DB.Where(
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

// UpsertModelRegistrySuppressionTx writes/refreshes a canonical suppression in
// the same transaction as a soft-delete. Idempotent on canonical key.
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

	// Upsert by unique canonical_model_id. Preserve original created_at when
	// the row already exists by reading first.
	var existing ModelRegistrySuppression
	err := tx.Where("canonical_model_id = ?", suppression.CanonicalModelID).First(&existing).Error
	if err == nil {
		suppression.ID = existing.ID
		suppression.CreatedAt = existing.CreatedAt
		return tx.Model(&existing).Updates(map[string]any{
			"model_name":            suppression.ModelName,
			"actor":                 suppression.Actor,
			"reason":                suppression.Reason,
			"source_snapshot_id":    suppression.SourceSnapshotID,
			"source_candidate_hash": suppression.SourceCandidateHash,
			"source_revision":       suppression.SourceRevision,
			"updated_at":            suppression.UpdatedAt,
		}).Error
	}
	if err != gorm.ErrRecordNotFound {
		return err
	}
	return tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "canonical_model_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"model_name", "actor", "reason",
			"source_snapshot_id", "source_candidate_hash", "source_revision", "updated_at",
		}),
	}).Create(suppression).Error
}

// DeleteModelRegistryWithOptionalSuppression soft-deletes a registry row and,
// when the model is official-discovered, upserts a canonical suppression in the
// same transaction. Does not touch official prices, aliases, abilities, channels,
// or logs. Local pricing overrides are left to the caller.
func DeleteModelRegistryWithOptionalSuppression(tx *gorm.DB, item *Model, actor, reason string) (suppressed bool, err error) {
	if tx == nil {
		return false, fmt.Errorf("transaction is required")
	}
	if item == nil || item.Id == 0 {
		return false, fmt.Errorf("model is required")
	}
	canonical, err := ResolveCanonicalModelID(item.ModelName)
	if err != nil {
		return false, err
	}
	official, err := IsOfficialDiscoveredCanonical(canonical)
	if err != nil {
		return false, err
	}
	if official {
		evidence, evErr := LoadOfficialSuppressionEvidence(canonical)
		if evErr != nil {
			return false, evErr
		}
		if reason == "" {
			reason = "admin_delete"
		}
		suppression := &ModelRegistrySuppression{
			CanonicalModelID:    canonical,
			ModelName:           item.ModelName,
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

// ClearModelRegistrySuppressionTx removes a suppression tombstone.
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

// GetModelRegistrySuppression loads one suppression by canonical or model name.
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

// ListModelRegistrySuppressions returns all suppressions newest first.
func ListModelRegistrySuppressions() ([]ModelRegistrySuppression, error) {
	var items []ModelRegistrySuppression
	err := DB.Order("updated_at DESC, id DESC").Find(&items).Error
	return items, err
}

// RestoreModelRegistryDraft clears the suppression for a canonical family and
// creates a fresh minimal draft (status=0). It never restores old metadata,
// status, ability, routing, or price generations.
func RestoreModelRegistryDraft(canonical, actor string) (*Model, error) {
	canonical = strings.TrimSpace(canonical)
	if canonical == "" {
		return nil, fmt.Errorf("canonical_model_id is required")
	}
	var restored *Model
	err := DB.Transaction(func(tx *gorm.DB) error {
		if err := ClearModelRegistrySuppressionTx(tx, canonical); err != nil {
			return err
		}
		// If a non-deleted row already exists, do not overwrite it.
		var existing Model
		err := tx.Where("model_name = ?", canonical).First(&existing).Error
		if err == nil {
			restored = &existing
			return nil
		}
		if err != gorm.ErrRecordNotFound {
			return err
		}
		// Soft-deleted same name: permanently remove the tombstone row so the
		// unique (model_name, deleted_at) index allows a fresh draft.
		if err := tx.Unscoped().Where("model_name = ?", canonical).Delete(&Model{}).Error; err != nil {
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
		_ = actor // actor retained for future audit log; suppression clear is the durable record
		return nil
	})
	if err != nil {
		return nil, err
	}
	return restored, nil
}
