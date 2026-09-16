package pricingruntime

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testPerTokenConfig   = `{"schema_version":1,"mode":"per-token","ratio":0,"completion_ratio":2,"cache_ratio":0,"create_cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":4,"image_ratio":0,"audio_ratio":0.5,"audio_completion_ratio":0}`
	testPerRequestConfig = `{"schema_version":1,"mode":"per-request","price":0}`
	testTieredConfig     = `{"schema_version":1,"mode":"tiered_expr","ratio":0,"billing_expr":"tier(\"base\", p * 2 + c * 3)"}`
)

func billingTestModifierPolicy(policyJSON string) ModifierPolicy {
	var document ModifierPolicyDocument
	if err := common.UnmarshalJsonStr(policyJSON, &document); err != nil {
		panic(err)
	}
	payload, err := marshalNormalizedModifierPolicyDocument(document)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(payload)
	return ModifierPolicy{
		PolicyKey:     "default",
		SchemaVersion: ModifierPolicySchemaV1,
		PolicyJSON:    policyJSON,
		PolicyHash:    fmt.Sprintf("%x", sum),
	}
}

func billingTestGeneration(revision int64, requested, canonical, configJSON, configHash string) *PricingGeneration {
	aliases := map[string]string{}
	if requested != canonical {
		aliases[normalizeModelID(requested)] = canonical
	}
	return &PricingGeneration{
		Revision:            revision,
		OfficialSnapshotID:  "snapshot-" + configHash,
		BuiltFromInputsHash: "inputs-" + configHash,
		ExactAliases:        aliases,
		PatternAliases:      []AliasBinding{},
		Prices: map[string]ResolvedPrice{
			canonical: {
				CanonicalModelID: canonical,
				Authority:        AuthorityOfficial,
				ConfigJSON:       configJSON,
				ConfigHash:       configHash,
			},
		},
		ModifierPolicies: map[string]ModifierPolicy{},
	}
}

func TestStore_CaptureBillingCompleteModesAndExplicitZero(t *testing.T) {
	tests := []struct {
		name       string
		configJSON string
		assert     func(*testing.T, BillingDecision)
	}{
		{
			name:       "per-token",
			configJSON: testPerTokenConfig,
			assert: func(t *testing.T, decision BillingDecision) {
				require.NotNil(t, decision.Config.Ratio)
				assert.Zero(t, *decision.Config.Ratio)
				require.NotNil(t, decision.Config.CacheRatio)
				assert.Zero(t, *decision.Config.CacheRatio)
				require.NotNil(t, decision.Config.AudioCompletionRatio)
				assert.Zero(t, *decision.Config.AudioCompletionRatio)
				assert.Nil(t, decision.Config.Price)
			},
		},
		{
			name:       "per-request",
			configJSON: testPerRequestConfig,
			assert: func(t *testing.T, decision BillingDecision) {
				require.NotNil(t, decision.Config.Price)
				assert.Zero(t, *decision.Config.Price)
				assert.Nil(t, decision.Config.Ratio)
			},
		},
		{
			name:       "tiered_expr",
			configJSON: testTieredConfig,
			assert: func(t *testing.T, decision BillingDecision) {
				assert.Equal(t, `tier("base", p * 2 + c * 3)`, decision.Config.BillingExpr)
				require.NotNil(t, decision.Config.Ratio)
				assert.Zero(t, *decision.Config.Ratio)
				assert.Nil(t, decision.Config.Price)
			},
		},
	}

	for index, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewStore()
			gen := billingTestGeneration(int64(index+1), "alias-model", "canonical-model", tt.configJSON, "stored-hash")
			require.NoError(t, store.Publish(gen))

			decision, err := store.CaptureBilling("  ALIAS-MODEL  ", "")
			require.NoError(t, err)
			assert.Equal(t, "ALIAS-MODEL", decision.RequestedModelID)
			assert.Equal(t, "canonical-model", decision.CanonicalModelID)
			assert.Equal(t, AuthorityOfficial, decision.Authority)
			assert.Equal(t, tt.configJSON, decision.ConfigJSON)
			assert.Equal(t, "stored-hash", decision.ConfigHash)
			assert.Equal(t, int64(index+1), decision.Revision)
			assert.Equal(t, "snapshot-stored-hash", decision.OfficialSnapshotID)
			assert.Equal(t, "inputs-stored-hash", decision.GenerationInputsHash)
			assert.Empty(t, decision.PolicyKey)
			assert.Empty(t, decision.PolicyJSON)
			assert.Empty(t, decision.PolicyHash)
			tt.assert(t, decision)
		})
	}
}

