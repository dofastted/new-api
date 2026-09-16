package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func enableChannelPricingImportForTest(t *testing.T) {
	t.Helper()
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	previous, existed := common.OptionMap["ChannelPricingImportEnabled"]
	common.OptionMap["ChannelPricingImportEnabled"] = "true"
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		if existed {
			common.OptionMap["ChannelPricingImportEnabled"] = previous
		} else {
			delete(common.OptionMap, "ChannelPricingImportEnabled")
		}
		common.OptionMapRWMutex.Unlock()
	})
}

func completeChannelPricingConfig(t *testing.T, ratio float64, oneHour float64) model.ModelPricingConfig {
	t.Helper()
	zero := 0.0
	one := 1.0
	cfg, err := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
		Mode:                 model.ModelPricingModePerToken,
		Ratio:                &ratio,
		CompletionRatio:      &one,
		CacheRatio:           &zero,
		CreateCache5mRatio:   &zero,
		CreateCache1hRatio:   &oneHour,
		ImageRatio:           &zero,
		AudioRatio:           &zero,
		AudioCompletionRatio: &zero,
	})
	require.NoError(t, err)
	return cfg
}

func publishChannelPricingGeneration(t *testing.T, prices map[string]model.ModelPricingConfig, aliases map[string]string) {
	t.Helper()
	state, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	resolved := make(map[string]pricingruntime.ResolvedPrice, len(prices))
	for canonical, cfg := range prices {
		raw, marshalErr := common.Marshal(cfg)
		require.NoError(t, marshalErr)
		hash, hashErr := model.ModelPricingConfigHash(cfg)
		require.NoError(t, hashErr)
		resolved[canonical] = pricingruntime.ResolvedPrice{CanonicalModelID: canonical, Authority: pricingruntime.AuthorityOfficial, ConfigJSON: string(raw), ConfigHash: hash, OfficialConfigJSON: string(raw), OfficialConfigHash: hash}
	}
	require.NoError(t, pricingruntime.Global.Publish(&pricingruntime.PricingGeneration{Revision: state.Revision, OfficialSnapshotID: state.ActiveOfficialSnapshotID, ExactAliases: aliases, PatternAliases: []pricingruntime.AliasBinding{}, Prices: resolved, ModifierPolicies: map[string]pricingruntime.ModifierPolicy{}, BuiltFromInputsHash: "channel-pricing-test"}))
}

func newChannelPricingServer(t *testing.T, body string) *httptest.Server {
	return newChannelPricingResponseServer(t, http.StatusOK, body)
}

func newChannelPricingResponseServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	previousClient := GetHttpClient()
	SetHttpClientForTest(http.DefaultClient)
	t.Cleanup(func() { SetHttpClientForTest(previousClient) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/pricing", r.URL.Path)
		assert.Equal(t, "Bearer stored-channel-key", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func seedChannelPricingChannel(t *testing.T, id int, serverURL string) {
	t.Helper()
	baseURL := serverURL
	require.NoError(t, model.DB.Create(&model.Channel{Id: id, Name: "stored-pricing-channel", Type: 1, Key: "stored-channel-key", Status: common.ChannelStatusEnabled, BaseURL: &baseURL}).Error)
}

func TestChannelPricingImportPreviewDisabledWritesNoCandidate(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	common.OptionMap["ChannelPricingImportEnabled"] = "false"
	common.OptionMapRWMutex.Unlock()
	var before int64
	require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Count(&before).Error)

	result, err := ChannelPricingImportPreview(context.Background(), 1, "root")
	require.Error(t, err)
	assert.Nil(t, result)
	var after int64
	require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Count(&after).Error)
	assert.Equal(t, before, after)
}

func TestChannelPricingImportPreviewDeduplicatesAliasesAndPreservesCompleteCachePricing(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	enableChannelPricingImportForTest(t)
	current := completeChannelPricingConfig(t, 1, 3)
	publishChannelPricingGeneration(t, map[string]model.ModelPricingConfig{"canonical-model": current}, map[string]string{"alias-model": "canonical-model"})
	body := `{"success":true,"data":[` +
		`{"model_name":"canonical-model","quota_type":0,"model_ratio":0,"completion_ratio":1,"cache_ratio":0,"create_cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":2,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0},` +
		`{"model_name":"alias-model","quota_type":0,"model_ratio":0,"completion_ratio":1,"cache_ratio":0,"create_cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":2,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0}]}`
	server := newChannelPricingServer(t, body)
	seedChannelPricingChannel(t, 701, server.URL)
	stateBefore, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)

	preview, err := ChannelPricingImportPreview(context.Background(), 701, "root")
	require.NoError(t, err)
	require.Len(t, preview.Rows, 1)
	row := preview.Rows[0]
	assert.Equal(t, "canonical-model", row.CanonicalModelID)
	assert.Contains(t, row.Aliases, "alias-model")
	assert.True(t, row.Supported)
	assert.True(t, row.Selectable)
	require.NotNil(t, row.ProposedConfig.Ratio)
	assert.Zero(t, *row.ProposedConfig.Ratio, "explicit upstream zero must remain explicit")
	require.NotNil(t, row.ProposedConfig.CreateCache1hRatio)
	assert.Equal(t, 2.0, *row.ProposedConfig.CreateCache1hRatio)
	stateAfter, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, stateBefore, stateAfter)
	var localCount int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Count(&localCount).Error)
	assert.Zero(t, localCount)
}

