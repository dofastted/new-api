package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/model"

	"gorm.io/gorm"
)

const maxModelPricingMutations = 1000

// saveModelPricingBatchAfterCanonicalResolutionTestHook pauses focused race
// tests after alias resolution while the runtime authority lock is still held.
var saveModelPricingBatchAfterCanonicalResolutionTestHook func()

type ModelPricingView struct {
	ModelName               string                    `json:"model_name"`
	Authority               model.AuthorityLevel      `json:"authority"`
	AuthorityModelName      string                    `json:"authority_model_name"`
	EffectiveConfig         model.ModelPricingConfig  `json:"effective_config"`
	ManualConfig            *model.ModelPricingConfig `json:"manual_config,omitempty"`
	ManualOrigin            string                    `json:"manual_origin,omitempty"`
	OfficialConfig          *model.ModelPricingConfig `json:"official_config,omitempty"`
	OfficialConfigHash      string                    `json:"official_config_hash,omitempty"`
	OfficialStale           bool                      `json:"official_stale"`
	OfficialRetired         bool                      `json:"official_retired,omitempty"`
	OfficialLifecycle       string                    `json:"official_lifecycle,omitempty"`
	OfficialLastConfirmedAt int64                     `json:"official_last_confirmed_at"`
	PricingConflict         bool                      `json:"pricing_conflict"`
}

type ModelPricingMutation struct {
	ModelName          string                   `json:"model_name"`
	Config             model.ModelPricingConfig `json:"config"`
	ExpectedConfigHash string                   `json:"expected_config_hash,omitempty"`
	ExpectedVersion    int64                    `json:"expected_version,omitempty"`
}

type ModelPricingAcknowledgement struct {
	ModelName          string `json:"model_name"`
	OfficialConfigHash string `json:"official_config_hash"`
}

type ModelPricingBatchRequest struct {
	Upserts     []ModelPricingMutation        `json:"upserts"`
	Restore     []string                      `json:"restore"`
	Acknowledge []ModelPricingAcknowledgement `json:"acknowledge"`
	Actor       string                        `json:"actor,omitempty"`
}

type ModelPricingBatchResult struct {
	Updated      int   `json:"updated"`
	Restored     int   `json:"restored"`
	Acknowledged int   `json:"acknowledged"`
	Revision     int64 `json:"revision"`
}

func SaveModelPricingBatch(_ context.Context, request ModelPricingBatchRequest) (*ModelPricingBatchResult, error) {
	var result *ModelPricingBatchResult
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = SaveModelPricingBatchTx(tx, request)
		return err
	})
	if err != nil {
		return nil, err
	}
	if result.Updated == 0 && result.Restored == 0 && result.Acknowledged == 0 {
		return result, nil
	}
	if err := RefreshModelPricingRuntime(); err != nil {
		return result, fmt.Errorf("model pricing was committed, but runtime refresh failed; automatic retry is pending: %w", err)
	}
	return result, nil
}