func TestStore_CaptureBillingCapturesExactPolicy(t *testing.T) {
	store := NewStore()
	gen := billingTestGeneration(7, "alias", "canonical", "  "+testPerRequestConfig+"\n", "not-recomputed-config-hash")
	policyJSON := "  {\"schema_version\":1,\"origin\":\"captured\"}\n"
	gen.ModifierPolicies["default"] = billingTestModifierPolicy(policyJSON)
	require.NoError(t, store.Publish(gen))

	decision, err := store.CaptureBilling("alias", " default ")
	require.NoError(t, err)
	assert.Equal(t, "  "+testPerRequestConfig+"\n", decision.ConfigJSON)
	assert.Equal(t, "not-recomputed-config-hash", decision.ConfigHash)
	assert.Equal(t, "default", decision.PolicyKey)
	assert.Equal(t, policyJSON, decision.PolicyJSON)
	assert.Equal(t, billingTestModifierPolicy(policyJSON).PolicyHash, decision.PolicyHash)
}

func TestStore_CaptureBillingUnpricedError(t *testing.T) {
	store := NewStore()
	gen := billingTestGeneration(1, "known", "known", testPerRequestConfig, "known-hash")
	require.NoError(t, store.Publish(gen))

	_, err := store.CaptureBilling("unsafe\nmodel\"", "")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrModelUnpriced)
	var unpriced *ModelUnpricedError
	require.True(t, errors.As(err, &unpriced))
	assert.Equal(t, "unsafe\nmodel\"", unpriced.RequestedModelID)
	assert.Equal(t, "unsafe\nmodel\"", unpriced.CanonicalModelID)
	assert.Contains(t, err.Error(), `requested="unsafe\nmodel\""`)
	assert.NotContains(t, err.Error(), "\n")

	explicit := billingTestGeneration(2, "alias", "canonical", testPerRequestConfig, "unused")
	explicit.Prices["canonical"] = ResolvedPrice{CanonicalModelID: "canonical", Authority: AuthorityUnpriced}
	require.NoError(t, store.Publish(explicit))
	_, err = store.CaptureBilling("alias", "")
	require.ErrorIs(t, err, ErrModelUnpriced)
	require.True(t, errors.As(err, &unpriced))
	assert.Equal(t, "alias", unpriced.RequestedModelID)
	assert.Equal(t, "canonical", unpriced.CanonicalModelID)
}

func TestStore_CaptureBillingRejectsUnavailableAndBlankRequestedModel(t *testing.T) {
	store := NewStore()
	_, err := store.CaptureBilling("model", "")
	assert.ErrorIs(t, err, ErrPricingGenerationUnavailable)

	_, err = store.CaptureBilling(" \t\n", "")
	assert.ErrorIs(t, err, ErrRequestedModelIDRequired)

	var nilStore *Store
	_, err = nilStore.CaptureBilling("model", "")
	assert.ErrorIs(t, err, ErrPricingGenerationUnavailable)
}

