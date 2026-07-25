package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupCatalogSourceRegistryTestDB(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:catalog_source_registry_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("PRAGMA busy_timeout = 5000").Error)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(4)

	oldDB := model.DB
	oldLogDB := model.LOG_DB
	model.DB = db
	model.LOG_DB = db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		_ = sqlDB.Close()
	})

	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.OfficialPricingSnapshot{}, &model.OfficialModelPrice{}, &model.ModelPricingOverride{}))
	require.NoError(t, model.EnsureCatalogFoundation())
}

func TestCatalogSourceRegistry_SevenUniqueIncludingKimi(t *testing.T) {
	require.NoError(t, ValidateCatalogSourceRegistryInvariants())
	descriptors := CatalogSourceDescriptors()
	require.Len(t, descriptors, 7)
	providers := map[string]int{}
	for _, item := range descriptors {
		providers[item.Provider]++
	}
	assert.Equal(t, 1, providers[OfficialPricingProviderKimi])
	assert.Equal(t, 1, providers[OfficialPricingProviderOpenAI])
	assert.Equal(t, 7, len(providers))
}

func TestCatalogSourceRegistry_DisableSemanticsAndLastEnabled(t *testing.T) {
	setupCatalogSourceRegistryTestDB(t)

	views, err := ListCatalogSourceViews()
	require.NoError(t, err)
	require.Len(t, views, 7)
	for _, view := range views {
		assert.True(t, view.Enabled)
	}

	// Disable all but one.
	for i, view := range views {
		if i == len(views)-1 {
			break
		}
		updated, err := SetCatalogSourceEnabled(view.Provider, false, view.Version, "tester")
		require.NoError(t, err)
		require.False(t, updated.Enabled)
	}

	enabled, err := EnabledOfficialPricingSources()
	require.NoError(t, err)
	require.Len(t, enabled, 1)
	assert.Equal(t, views[len(views)-1].Provider, enabled[0].Provider)

	// Last enabled cannot be disabled.
	finalViews, err := ListCatalogSourceViews()
	require.NoError(t, err)
	var last CatalogSourceView
	for _, view := range finalViews {
		if view.Enabled {
			last = view
			break
		}
	}
	require.NotEmpty(t, last.Provider)
	_, err = SetCatalogSourceEnabled(last.Provider, false, last.Version, "tester")
	require.ErrorIs(t, err, model.ErrCatalogSourceLastEnabled)

	// Disabled provider is reported disabled/source_disabled and excluded from fetch list.
	disabledViews, err := ListCatalogSourceViews()
	require.NoError(t, err)
	disabledCount := 0
	for _, view := range disabledViews {
		if !view.Enabled {
			disabledCount++
			assert.Equal(t, model.CatalogSourceResultSourceDisabled, view.LastResult)
		}
	}
	assert.Equal(t, 6, disabledCount)

	disabledSet, err := DisabledOfficialPricingProviders()
	require.NoError(t, err)
	assert.Len(t, disabledSet, 6)
}

func TestCatalogSourceRegistry_OptimisticVersion(t *testing.T) {
	setupCatalogSourceRegistryTestDB(t)
	views, err := ListCatalogSourceViews()
	require.NoError(t, err)
	require.NotEmpty(t, views)
	target := views[0]
	_, err = SetCatalogSourceEnabled(target.Provider, false, target.Version, "tester")
	require.NoError(t, err)
	_, err = SetCatalogSourceEnabled(target.Provider, true, target.Version, "tester")
	require.ErrorIs(t, err, model.ErrCatalogSourceVersionConflict)
}

func TestMatchCatalogSourceByURL(t *testing.T) {
	item, ok := MatchCatalogSourceByURL(OfficialPricingKimiURL)
	require.True(t, ok)
	assert.Equal(t, OfficialPricingProviderKimi, item.Provider)
	_, ok = MatchCatalogSourceByURL("https://example.com/not-official")
	assert.False(t, ok)
}