func SaveModelPricingBatchTx(tx *gorm.DB, request ModelPricingBatchRequest) (*ModelPricingBatchResult, error) {
	mutationCount := len(request.Upserts) + len(request.Restore) + len(request.Acknowledge)
	if mutationCount > maxModelPricingMutations {
		return nil, fmt.Errorf("too many model pricing mutations")
	}
	if mutationCount == 0 {
		return &ModelPricingBatchResult{}, nil
	}
	if err := model.LockPricingRuntimeAuthorityTx(tx, "model_pricing_batch"); err != nil {
		return nil, err
	}
	var runtimeState model.PricingRuntimeState
	if err := tx.First(&runtimeState, model.PricingRuntimeStateSingletonID).Error; err != nil {
		return nil, err
	}

	actor := strings.TrimSpace(request.Actor)
	operationNames := make(map[string]struct{}, len(request.Upserts)+len(request.Restore)+len(request.Acknowledge))
	for i := range request.Upserts {
		request.Upserts[i].ModelName = strings.TrimSpace(request.Upserts[i].ModelName)
		if err := addPricingOperationName(operationNames, request.Upserts[i].ModelName); err != nil {
			return nil, err
		}
	}
	request.Restore = normalizePricingModelNames(request.Restore)
	for _, modelName := range request.Restore {
		if err := addPricingOperationName(operationNames, modelName); err != nil {
			return nil, err
		}
	}
	for i := range request.Acknowledge {
		request.Acknowledge[i].ModelName = strings.TrimSpace(request.Acknowledge[i].ModelName)
		request.Acknowledge[i].OfficialConfigHash = strings.TrimSpace(request.Acknowledge[i].OfficialConfigHash)
		if request.Acknowledge[i].OfficialConfigHash == "" {
			return nil, fmt.Errorf("official pricing hash is required for %s", request.Acknowledge[i].ModelName)
		}
		if err := addPricingOperationName(operationNames, request.Acknowledge[i].ModelName); err != nil {
			return nil, err
		}
	}

	// Resolve every write/delete target through generation-bound aliases once.
	// Local-only exact names remain self-canonical. Must use the same tx to avoid
	// SQLite lock deadlocks against the open writer transaction.
	canonicalByRequest := make(map[string]string, len(operationNames))
	for name := range operationNames {
		canonical, err := model.ResolveCanonicalModelIDForStateTx(tx, name, runtimeState)
		if err != nil {
			return nil, err
		}
		canonicalByRequest[name] = canonical
	}
	if saveModelPricingBatchAfterCanonicalResolutionTestHook != nil {
		saveModelPricingBatchAfterCanonicalResolutionTestHook()
	}

	officialByCanonical := make(map[string]model.ModelPricingConfig)
	if len(request.Upserts) > 0 || len(request.Acknowledge) > 0 {
		snapshotID := strings.TrimSpace(runtimeState.ActiveOfficialSnapshotID)
		if snapshotID != "" {
			var officialRows []model.OfficialModelPrice
			if err := tx.Where("snapshot_id = ?", snapshotID).Order("model_name ASC").Find(&officialRows).Error; err != nil {
				return nil, err
			}
			officialHashByCanonical := make(map[string]string, len(officialRows))
			officialSourceByCanonical := make(map[string]string, len(officialRows))
			for _, row := range officialRows {
				sourceModelName := strings.TrimSpace(row.ModelName)
				if sourceModelName == "" {
					return nil, fmt.Errorf("official price has empty model id")
				}
				canonical, err := model.ResolveCanonicalModelIDForStateTx(tx, sourceModelName, runtimeState)
				if err != nil {
					return nil, err
				}
				canonical = strings.TrimSpace(canonical)
				if canonical == "" {
					return nil, fmt.Errorf("official price %q resolves to an empty canonical model id", sourceModelName)
				}
				cfg, err := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfigFromOfficialPrice(row))
				if err != nil {
					return nil, fmt.Errorf("official price for %s is incomplete: %w", sourceModelName, err)
				}
				hash, err := model.ModelPricingConfigHash(cfg)
				if err != nil {
					return nil, err
				}
				if existingHash, exists := officialHashByCanonical[canonical]; exists {
					if existingHash != hash {
						return nil, fmt.Errorf("official alias variants %q and %q resolve to canonical %q with unequal complete pricing", officialSourceByCanonical[canonical], sourceModelName, canonical)
					}
					if sourceModelName != canonical || officialSourceByCanonical[canonical] == canonical {
						continue
					}
				}
				officialByCanonical[canonical] = cfg
				officialHashByCanonical[canonical] = hash
				officialSourceByCanonical[canonical] = sourceModelName
			}
		}
	}

	// Load current local rows in-tx for edit-base merge and CAS defaults.
	localByCanonical := make(map[string]model.ModelPricingOverride)
	if len(request.Upserts) > 0 || len(request.Restore) > 0 {
		canonicals := make([]string, 0, len(canonicalByRequest))
		seen := make(map[string]struct{}, len(canonicalByRequest))
		for _, canonical := range canonicalByRequest {
			if _, ok := seen[canonical]; ok {
				continue
			}
			seen[canonical] = struct{}{}
			canonicals = append(canonicals, canonical)
		}
		if len(canonicals) > 0 {
			var rows []model.ModelPricingOverride
			if err := tx.Where("model_name IN ?", canonicals).Find(&rows).Error; err != nil {
				return nil, err
			}
			for _, row := range rows {
				localByCanonical[row.ModelName] = row
			}
		}
	}

	result := &ModelPricingBatchResult{}

	for _, mutation := range request.Upserts {
		canonical := canonicalByRequest[mutation.ModelName]

		base := model.ModelPricingConfig{}
		existingLocal, hasLocal := localByCanonical[canonical]
		if hasLocal {
			if cfg, valid, err := model.ParseModelPricingConfig(existingLocal.PricingConfig); err != nil {
				return nil, fmt.Errorf("parse current local pricing for %s: %w", canonical, err)
			} else if valid {
				base = cfg
			}
		} else if officialCfg, ok := officialByCanonical[canonical]; ok {
			base = officialCfg
		}

		merged := model.MergeModelPricingConfig(base, mutation.Config)
		complete, err := model.NormalizeCompleteModelPricingConfig(merged)
		if err != nil {
			return nil, fmt.Errorf("invalid complete pricing for %s: %w", mutation.ModelName, err)
		}

		// Preserve official authority: only establish a local row when the complete
		// snapshot intentionally differs from current effective official and no
		// local currently exists. Existing local with identical content no-ops
		// inside WriteLocalCompletePriceTx (after CAS).
		if !hasLocal {
			if officialCfg, ok := officialByCanonical[canonical]; ok {
				officialComplete, oerr := model.NormalizeCompleteModelPricingConfig(officialCfg)
				if oerr == nil && model.ModelPricingConfigsEqual(complete, officialComplete) {
					continue
				}
			}
		}

		written, err := model.WriteLocalCompletePriceTx(tx, model.LocalPriceWriteOptions{
			CanonicalModelID:   canonical,
			Config:             complete,
			Origin:             model.ModelPricingOverrideOriginAdmin,
			Actor:              actor,
			ExpectedConfigHash: mutation.ExpectedConfigHash,
			ExpectedVersion:    mutation.ExpectedVersion,
			Reason:             model.ModelPricingRevisionReasonUpsert,
			AllowSparse:        false,
		})
		if err != nil {
			return nil, err
		}
		// Detect true no-op: same version/hash as before means no current/audit write.
		if hasLocal {
			prevHash := strings.TrimSpace(existingLocal.ConfigHash)
			if prevHash != "" && prevHash == strings.TrimSpace(written.ConfigHash) && existingLocal.Version == written.Version {
				localByCanonical[canonical] = *written
				continue
			}
		}
		localByCanonical[canonical] = *written

		if officialCfg, ok := officialByCanonical[canonical]; ok {
			officialHash, err := model.ModelPricingConfigHash(officialCfg)
			if err != nil {
				return nil, err
			}
			if err := model.ReviewModelPricingOverrideTx(tx, canonical, officialHash); err != nil {
				return nil, err
			}
		}
		result.Updated++
	}

	for _, acknowledgement := range request.Acknowledge {
		canonical := canonicalByRequest[acknowledgement.ModelName]
		var override model.ModelPricingOverride
		if err := tx.Where("model_name = ?", canonical).First(&override).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				return nil, fmt.Errorf("manual pricing override not found for %s", acknowledgement.ModelName)
			}
			return nil, err
		}
		officialCfg, ok := officialByCanonical[canonical]
		if !ok {
			return nil, fmt.Errorf("official pricing not found for %s", acknowledgement.ModelName)
		}
		currentHash, err := model.ModelPricingConfigHash(officialCfg)
		if err != nil {
			return nil, err
		}
		if currentHash != acknowledgement.OfficialConfigHash {
			return nil, fmt.Errorf("official pricing changed for %s; refresh and review the latest price", acknowledgement.ModelName)
		}
		if override.ReviewedOfficialHash == currentHash {
			continue
		}
		if err := model.ReviewModelPricingOverrideTx(tx, canonical, currentHash); err != nil {
			return nil, err
		}
		result.Acknowledged++
	}

	for _, modelName := range request.Restore {
		canonical := canonicalByRequest[modelName]
		n, err := model.DeleteLocalCompletePriceTx(tx, canonical, actor, "", 0)
		if err != nil {
			return nil, err
		}
		result.Restored += int(n)
		delete(localByCanonical, canonical)
	}

	if result.Updated == 0 && result.Restored == 0 && result.Acknowledged == 0 {
		return result, nil
	}
	if result.Updated == 0 && result.Restored == 0 {
		// Review metadata changes affect the immutable published generation but do
		// not pass through a local write/delete helper. Bump once after every
		// acknowledgement has succeeded; mixed batches already bumped elsewhere.
		revision, err := model.BumpPricingRuntimeRevisionTx(tx)
		if err != nil {
			return nil, err
		}
		result.Revision = revision
		return result, nil
	}
	// Write/delete paths already bumped the singleton revision. Expose the latest
	// without adding a second acknowledgement-only bump for mixed batches.
	var runtime model.PricingRuntimeState
	if err := tx.First(&runtime, model.PricingRuntimeStateSingletonID).Error; err != nil {
		return nil, err
	}
	result.Revision = runtime.Revision
	return result, nil
}

func addPricingOperationName(names map[string]struct{}, modelName string) error {
	if modelName == "" {
		return fmt.Errorf("model name is required")
	}
	if _, exists := names[modelName]; exists {
		return fmt.Errorf("duplicate model pricing operation: %s", modelName)
	}
	names[modelName] = struct{}{}
	return nil
}

func RefreshModelPricingRuntime() error {
	return model.RefreshPricingRuntime()
}

func ResetFallbackModelPricing() error {
	return RefreshModelPricingRuntime()
}

func normalizePricingModelNames(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}