func TestStore_CaptureBillingMissingAndInvalidPolicy(t *testing.T) {
	store := NewStore()
	gen := billingTestGeneration(1, "model", "model", testPerRequestConfig, "hash")
	require.NoError(t, store.Publish(gen))

	_, err := store.CaptureBilling("model", "missing")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPolicyNotFound)
	var missing *MissingPolicyError
	require.True(t, errors.As(err, &missing))
	assert.Equal(t, "missing", missing.PolicyKey)

	invalid := billingTestGeneration(2, "model", "model", testPerRequestConfig, "hash-2")
	broken := billingTestModifierPolicy(`{"schema_version":2}`)
	broken.PolicyKey = "broken"
	invalid.ModifierPolicies["broken"] = broken
	require.NoError(t, store.Publish(invalid))
	_, err = store.CaptureBilling("model", "broken")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrInvalidPolicy)
	var invalidPolicy *InvalidPolicyError
	require.True(t, errors.As(err, &invalidPolicy))
	assert.Equal(t, "broken", invalidPolicy.PolicyKey)
	assert.ErrorContains(t, invalidPolicy, "unsupported schema_version")
}

func TestStore_CaptureBillingRejectsMalformedIncompleteAndInvalidConfig(t *testing.T) {
	tests := []struct {
		name       string
		configJSON string
		configHash string
	}{
		{name: "malformed JSON", configJSON: `{"schema_version":1`, configHash: "hash"},
		{name: "unknown field", configJSON: `{"schema_version":1,"mode":"per-request","price":1,"surprise":2}`, configHash: "hash"},
		{name: "wrong schema", configJSON: `{"schema_version":2,"mode":"per-request","price":1}`, configHash: "hash"},
		{name: "missing required explicit zero", configJSON: `{"schema_version":1,"mode":"per-token","ratio":1}`, configHash: "hash"},
		{name: "negative", configJSON: `{"schema_version":1,"mode":"per-request","price":-1}`, configHash: "hash"},
		{name: "non-finite overflow", configJSON: `{"schema_version":1,"mode":"per-request","price":1e999}`, configHash: "hash"},
		{name: "forbidden mode field", configJSON: `{"schema_version":1,"mode":"per-request","price":1,"ratio":0}`, configHash: "hash"},
		{name: "missing config hash", configJSON: testPerRequestConfig, configHash: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := NewStore()
			gen := billingTestGeneration(1, "model", "model", tt.configJSON, tt.configHash)
			store.SwapForTest(gen)

			_, err := store.CaptureBilling("model", "")
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrInvalidPricingConfig)
			var invalid *InvalidPricingConfigError
			require.True(t, errors.As(err, &invalid))
			assert.Equal(t, "model", invalid.RequestedModelID)
			assert.Equal(t, "model", invalid.CanonicalModelID)
		})
	}
}

func TestCompletePricingConfigValidateRejectsNaNAndInfinity(t *testing.T) {
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		config := CompletePricingConfig{
			SchemaVersion: CompletePricingConfigSchemaV1,
			Mode:          PricingModePerRequest,
			Price:         &value,
		}
		assert.Error(t, config.Validate())
	}
}

func TestStore_CaptureBillingPublicationBoundariesAreCoherentAndImmutable(t *testing.T) {
	store := NewStore()
	oldGeneration := billingTestGeneration(10, "shared-alias", "old-canonical", `{"schema_version":1,"mode":"per-request","price":1}`, "old-config-hash")
	oldPolicy := billingTestModifierPolicy(`{"schema_version":1,"origin":"old"}`)
	oldGeneration.ModifierPolicies["default"] = oldPolicy
	require.NoError(t, store.Publish(oldGeneration))
	oldDecision, err := store.CaptureBilling("shared-alias", "default")
	require.NoError(t, err)

	newGeneration := billingTestGeneration(11, "shared-alias", "new-canonical", `{"schema_version":1,"mode":"per-request","price":2}`, "new-config-hash")
	newPolicy := billingTestModifierPolicy(`{"schema_version":1,"origin":"new"}`)
	newGeneration.ModifierPolicies["default"] = newPolicy
	require.NoError(t, store.Publish(newGeneration))
	newDecision, err := store.CaptureBilling("shared-alias", "default")
	require.NoError(t, err)

	afterGeneration := billingTestGeneration(12, "shared-alias", "after-canonical", `{"schema_version":1,"mode":"per-request","price":3}`, "after-config-hash")
	require.NoError(t, store.Publish(afterGeneration))
	newGeneration.ExactAliases["shared-alias"] = "caller-mutated"
	newGeneration.ModifierPolicies["default"] = ModifierPolicy{PolicyKey: "default", PolicyJSON: `{}`, PolicyHash: "mutated"}

	assertDecisionGeneration(t, oldDecision, 10, "old-canonical", "old-config-hash", oldPolicy.PolicyHash, 1)
	assertDecisionGeneration(t, newDecision, 11, "new-canonical", "new-config-hash", newPolicy.PolicyHash, 2)
}