func TestChannelPricingImportPreviewMarksUnequalCanonicalVariantsUnselectable(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	enableChannelPricingImportForTest(t)
	publishChannelPricingGeneration(t, map[string]model.ModelPricingConfig{"canonical-model": completeChannelPricingConfig(t, 1, 1)}, map[string]string{"alias-model": "canonical-model"})
	body := `{"success":true,"data":[` +
		`{"model_name":"canonical-model","quota_type":0,"model_ratio":1,"completion_ratio":1,"cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":1,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0},` +
		`{"model_name":"alias-model","quota_type":0,"model_ratio":2,"completion_ratio":1,"cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":1,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0}]}`
	server := newChannelPricingServer(t, body)
	seedChannelPricingChannel(t, 702, server.URL)

	preview, err := ChannelPricingImportPreview(context.Background(), 702, "root")
	require.NoError(t, err)
	require.Len(t, preview.Rows, 1)
	assert.False(t, preview.Rows[0].Supported)
	assert.True(t, preview.Rows[0].Conflict)
	assert.False(t, preview.Rows[0].Selectable)
	assert.False(t, preview.Rows[0].SelectedByDefault)
}

func TestChannelPricingImportApplyIsAtomicConflictCheckedAndIdempotent(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	enableChannelPricingImportForTest(t)
	oldConfig := completeChannelPricingConfig(t, 1, 1)
	oldRaw, err := common.Marshal(oldConfig)
	require.NoError(t, err)
	oldHash, err := model.ModelPricingConfigHash(oldConfig)
	require.NoError(t, err)
	require.NoError(t, model.DB.Create(&model.ModelPricingOverride{ModelName: "replace-model", PricingConfig: string(oldRaw), ConfigHash: oldHash, Origin: model.ModelPricingOverrideOriginAdmin, Version: 1}).Error)
	state, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	require.NoError(t, pricingruntime.Global.Publish(&pricingruntime.PricingGeneration{
		Revision:           state.Revision,
		OfficialSnapshotID: state.ActiveOfficialSnapshotID,
		ExactAliases:       map[string]string{},
		PatternAliases:     []pricingruntime.AliasBinding{},
		Prices: map[string]pricingruntime.ResolvedPrice{
			"replace-model": {CanonicalModelID: "replace-model", Authority: pricingruntime.AuthorityLocal, ConfigJSON: string(oldRaw), ConfigHash: oldHash, LocalOrigin: model.ModelPricingOverrideOriginAdmin},
		},
		ModifierPolicies:    map[string]pricingruntime.ModifierPolicy{},
		BuiltFromInputsHash: "channel-pricing-conflict",
	}))
	require.NoError(t, model.DB.Create(&model.Model{ModelName: "replace-model", Status: 1}).Error)
	body := `{"success":true,"data":[{"model_name":"replace-model","quota_type":0,"model_ratio":2,"completion_ratio":1,"cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":2,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0}]}`
	server := newChannelPricingServer(t, body)
	seedChannelPricingChannel(t, 703, server.URL)
	preview, err := ChannelPricingImportPreview(context.Background(), 703, "root")
	require.NoError(t, err)
	require.Len(t, preview.Rows, 1)
	assert.True(t, preview.Rows[0].Conflict)
	assert.False(t, preview.Rows[0].SelectedByDefault)

	_, err = ChannelPricingImportApply(context.Background(), "root", ChannelPricingApplyRequest{CandidateID: preview.CandidateID, CandidateHash: preview.CandidateHash, Rows: []ChannelPricingApplyRow{{CanonicalModelID: "replace-model"}}})
	require.Error(t, err)
	var unchanged model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", "replace-model").First(&unchanged).Error)
	assert.Equal(t, oldHash, unchanged.ConfigHash)
	stateAfterFailure, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	assert.Equal(t, state.Revision, stateAfterFailure.Revision)

	request := ChannelPricingApplyRequest{CandidateID: preview.CandidateID, CandidateHash: preview.CandidateHash, Rows: []ChannelPricingApplyRow{{CanonicalModelID: "replace-model", ReplaceExisting: true, ExpectedOldHash: oldHash}}}
	applied, err := ChannelPricingImportApply(context.Background(), "root", request)
	require.NoError(t, err)
	assert.Equal(t, 1, applied.Updated)
	assert.False(t, applied.AlreadyApplied)
	assert.Equal(t, state.Revision+1, applied.Revision)
	var audits int64
	require.NoError(t, model.DB.Model(&model.ModelPricingRevision{}).Where("candidate_hash = ?", preview.CandidateHash).Count(&audits).Error)
	assert.Equal(t, int64(1), audits)

	repeated, err := ChannelPricingImportApply(context.Background(), "root", request)
	require.NoError(t, err)
	assert.True(t, repeated.AlreadyApplied)
	assert.Equal(t, applied.Revision, repeated.Revision)
	var auditsAfter int64
	require.NoError(t, model.DB.Model(&model.ModelPricingRevision{}).Where("candidate_hash = ?", preview.CandidateHash).Count(&auditsAfter).Error)
	assert.Equal(t, audits, auditsAfter)
	finalState, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	assert.Equal(t, applied.Revision, finalState.Revision)
}

