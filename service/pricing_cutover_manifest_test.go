package service

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func prepareCutoverManifestTest(t *testing.T) {
	t.Helper()
	ratio_setting.InitRatioSettings()
	require.NoError(t, model.DB.AutoMigrate(
		&model.Model{},
		&model.Vendor{},
		&model.Channel{},
		&model.Ability{},
		&model.Option{},
		&model.ModelPricingOverride{},
		&model.OfficialPricingSnapshot{},
		&model.OfficialModelPrice{},
		&model.Task{},
		&model.Log{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.ModelPricingOverride{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.ModelPricingRevision{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.OfficialModelPrice{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.CatalogModelAlias{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.OfficialPricingSnapshot{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.Ability{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.Model{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.Task{}).Error)
	if model.LOG_DB != nil {
		_ = model.LOG_DB.Where("1 = 1").Delete(&model.Log{}).Error
	}
}

func seedReviewFixture26Routable10Unpriced(t *testing.T) {
	t.Helper()
	// Abilities join requires an enabled channel row.
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.Channel{}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:     1,
		Name:   "fixture-channel",
		Type:   1,
		Status: common.ChannelStatusEnabled,
	}).Error)

	snapshotID := "op_e2_fixture"
	require.NoError(t, model.DB.Create(&model.OfficialPricingSnapshot{
		SnapshotID: snapshotID,
		Status:     model.OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", snapshotID).Error)

	// 26 routable models via enabled abilities.
	// 16 have exact official price; 10 lack exact official/manual (exact-unpriced).
	for i := 1; i <= 26; i++ {
		name := fixtureModelName(i)
		require.NoError(t, model.DB.Create(&model.Model{
			ModelName: name,
			Status:    1,
		}).Error)
		require.NoError(t, model.DB.Create(&model.Ability{
			Group:     "default",
			Model:     name,
			ChannelId: 1,
			Enabled:   true,
		}).Error)
		if i <= 16 {
			require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
				SnapshotID:      snapshotID,
				Provider:        "openai",
				ModelName:       name,
				ModelRatio:      float64(i),
				CompletionRatio: 2,
				Active:          true,
				Lifecycle:       model.OfficialPriceLifecycleFresh,
			}).Error)
		}
	}

	// Alias conflict: two local prices for same family.
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{
		SnapshotID:           snapshotID,
		NormalizedExpression: "fixture-alias",
		MatchKind:            model.CatalogAliasMatchExact,
		CanonicalModelID:     fixtureModelName(1),
		Source:               model.CatalogAliasSourceOfficial,
	}).Error)
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		if err := model.UpsertModelPricingOverrideTx(tx, fixtureModelName(1), model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(9),
		}, model.ModelPricingOverrideOriginAdmin); err != nil {
			return err
		}
		return model.UpsertModelPricingOverrideTx(tx, "fixture-alias", model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(11),
		}, model.ModelPricingOverrideOriginAdmin)
	}))

	// Invalid local config blocker.
	require.NoError(t, model.DB.Create(&model.ModelPricingOverride{
		ModelName:     "fixture-invalid-config",
		PricingConfig: `{"mode":"per-token","ratio":`,
		Origin:        model.ModelPricingOverrideOriginAdmin,
	}).Error)

	// Unfinished task with billing context for complete target coverage.
	require.NoError(t, model.DB.Create(&model.Task{
		TaskID:   "task-unfinished-1",
		Platform: "sora",
		Status:   model.TaskStatusInProgress,
		Properties: model.Properties{
			OriginModelName: "suno_music",
		},
		PrivateData: model.TaskPrivateData{
			BillingContext: &model.TaskBillingContext{
				ModelPrice:      0.1,
				PerCallBilling:  true,
				OriginModelName: "suno_music",
			},
		},
	}).Error)
}

func fixtureModelName(i int) string {
	return fmt.Sprintf("fixture-routable-%02d", i)
}

