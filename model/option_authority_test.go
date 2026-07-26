package model

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupOptionAuthorityTestDB(t *testing.T) {
	t.Helper()

	oldDB := DB
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:option_authority_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Option{}))
	DB = db

	oldOptionMap := common.OptionMap
	common.OptionMapRWMutex.Lock()
	common.OptionMap = make(map[string]string)
	common.OptionMapRWMutex.Unlock()

	oldGroupGroupRatio := ratio_setting.GroupGroupRatio2JSONString()
	oldModelPrice := ratio_setting.ModelPrice2JSONString()
	oldModelRatio := ratio_setting.ModelRatio2JSONString()

	ratio_setting.InitRatioSettings()

	t.Cleanup(func() {
		if DB != nil && DB != oldDB {
			if sqlDB, err := DB.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
		DB = oldDB
		common.OptionMapRWMutex.Lock()
		common.OptionMap = oldOptionMap
		common.OptionMapRWMutex.Unlock()
		_ = ratio_setting.UpdateGroupGroupRatioByJSONString(oldGroupGroupRatio)
		_ = ratio_setting.UpdateModelPriceByJSONString(oldModelPrice)
		_ = ratio_setting.UpdateModelRatioByJSONString(oldModelRatio)
		ratio_setting.ResetFallbackPricingToDefaults()
	})
}

func TestLoadOptionAuthorityReadOnlyIgnoresUnrelatedMalformedGroupGroupRatio(t *testing.T) {
	setupOptionAuthorityTestDB(t)

	customPriceJSON := `{"operator-added-cutover-model":0.42}`
	require.NoError(t, DB.Create(&[]Option{
		// Empty JSON is the local preflight failure mode; it must not block cutover
		// authority loading because GroupGroupRatio is outside the allowlist.
		{Key: "GroupGroupRatio", Value: ""},
		{Key: "ModelPrice", Value: customPriceJSON},
		{Key: "SomeUnrelatedSecret", Value: `{"api_key":"sk-super-secret-token"}`},
	}).Error)

	beforeGroupGroup := ratio_setting.GroupGroupRatio2JSONString()

	require.NoError(t, LoadOptionAuthorityReadOnly())

	price, ok := ratio_setting.GetModelPrice("operator-added-cutover-model", false)
	require.True(t, ok)
	assert.InDelta(t, 0.42, price, 1e-9)

	common.OptionMapRWMutex.RLock()
	gotPrice := common.OptionMap["ModelPrice"]
	_, hasGroupGroup := common.OptionMap["GroupGroupRatio"]
	_, hasSecret := common.OptionMap["SomeUnrelatedSecret"]
	common.OptionMapRWMutex.RUnlock()

	assert.Equal(t, customPriceJSON, gotPrice)
	assert.False(t, hasGroupGroup, "unrelated GroupGroupRatio must not enter authority OptionMap")
	assert.False(t, hasSecret, "unrelated secret options must not enter authority OptionMap")
	assert.Equal(t, beforeGroupGroup, ratio_setting.GroupGroupRatio2JSONString(),
		"unrelated GroupGroupRatio must not mutate live group maps")
}

func TestLoadOptionAuthorityReadOnlyFailsClosedOnMalformedModelPrice(t *testing.T) {
	setupOptionAuthorityTestDB(t)

	const secretPayload = `{"sk-live-secret-do-not-leak":`
	require.NoError(t, DB.Create(&[]Option{
		{Key: "GroupGroupRatio", Value: ""}, // still ignored
		{Key: "ModelPrice", Value: secretPayload},
	}).Error)

	err := LoadOptionAuthorityReadOnly()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ModelPrice")
	assert.NotContains(t, err.Error(), "sk-live-secret-do-not-leak")
	assert.NotContains(t, err.Error(), secretPayload)
	assert.NotContains(t, strings.ToLower(err.Error()), "sk-live")
}

func TestLoadOptionAuthorityReadOnlyFailsClosedOnMalformedModelRatio(t *testing.T) {
	setupOptionAuthorityTestDB(t)

	const secretPayload = `{"task-like-model":1.0`
	require.NoError(t, DB.Create(&Option{Key: "ModelRatio", Value: secretPayload}).Error)

	err := LoadOptionAuthorityReadOnly()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ModelRatio")
	assert.NotContains(t, err.Error(), secretPayload)
	assert.NotContains(t, err.Error(), "task-like-model")
}

func TestIsCutoverPricingOptionKeyAllowlist(t *testing.T) {
	for _, key := range ratio_setting.CutoverPricingOptionKeys {
		assert.True(t, ratio_setting.IsCutoverPricingOptionKey(key), key)
	}
	assert.False(t, ratio_setting.IsCutoverPricingOptionKey("GroupGroupRatio"))
	assert.False(t, ratio_setting.IsCutoverPricingOptionKey("GroupRatio"))
	assert.False(t, ratio_setting.IsCutoverPricingOptionKey("UserUsableGroups"))
}

func TestOptionAuthorityErrorClassRedactsJSONPayload(t *testing.T) {
	got := optionAuthorityErrorClass(fmt.Errorf(`invalid character '{' looking for beginning of object key string {"token":"sk-abc"}`))
	assert.NotContains(t, got, "sk-abc")
	assert.NotContains(t, got, `{"token"`)
}