func TestChannelPricingImportMalformedResponsePersistsNoCandidate(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	enableChannelPricingImportForTest(t)
	publishChannelPricingGeneration(t, map[string]model.ModelPricingConfig{}, map[string]string{})
	server := newChannelPricingServer(t, `{"success":true,"data":`)
	seedChannelPricingChannel(t, 704, server.URL)
	var before int64
	require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Count(&before).Error)

	preview, err := ChannelPricingImportPreview(context.Background(), 704, "root")
	require.Error(t, err)
	assert.Nil(t, preview)
	var after int64
	require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Count(&after).Error)
	assert.Equal(t, before, after)
	assert.False(t, strings.Contains(err.Error(), "stored-channel-key"))
}
func TestChannelPricingImportPreviewRejectsUnsafeResponsesWithoutWrites(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "non-2xx", status: http.StatusBadGateway, body: `{"success":true,"data":[]}`},
		{name: "empty", status: http.StatusOK, body: ""},
		{name: "no-data", status: http.StatusOK, body: `{"success":true,"data":[]}`},
		{name: "malformed", status: http.StatusOK, body: `{"success":true,"data":`},
		{name: "oversized", status: http.StatusOK, body: strings.Repeat("x", channelPricingImportMaxBytes+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupOfficialMetadataServiceTestDB(t)
			enableChannelPricingImportForTest(t)
			publishChannelPricingGeneration(t, map[string]model.ModelPricingConfig{}, map[string]string{})
			server := newChannelPricingResponseServer(t, tc.status, tc.body)
			seedChannelPricingChannel(t, 720, server.URL)
			var before int64
			require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Count(&before).Error)

			preview, err := ChannelPricingImportPreview(context.Background(), 720, "root")
			require.Error(t, err)
			assert.Nil(t, preview)
			var after int64
			require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Count(&after).Error)
			assert.Equal(t, before, after)
		})
	}
}

