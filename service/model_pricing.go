package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
)

const maxModelPricingMutations = 1000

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


func expandPricingAliases[T any](values map[string]T, names map[string]struct{}) {
	type namedValue struct {
		name  string
		value T
	}
	originals := make([]namedValue, 0, len(values))
	for name, value := range values {
		originals = append(originals, namedValue{name: name, value: value})
	}
	for _, item := range originals {
		for _, alias := range ratio_setting.PricingAliases(item.name) {
			if _, exists := values[alias]; exists {
				continue
			}
			values[alias] = item.value
			names[alias] = struct{}{}
		}
	}
}

func lookupPricingValue[T any](name string, values map[string]T) (T, bool) {
	for _, candidate := range ratio_setting.PricingLookupNames(name) {
		if value, ok := values[candidate]; ok {
			return value, true
		}
	}
	var zero T
	return zero, false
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
	if result.Updated == 0 && result.Restored == 0 {
		return result, nil
	}
	if err := RefreshModelPricingRuntime(); err != nil {
		return result, fmt.Errorf("model pricing was committed, but runtime refresh failed; automatic retry is pending: %w", err)
	}
	return result, nil
}

func SaveModelPricingBatchTx(tx *gorm.DB, request ModelPricingBatchRequest) (*ModelPricingBatchResult, error) {
	if len(request.Upserts)+len(request.Restore)+len(request.Acknowledge) > maxModelPricingMutations {
		return nil, fmt.Errorf("too many model pricing mutations")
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
		canonical, err := model.ResolveCanonicalModelIDTx(tx, name)
		if err != nil {
			return nil, err
		}
		canonicalByRequest[name] = canonical
	}

	officialByName := make(map[string]model.ModelPricingConfig)
	if len(request.Upserts) > 0 || len(request.Acknowledge) > 0 {
		var officialRows []model.OfficialModelPrice
		if err := tx.Where("active = ?", true).Find(&officialRows).Error; err != nil {
			return nil, err
		}
		names := make(map[string]struct{}, len(officialRows))
		for _, row := range officialRows {
			officialByName[row.ModelName] = model.ModelPricingConfigFromOfficialPrice(row)
			names[row.ModelName] = struct{}{}
		}
		expandPricingAliases(officialByName, names)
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
		} else if officialCfg, ok := lookupPricingValue(canonical, officialByName); ok {
			base = officialCfg
		} else if officialCfg, ok := lookupPricingValue(mutation.ModelName, officialByName); ok {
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
			if officialCfg, ok := lookupPricingValue(canonical, officialByName); ok {
				officialComplete, oerr := model.NormalizeCompleteModelPricingConfig(officialCfg)
				if oerr == nil && model.ModelPricingConfigsEqual(complete, officialComplete) {
					continue
				}
			} else if officialCfg, ok := lookupPricingValue(mutation.ModelName, officialByName); ok {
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

		if officialCfg, ok := lookupPricingValue(canonical, officialByName); ok {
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
		officialCfg, ok := lookupPricingValue(canonical, officialByName)
		if !ok {
			officialCfg, ok = lookupPricingValue(acknowledgement.ModelName, officialByName)
		}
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

	if result.Updated == 0 && result.Restored == 0 {
		return result, nil
	}
	// Write/delete paths already bumped the singleton revision. Expose the latest.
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
