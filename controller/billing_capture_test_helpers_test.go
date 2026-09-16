package controller

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/stretchr/testify/require"
)

func capturedChannelTestBillingDecision(t testing.TB, modelName, expr string) pricingruntime.BillingDecision {
	t.Helper()
	config := pricingruntime.CompletePricingConfig{
		SchemaVersion: pricingruntime.CompletePricingConfigSchemaV1,
		Mode:          pricingruntime.PricingModeTieredExpr,
		BillingExpr:   expr,
	}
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
		OfficialSnapshotID:   "snapshot-channel-test",
		GenerationInputsHash: "inputs-channel-test",
	}
}