func TestChannelPricingImportPreviewMarksInvalidAndOrphanRowsUnselectable(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	enableChannelPricingImportForTest(t)
	publishChannelPricingGeneration(t, map[string]model.ModelPricingConfig{}, map[string]string{})
	body := `{"success":true,"data":[` +
		`{"model_name":"orphan-model","quota_type":0,"model_ratio":1,"completion_ratio":1,"cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":1,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0},` +
		`{"model_name":"invalid-model","quota_type":0,"model_ratio":1,"completion_ratio":1}]}`
	server := newChannelPricingServer(t, body)
	seedChannelPricingChannel(t, 721, server.URL)

	preview, err := ChannelPricingImportPreview(context.Background(), 721, "root")
	require.NoError(t, err)
	require.Len(t, preview.Rows, 2)
	for _, row := range preview.Rows {
		assert.False(t, row.Selectable, row.CanonicalModelID)
		if row.CanonicalModelID == "orphan-model" {
			assert.True(t, row.Orphan)
			assert.True(t, row.Supported)
		} else {
			assert.True(t, row.Orphan)
			assert.False(t, row.Supported)
		}
	}
}

func prepareSingleChannelPricingCandidate(t *testing.T, channelID int) *ChannelPricingPreviewResponse {
	t.Helper()
	setupOfficialMetadataServiceTestDB(t)
	enableChannelPricingImportForTest(t)
	cfg := completeChannelPricingConfig(t, 1, 1)
	publishChannelPricingGeneration(t, map[string]model.ModelPricingConfig{"guard-model": cfg}, map[string]string{})
	require.NoError(t, model.DB.Create(&model.Model{ModelName: "guard-model", Status: 1}).Error)
	body := `{"success":true,"data":[{"model_name":"guard-model","quota_type":0,"model_ratio":2,"completion_ratio":1,"cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":1,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0}]}`
	server := newChannelPricingServer(t, body)
	seedChannelPricingChannel(t, channelID, server.URL)
	preview, err := ChannelPricingImportPreview(context.Background(), channelID, "root")
	require.NoError(t, err)
	require.Len(t, preview.Rows, 1)
	require.True(t, preview.Rows[0].Selectable)
	return preview
}

func TestChannelPricingImportApplyRejectsCandidateDriftWithoutWrites(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, candidate *model.ChannelPricingImportCandidate)
	}{
		{name: "expired", mutate: func(t *testing.T, candidate *model.ChannelPricingImportCandidate) {
			require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Where("id = ?", candidate.ID).Update("expires_at", common.GetTimestamp()-1).Error)
		}},
		{name: "tampered", mutate: func(t *testing.T, candidate *model.ChannelPricingImportCandidate) {
			require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Where("id = ?", candidate.ID).Update("payload_json", candidate.PayloadJSON+" ").Error)
		}},
		{name: "channel-drift", mutate: func(t *testing.T, candidate *model.ChannelPricingImportCandidate) {
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", candidate.ChannelID).Update("key", "changed-key").Error)
		}},
		{name: "local-drift", mutate: func(t *testing.T, candidate *model.ChannelPricingImportCandidate) {
			cfg := completeChannelPricingConfig(t, 9, 1)
			raw, err := common.Marshal(cfg)
			require.NoError(t, err)
			hash, err := model.ModelPricingConfigHash(cfg)
			require.NoError(t, err)
			require.NoError(t, model.DB.Create(&model.ModelPricingOverride{ModelName: "guard-model", PricingConfig: string(raw), ConfigHash: hash, Origin: model.ModelPricingOverrideOriginAdmin, Version: 1}).Error)
		}},
		{name: "revision-drift", mutate: func(t *testing.T, candidate *model.ChannelPricingImportCandidate) {
			require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
				if err := model.LockPricingRuntimeAuthorityTx(tx, "channel-pricing-test"); err != nil {
					return err
				}
				_, err := model.BumpPricingRuntimeRevisionTx(tx)
				return err
			}))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			preview := prepareSingleChannelPricingCandidate(t, 730)
			var candidate model.ChannelPricingImportCandidate
			require.NoError(t, model.DB.Where("candidate_id = ?", preview.CandidateID).First(&candidate).Error)
			tc.mutate(t, &candidate)
			_, err := ChannelPricingImportApply(context.Background(), "root", ChannelPricingApplyRequest{CandidateID: preview.CandidateID, CandidateHash: preview.CandidateHash, Rows: []ChannelPricingApplyRow{{CanonicalModelID: "guard-model"}}})
			require.Error(t, err)
			var audits int64
			require.NoError(t, model.DB.Model(&model.ModelPricingRevision{}).Where("candidate_hash = ?", preview.CandidateHash).Count(&audits).Error)
			assert.Zero(t, audits)
		})
	}
}