func snapshotRelevantTableCounts(t *testing.T) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	count := func(name string, m any) {
		var n int64
		require.NoError(t, model.DB.Model(m).Count(&n).Error)
		out[name] = n
	}
	count("overrides", &model.ModelPricingOverride{})
	count("official", &model.OfficialModelPrice{})
	count("abilities", &model.Ability{})
	count("policies", &model.BillingModifierPolicy{})
	count("policy_revisions", &model.BillingModifierPolicyRevision{})
	count("aliases", &model.CatalogModelAlias{})
	count("tasks", &model.Task{})
	count("options", &model.Option{})
	if model.LOG_DB != nil {
		var n int64
		_ = model.LOG_DB.Model(&model.Log{}).Count(&n)
		out["logs"] = n
	}
	return out
}

func TestGeneratePricingCutoverManifestDeterministicAndZeroWrite(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	before := snapshotRelevantTableCounts(t)

	m1, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	require.NoError(t, err)
	require.NotNil(t, m1)
	assert.Equal(t, PricingCutoverManifestSchemaV1, m1.SchemaVersion)
	assert.NotEmpty(t, m1.ManifestHash)
	assert.Equal(t, 26, m1.Counts.Routable)
	assert.Equal(t, 10, m1.Counts.ExactUnpriced)
	assert.Equal(t, 0, m1.Counts.UnclassifiedRoutable)
	assert.Equal(t, 26, m1.Counts.RoutableClassified)
	assert.Greater(t, m1.Counts.Candidates, 0)
	assert.NotEmpty(t, m1.ModifierPolicyHash)
	assert.NotEmpty(t, m1.SourceDBFingerprint)
	assert.NotEqual(t, "*gorm.DB", m1.SourceDBFingerprint)
	assert.NotEmpty(t, m1.LogDBFingerprint)

	// Every fixture routable name must appear with an explicit classification.
	classified := map[string]string{}
	for _, c := range m1.Candidates {
		if !c.Routable {
			continue
		}
		switch c.Source {
		case CutoverSourceLocalOverride, CutoverSourceAliasConflict, CutoverSourceOfficialFresh,
			CutoverSourceOfficialStale, CutoverSourceFallbackOnly, CutoverSourceImplicit37_5,
			CutoverSourceModelsPricingConfig, CutoverSourceUnclassified:
			if _, ok := classified[c.ModelName]; !ok {
				classified[c.ModelName] = c.Source
			}
		}
	}
	for i := 1; i <= 26; i++ {
		name := fixtureModelName(i)
		src, ok := classified[name]
		assert.True(t, ok, "routable %s must be classified by name", name)
		assert.NotEqual(t, CutoverSourceUnclassified, src, "routable %s must not be unclassified", name)
		if i == 1 {
			// fixture-01 has local override (and alias conflict on fixture-alias).
			assert.Contains(t, []string{CutoverSourceLocalOverride, CutoverSourceAliasConflict}, src)
		} else if i <= 16 {
			assert.Equal(t, CutoverSourceOfficialFresh, src, "fixture %s expected official_fresh", name)
		} else {
			assert.Equal(t, CutoverSourceImplicit37_5, src, "fixture %s expected implicit unpriced", name)
		}
	}

	// Live policy row is inventory authority.
	var policy model.BillingModifierPolicy
	require.NoError(t, model.DB.Where("policy_key = ?", model.BillingModifierPolicyKeyDefault).First(&policy).Error)
	assert.Equal(t, policy.PolicyHash, m1.ModifierPolicyHash)
	assert.Equal(t, policy.Version, m1.ModifierPolicyVersion)

	// Live ModelPrice map is inventoried (not defaults-only).
	assert.Greater(t, m1.Counts.TaskPerCall, 0)
	assert.Greater(t, m1.Counts.LegacyOption, 0)

	// Unfinished task carries complete target + target revision.
	var unfinishedSeen bool
	for _, c := range m1.Candidates {
		if c.Source == CutoverSourceUnfinishedTask {
			unfinishedSeen = true
			assert.NotEmpty(t, c.ConfigHash, "unfinished task must have target config hash")
			require.NotNil(t, c.CompleteConfig)
			assert.Equal(t, m1.PricingRevision, c.TargetPricingRevision)
			assert.Equal(t, m1.ModifierPolicyHash, c.PolicyHash)
		}
	}
	assert.True(t, unfinishedSeen)

	// Legacy option source is explicitly assigned.
	var legacySeen bool
	for _, c := range m1.Candidates {
		if c.Source == CutoverSourceLegacyOption {
			legacySeen = true
			assert.NotEmpty(t, c.ConfigHash)
			break
		}
	}
	assert.True(t, legacySeen)

	// Modifier formula inventory present.
	var formulaSeen bool
	for _, c := range m1.Candidates {
		if c.Source == CutoverSourceModifierFormula {
			formulaSeen = true
			break
		}
	}
	assert.True(t, formulaSeen)

	// Unresolved alias conflict + invalid config are blockers.
	var hasAliasBlocker, hasInvalidBlocker bool
	for _, b := range m1.Blockers {
		if b.Source == CutoverSourceAliasConflict && b.Blocker {
			hasAliasBlocker = true
		}
		if b.Source == CutoverSourceInvalidConfig || (b.Blocker && b.ModelName == "fixture-invalid-config") {
			hasInvalidBlocker = true
		}
	}
	assert.True(t, hasAliasBlocker, "alias conflict must be blocker")
	assert.True(t, hasInvalidBlocker, "invalid config must be blocker")

	m2, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	require.NoError(t, err)
	assert.Equal(t, m1.ManifestHash, m2.ManifestHash, "two runs on same data must match hash")
	assert.Equal(t, len(m1.Candidates), len(m2.Candidates))
	assert.Equal(t, m1.SourceDBFingerprint, m2.SourceDBFingerprint)

	after := snapshotRelevantTableCounts(t)
	assert.Equal(t, before, after, "generation must not write primary tables")
}

