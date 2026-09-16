package model

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/stretchr/testify/require"
)

const modelPricingConfigTestDefaultPolicyJSON = `{"schema_version":1}`

func isolateModelPricingConfigRuntime(t *testing.T) {
	t.Helper()

	previous := pricingruntime.Global.SnapshotForTest()
	pricingruntime.Global.ClearForTest()
	InvalidatePricingCache()
	t.Cleanup(func() {
		InvalidatePricingCache()
		pricingruntime.Global.RestoreForTest(previous)
	})
}

func publishModelPricingConfigGeneration(t *testing.T, configs map[string]ModelPricingConfig) {
	t.Helper()

	modelNames := make([]string, 0, len(configs))
	for modelName := range configs {
		modelNames = append(modelNames, modelName)
	}
	sort.Strings(modelNames)

	prices := make(map[string]pricingruntime.ResolvedPrice, len(configs))
	identity := strings.Builder{}
	for _, modelName := range modelNames {
		config, err := NormalizeCompleteModelPricingConfig(configs[modelName])
		require.NoError(t, err)
		configJSON, err := common.Marshal(config)
		require.NoError(t, err)
		configHash, err := ModelPricingConfigHash(config)
		require.NoError(t, err)
		prices[modelName] = pricingruntime.ResolvedPrice{
			CanonicalModelID: modelName,
			Authority:        pricingruntime.AuthorityLocal,
			ConfigJSON:       string(configJSON),
			ConfigHash:       configHash,
		}
		identity.WriteString(modelName)
		identity.WriteByte(0)
		identity.Write(configJSON)
		identity.WriteByte(0)
	}

	policyHash := sha256.Sum256([]byte(modelPricingConfigTestDefaultPolicyJSON))
	inputsHash := sha256.Sum256([]byte(identity.String()))
	generation := &pricingruntime.PricingGeneration{
		Revision:       1,
		ExactAliases:   map[string]string{},
		PatternAliases: []pricingruntime.AliasBinding{},
		Prices:         prices,
		ModifierPolicies: map[string]pricingruntime.ModifierPolicy{
			BillingModifierPolicyKeyDefault: {
				PolicyKey:     BillingModifierPolicyKeyDefault,
				SchemaVersion: BillingModifierPolicySchemaV1,
				PolicyJSON:    modelPricingConfigTestDefaultPolicyJSON,
				PolicyHash:    fmt.Sprintf("%x", policyHash),
			},
		},
		BuiltFromInputsHash: fmt.Sprintf("%x", inputsHash),
	}
	require.NoError(t, generation.Validate())
	require.NoError(t, pricingruntime.Global.Publish(generation))
	InvalidatePricingCache()
}
