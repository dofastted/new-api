package common

import (
	"os"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/assert"
)

func TestParseTaskPricePatches(t *testing.T) {
	assert.Nil(t, ParseTaskPricePatches(""))
	assert.Nil(t, ParseTaskPricePatches("  , , "))
	assert.Equal(t, []string{"sora-2"}, ParseTaskPricePatches("sora-2"))
	assert.Equal(t, []string{"sora-2", "sora-2-pro"}, ParseTaskPricePatches(" sora-2 , sora-2-pro , "))
}

func TestLoadTaskPricePatchesFromEnv(t *testing.T) {
	old := constant.TaskPricePatches
	oldEnv, had := os.LookupEnv("TASK_PRICE_PATCH")
	t.Cleanup(func() {
		constant.TaskPricePatches = old
		if had {
			_ = os.Setenv("TASK_PRICE_PATCH", oldEnv)
		} else {
			_ = os.Unsetenv("TASK_PRICE_PATCH")
		}
	})

	requireSet := func(k, v string) {
		t.Helper()
		if err := os.Setenv(k, v); err != nil {
			t.Fatalf("setenv: %v", err)
		}
	}

	requireSet("TASK_PRICE_PATCH", "alpha, beta")
	LoadTaskPricePatchesFromEnv()
	assert.Equal(t, []string{"alpha", "beta"}, constant.TaskPricePatches)

	requireSet("TASK_PRICE_PATCH", "")
	LoadTaskPricePatchesFromEnv()
	assert.Nil(t, constant.TaskPricePatches)
}