func TestGeneratePricingCutoverManifestLogDBFailClosed(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	m, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{FailLogDB: true})
	require.NoError(t, err)
	assert.True(t, m.UsageUnknown)
	assert.True(t, m.BlocksDestructive)
	assert.Equal(t, "logdb=usage_unknown", m.LogDBFingerprint)
	// Local candidates should carry fail-closed flags for destructive proposals.
	var saw bool
	for _, c := range m.Candidates {
		if c.Source == CutoverSourceLocalOverride {
			assert.True(t, c.UsageUnknown)
			assert.True(t, c.BlocksDestructive)
			saw = true
		}
	}
	assert.True(t, saw)
}

func TestGeneratePricingCutoverManifestSkipLogDBBlocksDestructive(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	m, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{SkipLogDB: true})
	require.NoError(t, err)
	assert.True(t, m.UsageUnknown)
	assert.True(t, m.BlocksDestructive)
	assert.Equal(t, "logdb=usage_unknown", m.LogDBFingerprint)
}

func TestGeneratePricingCutoverManifestMissingPolicyProposedOnly(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.BillingModifierPolicyRevision{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.BillingModifierPolicy{}).Error)

	before := snapshotRelevantTableCounts(t)
	m, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{SkipLogDB: true})
	require.NoError(t, err)
	after := snapshotRelevantTableCounts(t)
	assert.Equal(t, before["policies"], after["policies"], "must not seed policy")
	assert.Equal(t, int64(0), after["policies"])

	var policyCandidate PricingCutoverCandidate
	var found bool
	for _, c := range m.Candidates {
		if c.Source == CutoverSourceModifierPolicy {
			policyCandidate = c
			found = true
			break
		}
	}
	require.True(t, found)
	assert.True(t, policyCandidate.Blocker)
	assert.Equal(t, CutoverActionSeedPolicy, policyCandidate.ProposedAction)
	assert.NotEmpty(t, policyCandidate.PolicyHash)
}

func TestWritePricingCutoverManifestArtifacts(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	m, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{SkipLogDB: true})
	require.NoError(t, err)

	dir := t.TempDir()
	jsonPath, csvPath, err := WritePricingCutoverManifestArtifacts(m, dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "pricing-cutover-manifest.json"), jsonPath)
	assert.Equal(t, filepath.Join(dir, "pricing-cutover-manifest.csv"), csvPath)

	jsonBytes, err := os.ReadFile(jsonPath)
	require.NoError(t, err)
	assert.Contains(t, string(jsonBytes), m.ManifestHash)
	csvBytes, err := os.ReadFile(csvPath)
	require.NoError(t, err)
	assert.Contains(t, string(csvBytes), "source,model_name,canonical_target")
	assert.Contains(t, string(csvBytes), "target_pricing_revision")
}