func TestChannelPricingImportApplyConcurrentSelectionIsIdempotent(t *testing.T) {
	preview := prepareSingleChannelPricingCandidate(t, 731)
	request := ChannelPricingApplyRequest{CandidateID: preview.CandidateID, CandidateHash: preview.CandidateHash, Rows: []ChannelPricingApplyRow{{CanonicalModelID: "guard-model"}}}
	results := make([]*ChannelPricingApplyResult, 2)
	errors := make([]error, 2)
	var group sync.WaitGroup
	for index := range results {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			results[index], errors[index] = ChannelPricingImportApply(context.Background(), "root", request)
		}(index)
	}
	group.Wait()
	successes := 0
	for index := range results {
		if errors[index] == nil {
			successes++
			assert.NotNil(t, results[index])
		}
	}
	assert.Equal(t, 2, successes, errors)
	var audits int64
	require.NoError(t, model.DB.Model(&model.ModelPricingRevision{}).Where("candidate_hash = ?", preview.CandidateHash).Count(&audits).Error)
	assert.Equal(t, int64(1), audits)
}
func TestChannelPricingImportApplyRejectsAliasDrift(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	enableChannelPricingImportForTest(t)
	cfg := completeChannelPricingConfig(t, 1, 1)
	state, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).Where("id = ?", model.PricingRuntimeStateSingletonID).Update("active_official_snapshot_id", "channel-alias-snapshot").Error)
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{SnapshotID: "channel-alias-snapshot", NormalizedExpression: "source-alias", MatchKind: model.CatalogAliasMatchExact, CanonicalModelID: "guard-model"}).Error)
	require.NoError(t, pricingruntime.Global.Publish(&pricingruntime.PricingGeneration{Revision: state.Revision, OfficialSnapshotID: "channel-alias-snapshot", ExactAliases: map[string]string{"source-alias": "guard-model"}, PatternAliases: []pricingruntime.AliasBinding{}, Prices: map[string]pricingruntime.ResolvedPrice{"guard-model": {CanonicalModelID: "guard-model", Authority: pricingruntime.AuthorityOfficial, ConfigJSON: mustPricingConfigJSON(t, cfg), ConfigHash: mustPricingConfigHash(t, cfg)}}, ModifierPolicies: map[string]pricingruntime.ModifierPolicy{}, BuiltFromInputsHash: "channel-alias-test"}))
	require.NoError(t, model.DB.Create(&model.Model{ModelName: "guard-model", Status: 1}).Error)
	server := newChannelPricingServer(t, `{"success":true,"data":[{"model_name":"source-alias","quota_type":0,"model_ratio":2,"completion_ratio":1,"cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":1,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0}]}`)
	seedChannelPricingChannel(t, 732, server.URL)
	preview, err := ChannelPricingImportPreview(context.Background(), 732, "root")
	require.NoError(t, err)
	require.Len(t, preview.Rows, 1)
	require.NoError(t, model.DB.Model(&model.CatalogModelAlias{}).Where("snapshot_id = ? AND normalized_expression = ?", "channel-alias-snapshot", "source-alias").Update("canonical_model_id", "other-model").Error)
	_, err = ChannelPricingImportApply(context.Background(), "root", ChannelPricingApplyRequest{CandidateID: preview.CandidateID, CandidateHash: preview.CandidateHash, Rows: []ChannelPricingApplyRow{{CanonicalModelID: "guard-model"}}})
	require.Error(t, err)
}