func TestStore_CaptureBillingConcurrentPublicationNeverMixesGenerations(t *testing.T) {
	store := NewStore()
	require.NoError(t, store.Publish(coherentGeneration(1)))

	const lastRevision = 80
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for revision := int64(2); revision <= lastRevision; revision++ {
			if err := store.Publish(coherentGeneration(revision)); err != nil {
				errCh <- err
				return
			}
		}
	}()

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				decision, err := store.CaptureBilling("alias", "default")
				if err != nil {
					errCh <- err
					return
				}
				suffix := strconv.FormatInt(decision.Revision, 10)
				if decision.CanonicalModelID != "canonical-"+suffix ||
					decision.ConfigHash != "config-"+suffix ||
					decision.PolicyHash != billingTestModifierPolicy(`{"schema_version":1,"origin":"`+suffix+`"}`).PolicyHash ||
					decision.OfficialSnapshotID != "snapshot-config-"+suffix ||
					decision.GenerationInputsHash != "inputs-config-"+suffix {
					errCh <- assert.AnError
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
}

func TestStore_LoadRemainsDefensiveForBillingCapture(t *testing.T) {
	store := NewStore()
	gen := billingTestGeneration(4, "alias", "canonical", testPerRequestConfig, "original-hash")
	require.NoError(t, store.Publish(gen))

	loaded := store.Load()
	loaded.ExactAliases["alias"] = "mutated"
	loaded.Prices["canonical"] = ResolvedPrice{CanonicalModelID: "canonical", Authority: AuthorityUnpriced}

	decision, err := store.CaptureBilling("alias", "")
	require.NoError(t, err)
	assert.Equal(t, "canonical", decision.CanonicalModelID)
	assert.Equal(t, "original-hash", decision.ConfigHash)
}

func TestCaptureBillingUsesGlobal(t *testing.T) {
	snapshot := Global.SnapshotForTest()
	t.Cleanup(func() { Global.RestoreForTest(snapshot) })
	Global.SwapForTest(billingTestGeneration(91, "global-alias", "global-canonical", testPerRequestConfig, "global-hash"))

	decision, err := CaptureBilling("global-alias", "")
	require.NoError(t, err)
	assert.Equal(t, "global-canonical", decision.CanonicalModelID)
	assert.Equal(t, int64(91), decision.Revision)
}

func assertDecisionGeneration(t *testing.T, decision BillingDecision, revision int64, canonical, configHash, policyHash string, price float64) {
	t.Helper()
	assert.Equal(t, revision, decision.Revision)
	assert.Equal(t, canonical, decision.CanonicalModelID)
	assert.Equal(t, configHash, decision.ConfigHash)
	assert.Equal(t, policyHash, decision.PolicyHash)
	require.NotNil(t, decision.Config.Price)
	assert.Equal(t, price, *decision.Config.Price)
	assert.Equal(t, "snapshot-"+configHash, decision.OfficialSnapshotID)
	assert.Equal(t, "inputs-"+configHash, decision.GenerationInputsHash)
}

func coherentGeneration(revision int64) *PricingGeneration {
	suffix := strconv.FormatInt(revision, 10)
	gen := billingTestGeneration(
		revision,
		"alias",
		"canonical-"+suffix,
		`{"schema_version":1,"mode":"per-request","price":`+suffix+`}`,
		"config-"+suffix,
	)
	gen.ModifierPolicies["default"] = billingTestModifierPolicy(`{"schema_version":1,"origin":"` + suffix + `"}`)
	return gen
}