func TestRequireCatalogFoundationSchemaReadOnly(t *testing.T) {
	// Happy path after foundation exists.
	prepareCutoverManifestTest(t)
	require.NoError(t, model.RequireCatalogFoundationSchema())
}

func TestGeneratePricingCutoverManifestLiveOptionAndTaskPricePatch(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	customModel := "operator-live-cutover-price"
	customPriceJSON := fmt.Sprintf(`{"%s":1.25}`, customModel)
	require.NoError(t, model.DB.Where("key = ?", "ModelPrice").Delete(&model.Option{}).Error)
	require.NoError(t, model.DB.Create(&model.Option{Key: "ModelPrice", Value: customPriceJSON}).Error)

	oldPatches := append([]string(nil), constant.TaskPricePatches...)
	t.Cleanup(func() {
		constant.TaskPricePatches = oldPatches
		ratio_setting.ResetFallbackPricingToDefaults()
	})
	constant.TaskPricePatches = common.ParseTaskPricePatches("sora-live-patch-model")

	// Mimic CLI authority load: defaults then read-only option overlay.
	ratio_setting.InitRatioSettings()
	require.NoError(t, model.LoadOptionAuthorityReadOnly())

	before := snapshotRelevantTableCounts(t)
	beforeFP, err := computeSourceFingerprintForTest(t)
	require.NoError(t, err)

	m, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{SkipLogDB: true})
	require.NoError(t, err)
	require.NotNil(t, m)
	assert.NotEmpty(t, m.ManifestHash)

	after := snapshotRelevantTableCounts(t)
	afterFP, err := computeSourceFingerprintForTest(t)
	require.NoError(t, err)
	assert.Equal(t, before, after, "live authority inventory must be zero-write")
	assert.Equal(t, beforeFP, afterFP)

	var sawLivePrice, sawPatch bool
	for _, c := range m.Candidates {
		if c.ModelName == customModel && c.Source == CutoverSourceTaskPerCall {
			sawLivePrice = true
			assert.True(t, c.HasExactPrice)
			assert.NotEmpty(t, c.ConfigHash)
			assert.NotNil(t, c.CompleteConfig)
		}
		if c.ModelName == "sora-live-patch-model" && c.Source == CutoverSourceTaskPricePatch {
			sawPatch = true
			// With no live price the candidate is still inventoried (possibly blocker).
			assert.Contains(t, c.Reason, "TASK_PRICE_PATCH")
			assert.NotEmpty(t, c.CanonicalTarget)
			assert.NotEmpty(t, c.ModelName)
		}
	}
	assert.True(t, sawLivePrice, "operator ModelPrice must appear as live map candidate")
	assert.True(t, sawPatch, "TASK_PRICE_PATCH model must appear in inventory")
}

func computeSourceFingerprintForTest(t *testing.T) (string, error) {
	t.Helper()
	// Reuse generator fingerprint helper indirectly via a tiny second generate
	// is heavy; instead hash option+override counts already covered. Keep a
	// cheap content token from options ModelPrice value.
	var opt model.Option
	if err := model.DB.Where("key = ?", "ModelPrice").First(&opt).Error; err != nil {
		return "", err
	}
	var overrideCount int64
	if err := model.DB.Model(&model.ModelPricingOverride{}).Count(&overrideCount).Error; err != nil {
		return "", err
	}
	return fmt.Sprintf("modelprice=%s|overrides=%d", opt.Value, overrideCount), nil
}

func pricingAuthorityTestCandidate(t *testing.T, source, name, canonical string, price float64) PricingCutoverCandidate {
	t.Helper()
	complete, err := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
		Mode: model.ModelPricingModePerRequest, Price: &price,
	})
	require.NoError(t, err)
	hash, err := model.ModelPricingConfigHash(complete)
	require.NoError(t, err)
	return PricingCutoverCandidate{
		Source: source, ModelName: name, CanonicalTarget: canonical,
		CompleteConfig: &complete, ConfigHash: hash, HasExactPrice: true,
		Reason: "authority overlap fixture", ProposedAction: CutoverActionMaterializeLocal,
	}
}

