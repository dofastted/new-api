package service

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/require"
)

func capturedBillingDecisionForTest(t testing.TB, modelName string, config pricingruntime.CompletePricingConfig) pricingruntime.BillingDecision {
	t.Helper()
	require.NoError(t, config.Validate())

	configPayload, err := common.Marshal(config)
	require.NoError(t, err)
	configSum := sha256.Sum256(configPayload)

	policyJSON, policyHash, err := model.MarshalBillingModifierPolicyDocument(model.BuildBillingModifierMigrationTemplate())
	require.NoError(t, err)

	return pricingruntime.BillingDecision{
		RequestedModelID:     modelName,
		CanonicalModelID:     modelName,
		Authority:            pricingruntime.AuthorityOfficial,
		Config:               config,
		ConfigJSON:           string(configPayload),
		ConfigHash:           fmt.Sprintf("%x", configSum),
		PolicyKey:            model.BillingModifierPolicyKeyDefault,
		PolicyJSON:           policyJSON,
		PolicyHash:           policyHash,
		Revision:             7,
		OfficialSnapshotID:   "snapshot-test-capture",
		GenerationInputsHash: "inputs-test-capture",
	}
}

func capturedPerTokenPriceDataForTest(t testing.TB, modelName string, priceData types.PriceData) types.PriceData {
	t.Helper()
	config := pricingruntime.CompletePricingConfig{
		SchemaVersion:        pricingruntime.CompletePricingConfigSchemaV1,
		Mode:                 pricingruntime.PricingModePerToken,
		Ratio:                &priceData.ModelRatio,
		CompletionRatio:      &priceData.CompletionRatio,
		CacheRatio:           &priceData.CacheRatio,
		CreateCacheRatio:     &priceData.CacheCreationRatio,
		CreateCache5mRatio:   &priceData.CacheCreation5mRatio,
		CreateCache1hRatio:   &priceData.CacheCreation1hRatio,
		ImageRatio:           &priceData.ImageRatio,
		AudioRatio:           &priceData.AudioRatio,
		AudioCompletionRatio: &priceData.AudioCompletionRatio,
	}
	priceData.BillingDecision = capturedBillingDecisionForTest(t, modelName, config)
	return priceData
}

func capturedTieredPriceDataForTest(t testing.TB, modelName, expr string, priceData types.PriceData) types.PriceData {
	t.Helper()
	priceData.BillingDecision = capturedBillingDecisionForTest(t, modelName, pricingruntime.CompletePricingConfig{
		SchemaVersion: pricingruntime.CompletePricingConfigSchemaV1,
		Mode:          pricingruntime.PricingModeTieredExpr,
		BillingExpr:   expr,
	})
	return priceData
}