func mustPricingConfigJSON(t *testing.T, cfg model.ModelPricingConfig) string {
	t.Helper()
	raw, err := common.Marshal(cfg)
	require.NoError(t, err)
	return string(raw)
}

func mustPricingConfigHash(t *testing.T, cfg model.ModelPricingConfig) string {
	t.Helper()
	hash, err := model.ModelPricingConfigHash(cfg)
	require.NoError(t, err)
	return hash
}

func TestChannelPricingImportApplyMixedSelectionIsAtomic(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	enableChannelPricingImportForTest(t)
	aConfig := completeChannelPricingConfig(t, 1, 1)
	zConfig := completeChannelPricingConfig(t, 1, 1)
	zRaw := mustPricingConfigJSON(t, zConfig)
	zHash := mustPricingConfigHash(t, zConfig)
	require.NoError(t, model.DB.Create(&model.Model{ModelName: "a-model", Status: 1}).Error)
	require.NoError(t, model.DB.Create(&model.Model{ModelName: "z-model", Status: 1}).Error)
	require.NoError(t, model.DB.Create(&model.ModelPricingOverride{ModelName: "z-model", PricingConfig: zRaw, ConfigHash: zHash, Origin: model.ModelPricingOverrideOriginAdmin, Version: 1}).Error)
	state, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	require.NoError(t, pricingruntime.Global.Publish(&pricingruntime.PricingGeneration{Revision: state.Revision, OfficialSnapshotID: state.ActiveOfficialSnapshotID, ExactAliases: map[string]string{}, PatternAliases: []pricingruntime.AliasBinding{}, Prices: map[string]pricingruntime.ResolvedPrice{
		"a-model": {CanonicalModelID: "a-model", Authority: pricingruntime.AuthorityOfficial, ConfigJSON: mustPricingConfigJSON(t, aConfig), ConfigHash: mustPricingConfigHash(t, aConfig)},
		"z-model": {CanonicalModelID: "z-model", Authority: pricingruntime.AuthorityLocal, ConfigJSON: zRaw, ConfigHash: zHash, LocalOrigin: model.ModelPricingOverrideOriginAdmin},
	}, ModifierPolicies: map[string]pricingruntime.ModifierPolicy{}, BuiltFromInputsHash: "channel-mixed-test"}))
	server := newChannelPricingServer(t, `{"success":true,"data":[{"model_name":"a-model","quota_type":0,"model_ratio":2,"completion_ratio":1,"cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":1,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0},{"model_name":"z-model","quota_type":0,"model_ratio":3,"completion_ratio":1,"cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":1,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0}]}`)
	seedChannelPricingChannel(t, 733, server.URL)
	preview, err := ChannelPricingImportPreview(context.Background(), 733, "root")
	require.NoError(t, err)
	require.Len(t, preview.Rows, 2)
	_, err = ChannelPricingImportApply(context.Background(), "root", ChannelPricingApplyRequest{CandidateID: preview.CandidateID, CandidateHash: preview.CandidateHash, Rows: []ChannelPricingApplyRow{{CanonicalModelID: "a-model"}, {CanonicalModelID: "z-model"}}})
	require.Error(t, err)
	var aLocal model.ModelPricingOverride
	assert.Error(t, model.DB.Where("model_name = ?", "a-model").First(&aLocal).Error)
	var zLocal model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", "z-model").First(&zLocal).Error)
	assert.Equal(t, zHash, zLocal.ConfigHash)
}