func TestPricingCutoverCanonicalAuthorityOverlap(t *testing.T) {
	local := pricingAuthorityTestCandidate(t, CutoverSourceLocalOverride, "overlap-model", "overlap-model", 1)
	projection := pricingAuthorityTestCandidate(t, CutoverSourceModelsPricingConfig, "overlap-model", "overlap-model", 2)
	taskPatch := pricingAuthorityTestCandidate(t, CutoverSourceTaskPricePatch, "overlap-model", "overlap-model", 3)

	t.Run("local beats different projection", func(t *testing.T) {
		authorities, err := buildPricingCutoverCanonicalAuthorities([]PricingCutoverCandidate{projection, local})
		require.NoError(t, err)
		require.Len(t, authorities, 1)
		winner := authorities[0]
		assert.Equal(t, CutoverSourceLocalOverride, winner.WinnerSource)
		assert.Equal(t, local.ConfigHash, winner.WinnerConfigHash)
		assert.False(t, winner.RequiresExplicitSourceWinner)
		assert.Len(t, winner.Provenance, 2)
	})

	t.Run("same config collapses with all provenance", func(t *testing.T) {
		sameTask := taskPatch
		sameTask.CompleteConfig, sameTask.ConfigHash = local.CompleteConfig, local.ConfigHash
		sameProjection := projection
		sameProjection.CompleteConfig, sameProjection.ConfigHash = local.CompleteConfig, local.ConfigHash
		authorities, err := buildPricingCutoverCanonicalAuthorities([]PricingCutoverCandidate{sameTask, sameProjection, local})
		require.NoError(t, err)
		require.Len(t, authorities, 1)
		assert.Equal(t, CutoverSourceLocalOverride, authorities[0].WinnerSource)
		assert.False(t, authorities[0].Conflict)
		assert.Len(t, authorities[0].Provenance, 3)
	})

	t.Run("task patch conflict requires explicit source winner", func(t *testing.T) {
		authorities, err := buildPricingCutoverCanonicalAuthorities([]PricingCutoverCandidate{projection, taskPatch})
		require.NoError(t, err)
		require.Len(t, authorities, 1)
		authority := authorities[0]
		assert.True(t, authority.Conflict)
		assert.True(t, authority.RequiresExplicitSourceWinner)
		assert.Empty(t, authority.WinnerCandidateID)

		candidatesByID := map[string]PricingCutoverCandidate{}
		for _, candidate := range []PricingCutoverCandidate{projection, taskPatch} {
			id, idErr := PricingCutoverCandidateID(candidate)
			require.NoError(t, idErr)
			candidatesByID[id] = candidate
		}
		req := &PricingCutoverApplyRequest{Manifest: &PricingCutoverManifest{Authorities: authorities}}
		err = validatePricingCutoverSourceConflicts(req, candidatesByID)
		require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
		taskID, idErr := PricingCutoverCandidateID(taskPatch)
		require.NoError(t, idErr)
		req.SourceConflictResolutions = []PricingCutoverSourceConflictResolution{{
			CanonicalTarget: "overlap-model", WinnerCandidateID: taskID, Reason: "reviewed task patch",
		}}
		require.NoError(t, validatePricingCutoverSourceConflicts(req, candidatesByID))
	})

	t.Run("three source ordering and winner provenance hash are deterministic", func(t *testing.T) {
		first, err := buildPricingCutoverCanonicalAuthorities([]PricingCutoverCandidate{taskPatch, local, projection})
		require.NoError(t, err)
		second, err := buildPricingCutoverCanonicalAuthorities([]PricingCutoverCandidate{projection, taskPatch, local})
		require.NoError(t, err)
		assert.Equal(t, first, second)
		require.Len(t, first, 1)
		assert.Equal(t, CutoverSourceLocalOverride, first[0].WinnerSource)
		assert.Equal(t, local.ConfigHash, first[0].WinnerConfigHash)
		assert.Regexp(t, `^[a-f0-9]{64}$`, first[0].AuthorityHash)
		require.NotEmpty(t, first[0].WinnerCandidateID)
		assert.Equal(t, first[0].WinnerCandidateID, first[0].Provenance[0].CandidateID)
	})
}
