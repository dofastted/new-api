package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestC3_NoDualTrackOrLegacyProducerSymbols is a grep-backed contract that the
// dual orchestrator switch and legacy direct writers stay deleted.
func TestC3_NoDualTrackOrLegacyProducerSymbols(t *testing.T) {
	root, err := os.Getwd()
	require.NoError(t, err)
	// Walk service/ + controller/ + model/ for banned symbols.
	banned := []string{
		"CATALOG_SYNC_V2_ENABLED",
		"syncOfficialPricingLegacy",
		"runCatalogSyncMetadataOnly",
		"runCatalogSyncPricing(",
	}
	// CatalogSyncV2Enabled must not appear as a callable dual-track switch.
	// Status must not expose v2_enabled.
	bannedSubstr := []string{
		"func CatalogSyncV2Enabled",
		"v2_enabled",
		"V2Enabled:",
	}

	var hits []string
	scanDirs := []string{root, filepath.Join(root, "..", "controller"), filepath.Join(root, "..", "model")}
	for _, dir := range scanDirs {
		_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil || info.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".go") {
				return nil
			}
			// Skip this contract file and docs-generated noise.
			if strings.HasSuffix(path, "catalog_c3_contract_test.go") {
				return nil
			}
			body, readErr := os.ReadFile(path)
			if readErr != nil {
				return nil
			}
			text := string(body)
			for _, b := range banned {
				if strings.Contains(text, b) {
					hits = append(hits, path+": "+b)
				}
			}
			for _, b := range bannedSubstr {
				if strings.Contains(text, b) {
					hits = append(hits, path+": "+b)
				}
			}
			// No production CreateSystemTask for official_pricing_sync outside tests.
			if strings.Contains(text, "CreateSystemTask(model.SystemTaskTypeOfficialPricingSync") ||
				strings.Contains(text, "CreateSystemTask(SystemTaskTypeOfficialPricingSync") {
				if !strings.Contains(path, "_test.go") {
					hits = append(hits, path+": CreateSystemTask(official_pricing_sync)")
				}
			}
			return nil
		})
	}
	assert.Empty(t, hits, "banned dual-track/legacy symbols remain: %v", hits)
}
