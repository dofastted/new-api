package controller

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/stretchr/testify/require"
)

const modelListTestPerRequestConfig = `{"schema_version":1,"mode":"per-request","price":1}`
const modelListTestDefaultPolicyJSON = `{"schema_version":1}`

func isolateModelListPricingRuntime(t *testing.T) {
	t.Helper()

	previous := pricingruntime.Global.SnapshotForTest()
	pricingruntime.Global.ClearForTest()
	model.InvalidatePricingCache()
	t.Cleanup(func() {
		model.InvalidatePricingCache()
		pricingruntime.Global.RestoreForTest(previous)
	})
}

// publishModelListPricingGeneration publishes exactly the requested model
// configs. An empty config creates an explicit typed-unpriced record.
func publishModelListPricingGeneration(t *testing.T, configs map[string]string) {
	t.Helper()

	modelNames := make([]string, 0, len(configs))
	for modelName := range configs {
		modelNames = append(modelNames, modelName)
	}
	sort.Strings(modelNames)

	prices := make(map[string]pricingruntime.ResolvedPrice, len(configs))
	identity := strings.Builder{}
	for _, modelName := range modelNames {
		configJSON := strings.TrimSpace(configs[modelName])
		price := pricingruntime.ResolvedPrice{
			CanonicalModelID: modelName,
			Authority:        pricingruntime.AuthorityUnpriced,
		}
		if configJSON != "" {
			hash := sha256.Sum256([]byte(configJSON))
			price.Authority = pricingruntime.AuthorityLocal
			price.ConfigJSON = configJSON
			price.ConfigHash = fmt.Sprintf("%x", hash)
		}
		prices[modelName] = price
		identity.WriteString(modelName)
		identity.WriteByte(0)
		identity.WriteString(configJSON)
		identity.WriteByte(0)
	}

	policyHash := sha256.Sum256([]byte(modelListTestDefaultPolicyJSON))
	inputsHash := sha256.Sum256([]byte(identity.String()))
	generation := &pricingruntime.PricingGeneration{
		Revision:       1,
		ExactAliases:   map[string]string{},
		PatternAliases: []pricingruntime.AliasBinding{},
		Prices:         prices,
		ModifierPolicies: map[string]pricingruntime.ModifierPolicy{
			model.BillingModifierPolicyKeyDefault: {
				PolicyKey:     model.BillingModifierPolicyKeyDefault,
				SchemaVersion: model.BillingModifierPolicySchemaV1,
				PolicyJSON:    modelListTestDefaultPolicyJSON,
				PolicyHash:    fmt.Sprintf("%x", policyHash),
			},
		},
		BuiltFromInputsHash: fmt.Sprintf("%x", inputsHash),
	}
	require.NoError(t, generation.Validate())
	require.NoError(t, pricingruntime.Global.Publish(generation))
	model.InvalidatePricingCache()
}
