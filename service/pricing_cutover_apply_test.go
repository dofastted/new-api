package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type pricingCutoverStaticEvidenceProvider struct {
	mu       sync.Mutex
	calls    int
	evidence PricingCutoverLogEvidence
	err      error
}

func (p *pricingCutoverStaticEvidenceProvider) SamplePricingCutoverLogEvidence(context.Context) (PricingCutoverLogEvidence, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.evidence, p.err
}

func (p *pricingCutoverStaticEvidenceProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type pricingCutoverSequenceEvidenceProvider struct {
	mu       sync.Mutex
	evidence []PricingCutoverLogEvidence
	errors   []error
	calls    int
	txActive *atomic.Bool
}

func (p *pricingCutoverSequenceEvidenceProvider) SamplePricingCutoverLogEvidence(context.Context) (PricingCutoverLogEvidence, error) {
	if p.txActive != nil && p.txActive.Load() {
		panic("LOG evidence sampled inside primary transaction")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	index := p.calls
	p.calls++
	if index < len(p.errors) && p.errors[index] != nil {
		return PricingCutoverLogEvidence{}, p.errors[index]
	}
	if index >= len(p.evidence) {
		return PricingCutoverLogEvidence{}, errors.New("unexpected evidence sample")
	}
	return p.evidence[index], nil
}

func (p *pricingCutoverSequenceEvidenceProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type pricingCutoverMockPublisher struct {
	mu       sync.Mutex
	calls    int
	err      error
	delegate bool
	gens     []*pricingruntime.PricingGeneration
}

func (p *pricingCutoverMockPublisher) Publish(_ context.Context, gen *pricingruntime.PricingGeneration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.gens = append(p.gens, gen)
	if p.err != nil {
		return p.err
	}
	if p.delegate {
		return model.PublishOnlyShadowPricingGeneration(gen)
	}
	return nil
}

func (p *pricingCutoverMockPublisher) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func installPricingCutoverApplyTestHooks(t *testing.T) {
	t.Helper()
	oldPublisher := pricingCutoverPublisher
	pricingCutoverPublisher = defaultPricingCutoverPublisher{}
	pricingCutoverBeforePrimaryTxTestHook = nil
	pricingCutoverTxFailureTestHook = nil
	pricingCutoverRecoveryAfterBuildTestHook = nil
	pricingCutoverDirectAfterBuildTestHook = nil
	pricingCutoverPrimaryTxActiveTestHook = nil
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() {
		pricingCutoverPublisher = oldPublisher
		pricingCutoverBeforePrimaryTxTestHook = nil
		pricingCutoverTxFailureTestHook = nil
		pricingCutoverRecoveryAfterBuildTestHook = nil
		pricingCutoverDirectAfterBuildTestHook = nil
		pricingCutoverPrimaryTxActiveTestHook = nil
		pricingruntime.Global.ClearForTest()
	})
}

func preparePricingCutoverApplyPlan(t *testing.T) (*PricingCutoverApplyRequest, *PricingCutoverDryRunPlan, PricingCutoverLogEvidence) {
	t.Helper()
	setupPricingCutoverDryRunTestDB(t)
	installPricingCutoverApplyTestHooks(t)
	require.NoError(t, model.EnsurePricingCutoverApplySchema())
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", "op_cutover_apply").Error)
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{
		SnapshotID: "op_cutover_apply", NormalizedExpression: "cutover-alias",
		MatchKind: model.CatalogAliasMatchExact, CanonicalModelID: "cutover-canonical",
		Source: model.CatalogAliasSourceOfficial,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		SnapshotID: "op_cutover_apply", Provider: "openai", ModelName: "cutover-official-fingerprint",
		InputUSDPerMTokens: 1, OutputUSDPerMTokens: 2, ModelRatio: 1, CompletionRatio: 2,
		Active: true, Lifecycle: model.OfficialPriceLifecycleFresh,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 777, Name: "cutover-fingerprint-channel", Status: common.ChannelStatusAutoDisabled}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "cutover-disabled-route", ChannelId: 777, Enabled: false}).Error)
	ratio := 2.5
	cfg := model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: &ratio}
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		if err := model.UpsertModelPricingOverrideTx(tx, "cutover-canonical", cfg, model.ModelPricingOverrideOriginAdmin); err != nil {
			return err
		}
		return model.UpsertModelPricingOverrideTx(tx, "cutover-alias", cfg, model.ModelPricingOverrideOriginAdmin)
	}))
	require.NoError(t, model.DB.Create(&model.Task{
		TaskID: "cutover-task-1", Platform: "sora", Status: model.TaskStatusInProgress,
		Properties: model.Properties{OriginModelName: "cutover-canonical"},
		PrivateData: model.TaskPrivateData{BillingContext: &model.TaskBillingContext{
			ModelRatio: 2.5, GroupRatio: 1, OriginModelName: "cutover-canonical",
		}},
	}).Error)
	req, evidence := newPricingCutoverDryRunRequest(t)
	planProvider := &pricingCutoverStaticEvidenceProvider{evidence: evidence}
	plan, err := DryRunPricingCutover(context.Background(), req, planProvider)
	require.NoError(t, err)
	require.Equal(t, 1, planProvider.callCount())
	return req, plan, evidence
}

type pricingCutoverSQLWriteSpy struct {
	logger.Interface
	mu         sync.Mutex
	statements []string
}

func (s *pricingCutoverSQLWriteSpy) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	sql, _ := fc()
	upper := strings.ToUpper(strings.TrimSpace(sql))
	for _, prefix := range []string{"INSERT ", "UPDATE ", "DELETE ", "REPLACE ", "CREATE ", "ALTER ", "DROP ", "TRUNCATE "} {
		if strings.HasPrefix(upper, prefix) {
			s.mu.Lock()
			s.statements = append(s.statements, sql)
			s.mu.Unlock()
			break
		}
	}
	s.Interface.Trace(ctx, begin, func() (string, int64) { return sql, 0 }, err)
}

func (s *pricingCutoverSQLWriteSpy) writes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.statements...)
}

func setupPricingCutoverDryRunTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:pricing_cutover_dry_run_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.Exec("PRAGMA busy_timeout = 5000").Error)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	ratio_setting.InitRatioSettings()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMainType, oldLogType)
		ratio_setting.InitRatioSettings()
		_ = sqlDB.Close()
	})

	require.NoError(t, db.AutoMigrate(
		&model.Model{},
		&model.Vendor{},
		&model.Channel{},
		&model.Ability{},
		&model.Option{},
		&model.ModelPricingOverride{},
		&model.OfficialPricingSnapshot{},
		&model.OfficialModelPrice{},
		&model.Task{},
		&model.SystemTaskLock{},
		&model.Log{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
	return db
}

func newPricingCutoverDryRunRequest(t *testing.T) (*PricingCutoverApplyRequest, PricingCutoverLogEvidence) {
	t.Helper()
	manifest, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	require.NoError(t, err)
	require.False(t, manifest.UsageUnknown)
	require.Zero(t, manifest.Counts.Blockers)

	var logCount int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Count(&logCount).Error)
	usageIndex, err := fingerprintLogUsageIndex(model.LOG_DB)
	require.NoError(t, err)
	evidence := PricingCutoverLogEvidence{
		Status:                PricingCutoverLogEvidenceKnown,
		Fingerprint:           manifest.LogDBFingerprint,
		Count:                 logCount,
		Watermark:             "logs:max-id=0",
		QuiescenceMode:        PricingCutoverQuiescenceSamePrimaryFenced,
		UsageIndexFingerprint: usageIndex,
		ActiveWriters:         0,
	}
	req := &PricingCutoverApplyRequest{
		SchemaVersion:                 PricingCutoverApplyRequestSchemaV1,
		Manifest:                      manifest,
		ManifestHash:                  manifest.ManifestHash,
		BackupReference:               "backup/pricing-cutover-001",
		ConfirmationPhrase:            model.PricingCutoverConfirmationPhrase,
		ConfirmationToken:             "confirm-token-001",
		Actor:                         "pricing-operator",
		Reason:                        "validated migration cutover",
		ExpectedPrimaryDBFingerprint:  manifest.SourceDBFingerprint,
		ExpectedLogDBFingerprint:      manifest.LogDBFingerprint,
		ExpectedCounts:                manifest.Counts,
		ExpectedPricingRevision:       manifest.PricingRevision,
		ExpectedActiveSnapshotID:      manifest.OfficialSnapshotID,
		ExpectedModifierPolicyHash:    manifest.ModifierPolicyHash,
		ExpectedModifierPolicyVersion: manifest.ModifierPolicyVersion,
		LogEvidenceExpectation: PricingCutoverLogEvidenceExpectation{
			Status: evidence.Status, Fingerprint: evidence.Fingerprint,
			Count: evidence.Count, Watermark: evidence.Watermark,
			QuiescenceMode: evidence.QuiescenceMode, UsageIndexFingerprint: evidence.UsageIndexFingerprint,
			ActiveWriters: evidence.ActiveWriters,
		},
	}
	rebuildPricingCutoverSelections(t, req)
	require.NoError(t, ValidatePricingCutoverApplyRequest(req))
	return req, evidence
}

func rebuildPricingCutoverSelections(t *testing.T, req *PricingCutoverApplyRequest) {
	t.Helper()
	req.Selections = make([]PricingCutoverCandidateSelection, 0, len(req.Manifest.Candidates))
	for _, candidate := range req.Manifest.Candidates {
		id, err := PricingCutoverCandidateID(candidate)
		require.NoError(t, err)
		req.Selections = append(req.Selections, PricingCutoverCandidateSelection{
			CandidateID: id,
			Action:      candidate.ProposedAction,
		})
	}
}

func rebuildPricingCutoverAuthorities(t *testing.T, manifest *PricingCutoverManifest) {
	t.Helper()
	authorities, err := buildPricingCutoverCanonicalAuthorities(manifest.Candidates)
	require.NoError(t, err)
	manifest.Authorities = authorities
}

func rehashPricingCutoverRequest(t *testing.T, req *PricingCutoverApplyRequest) {
	t.Helper()
	req.Manifest.ManifestHash = ""
	hash, err := hashPricingCutoverManifest(req.Manifest)
	require.NoError(t, err)
	req.Manifest.ManifestHash = hash
	req.ManifestHash = hash
	req.ExpectedPrimaryDBFingerprint = req.Manifest.SourceDBFingerprint
	req.ExpectedLogDBFingerprint = req.Manifest.LogDBFingerprint
	req.ExpectedCounts = req.Manifest.Counts
	req.ExpectedPricingRevision = req.Manifest.PricingRevision
	req.ExpectedActiveSnapshotID = req.Manifest.OfficialSnapshotID
	req.ExpectedModifierPolicyHash = req.Manifest.ModifierPolicyHash
	req.ExpectedModifierPolicyVersion = req.Manifest.ModifierPolicyVersion
	req.LogEvidenceExpectation.Fingerprint = req.Manifest.LogDBFingerprint
	rebuildPricingCutoverSelections(t, req)
}

func clonePricingCutoverRequest(t *testing.T, req *PricingCutoverApplyRequest) *PricingCutoverApplyRequest {
	t.Helper()
	payload, err := marshalStableJSON(req)
	require.NoError(t, err)
	var clone PricingCutoverApplyRequest
	require.NoError(t, common.Unmarshal(payload, &clone))
	return &clone
}

func installPricingCutoverWriteSpy(t *testing.T, db *gorm.DB) *pricingCutoverSQLWriteSpy {
	t.Helper()
	spy := &pricingCutoverSQLWriteSpy{Interface: logger.Default.LogMode(logger.Silent)}
	spied := db.Session(&gorm.Session{Logger: spy})
	model.DB, model.LOG_DB = spied, spied
	return spy
}

func TestDryRunPricingCutoverDeterministicAndZeroWrite(t *testing.T) {
	db := setupPricingCutoverDryRunTestDB(t)
	req, evidence := newPricingCutoverDryRunRequest(t)

	for _, applyModel := range model.PricingCutoverApplyModels() {
		assert.False(t, db.Migrator().HasTable(applyModel), "dry-run fixture must begin without apply schema")
	}
	before := snapshotRelevantTableCounts(t)
	spy := installPricingCutoverWriteSpy(t, db)
	provider := &pricingCutoverStaticEvidenceProvider{evidence: evidence}

	plan1, err := DryRunPricingCutover(context.Background(), req, provider)
	require.NoError(t, err)
	plan2, err := DryRunPricingCutover(context.Background(), req, provider)
	require.NoError(t, err)

	assert.Equal(t, 2, provider.callCount(), "each dry-run must sample evidence exactly once")
	assert.Equal(t, plan1, plan2)
	assert.Equal(t, req.ManifestHash, plan1.ManifestHash)
	assert.NotEmpty(t, plan1.SelectionHash)
	assert.NotEmpty(t, plan1.PlanHash)
	assert.NotEmpty(t, plan1.EvidenceHash)
	assert.Len(t, plan1.Actions, len(req.Manifest.Authorities))
	assert.True(t, plan1.RequiresFinalStateRecheck)
	assert.True(t, plan1.RequiresFinalLogEvidenceRecheck)
	for _, gate := range plan1.Gates {
		assert.True(t, gate.Passed, gate.Name)
	}
	assert.Empty(t, spy.writes(), "dry-run executed SQL writes")
	assert.Equal(t, before, snapshotRelevantTableCounts(t))
	for _, applyModel := range model.PricingCutoverApplyModels() {
		assert.False(t, model.DB.Migrator().HasTable(applyModel), "dry-run must not create apply schema")
	}
}

func TestDryRunPricingCutoverImplicit37_5CurrentState(t *testing.T) {
	db := setupPricingCutoverDryRunTestDB(t)
	require.NoError(t, db.Create(&model.Channel{
		Id: 902, Name: "implicit-dry-run", Type: 1, Status: common.ChannelStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group: "default", Model: "implicit-dry-run-model", ChannelId: 902, Enabled: true,
	}).Error)
	req, evidence := newPricingCutoverDryRunRequest(t)

	var implicitCandidates []PricingCutoverCandidate
	for _, candidate := range req.Manifest.Candidates {
		if candidate.Source == CutoverSourceImplicit37_5 {
			implicitCandidates = append(implicitCandidates, candidate)
		}
	}
	require.Len(t, implicitCandidates, 1)
	candidate := implicitCandidates[0]
	require.Equal(t, "implicit-dry-run-model", candidate.ModelName)
	require.NotNil(t, candidate.CompleteConfig)
	require.NoError(t, model.ValidateCompleteModelPricingConfig(*candidate.CompleteConfig))
	require.Equal(t, CutoverActionMaterializeLocal, candidate.ProposedAction)
	expectedConfigHash, err := model.ModelPricingConfigHash(*candidate.CompleteConfig)
	require.NoError(t, err)
	require.Equal(t, expectedConfigHash, candidate.ConfigHash)

	var authority *PricingCutoverCanonicalAuthority
	for i := range req.Manifest.Authorities {
		if req.Manifest.Authorities[i].CanonicalTarget == candidate.CanonicalTarget {
			authority = &req.Manifest.Authorities[i]
			break
		}
	}
	require.NotNil(t, authority)
	candidateID, err := PricingCutoverCandidateID(candidate)
	require.NoError(t, err)
	require.Equal(t, candidateID, authority.WinnerCandidateID)
	require.Equal(t, CutoverSourceImplicit37_5, authority.WinnerSource)
	require.Equal(t, candidate.ConfigHash, authority.WinnerConfigHash)
	require.Len(t, authority.Provenance, 1)
	require.Equal(t, PricingCutoverAuthorityProvenance{
		CandidateID: candidateID, Source: CutoverSourceImplicit37_5,
		ModelName: candidate.ModelName, ConfigHash: candidate.ConfigHash,
	}, authority.Provenance[0])

	before := snapshotRelevantTableCounts(t)
	spy := installPricingCutoverWriteSpy(t, db)
	plan, err := DryRunPricingCutover(context.Background(), req, &pricingCutoverStaticEvidenceProvider{evidence: evidence})
	require.NoError(t, err)

	var implicitActions []PricingCutoverPlannedAction
	for _, action := range plan.Actions {
		if action.Source == CutoverSourceImplicit37_5 {
			implicitActions = append(implicitActions, action)
		}
	}
	require.Len(t, implicitActions, 1)
	action := implicitActions[0]
	require.Equal(t, CutoverActionMaterializeLocal, action.Action)
	require.Equal(t, candidate.ModelName, action.ModelName)
	require.Equal(t, candidate.CanonicalTarget, action.CanonicalTarget)
	require.Equal(t, candidate.CompleteConfig, action.CompleteConfig)
	require.Equal(t, candidate.ConfigHash, action.ConfigHash)

	type expectedConfigHashState struct {
		Config     model.ModelPricingConfig `json:"config"`
		ConfigHash string                   `json:"config_hash"`
	}
	type expectedSourceRow struct {
		CandidateID    string `json:"candidate_id"`
		Source         string `json:"source"`
		ModelName      string `json:"model_name"`
		SourceRecordID string `json:"source_record_id,omitempty"`
		ContentHash    string `json:"content_hash"`
	}
	contentHash, err := hashPricingCutoverContent(expectedConfigHashState{
		Config: *candidate.CompleteConfig, ConfigHash: candidate.ConfigHash,
	})
	require.NoError(t, err)
	expectedCurrentHash, err := hashPricingCutoverContent(struct {
		Canonical string              `json:"canonical"`
		Rows      []expectedSourceRow `json:"rows"`
	}{candidate.CanonicalTarget, []expectedSourceRow{{
		CandidateID: candidateID, Source: CutoverSourceImplicit37_5,
		ModelName: candidate.ModelName, ContentHash: contentHash,
	}}})
	require.NoError(t, err)
	require.Equal(t, expectedCurrentHash, action.ExpectedCurrentConfigHash)
	currentHashAgain, err := hashCurrentCanonicalConfigStateTx(model.DB, authority.CanonicalTarget, authority.Provenance)
	require.NoError(t, err)
	require.Equal(t, expectedCurrentHash, currentHashAgain)

	oldRatios := ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatios)) })
	ratios := ratio_setting.GetModelRatioCopy()
	ratios[candidate.ModelName] = *candidate.CompleteConfig.Ratio + 1
	ratioJSON, err := common.Marshal(ratios)
	require.NoError(t, err)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(string(ratioJSON)))
	driftedHash, err := hashCurrentCanonicalConfigStateTx(model.DB, authority.CanonicalTarget, authority.Provenance)
	require.NoError(t, err)
	require.NotEqual(t, action.ExpectedCurrentConfigHash, driftedHash)
	err = validatePricingCutoverActionStateTx(model.DB, req, plan)
	require.ErrorIs(t, err, model.ErrPricingCutoverManifestDrift)

	assert.Empty(t, spy.writes(), "implicit dry-run/current-state validation executed SQL writes")
	assert.Equal(t, before, snapshotRelevantTableCounts(t))
}

func TestLookupPricingCutoverIdempotentResultUsesDryRunSourceSelectionIdentity(t *testing.T) {
	db := setupPricingCutoverDryRunTestDB(t)
	require.NoError(t, model.EnsurePricingCutoverApplySchema())
	base, evidence := newPricingCutoverDryRunRequest(t)

	oldModelPrices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldModelPrices)) })
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"source-resolution-model":9}`))
	ratio := 2.0
	pricingConfig, err := common.Marshal(model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: &ratio})
	require.NoError(t, err)
	require.NoError(t, db.Create(&model.Model{
		ModelName: "source-resolution-model", PricingConfig: string(pricingConfig), Status: 0,
	}).Error)

	manifest, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	require.NoError(t, err)
	req := clonePricingCutoverRequest(t, base)
	req.Manifest = manifest
	rehashPricingCutoverRequest(t, req)

	var conflict *PricingCutoverCanonicalAuthority
	for i := range req.Manifest.Authorities {
		authority := &req.Manifest.Authorities[i]
		if authority.CanonicalTarget == "source-resolution-model" {
			conflict = authority
			break
		}
	}
	require.NotNil(t, conflict)
	require.True(t, conflict.RequiresExplicitSourceWinner)
	require.GreaterOrEqual(t, len(conflict.Provenance), 2)
	req.SourceConflictResolutions = []PricingCutoverSourceConflictResolution{{
		CanonicalTarget: conflict.CanonicalTarget, WinnerCandidateID: conflict.Provenance[0].CandidateID,
		Reason: "  reviewed source evidence  ",
	}}
	require.NoError(t, ValidatePricingCutoverApplyRequest(req))

	plan, err := DryRunPricingCutover(context.Background(), req, &pricingCutoverStaticEvidenceProvider{evidence: evidence})
	require.NoError(t, err)
	require.NotEmpty(t, plan.SelectionHash)

	none, err := LookupPricingCutoverIdempotentResult(req, plan.PlanHash)
	require.NoError(t, err)
	assert.Nil(t, none)

	storedEvidence, err := common.Marshal(pricingCutoverStoredEvidence{PlanHash: plan.PlanHash})
	require.NoError(t, err)
	applied := &model.AppliedPricingManifest{
		ManifestHash: req.ManifestHash, SchemaVersion: plan.SchemaVersion,
		BackupReference: req.BackupReference, SelectionHash: plan.SelectionHash,
		Status: model.AppliedPricingManifestStatusSucceeded, EvidenceJSON: string(storedEvidence),
		CommittedPricingRevision: 27,
	}
	require.NoError(t, model.DB.Create(applied).Error)

	trimmedReason := clonePricingCutoverRequest(t, req)
	trimmedReason.SourceConflictResolutions[0].Reason = "reviewed source evidence"
	repeat, err := LookupPricingCutoverIdempotentResult(trimmedReason, plan.PlanHash)
	require.NoError(t, err)
	require.NotNil(t, repeat)
	assert.Equal(t, applied.ID, repeat.Applied.ID)
	assert.Equal(t, applied.CommittedPricingRevision, repeat.Applied.CommittedPricingRevision)
	assert.Equal(t, model.AppliedPricingManifestStatusSucceeded, repeat.Applied.Status)
	assert.True(t, repeat.Published)

	differentBinding := clonePricingCutoverRequest(t, req)
	differentBinding.SourceConflictResolutions[0].Reason = "reviewed different source evidence"
	_, err = LookupPricingCutoverIdempotentResult(differentBinding, plan.PlanHash)
	require.ErrorIs(t, err, model.ErrPricingCutoverSelection)
	assert.Contains(t, err.Error(), "different selection")

	_, err = LookupPricingCutoverIdempotentResult(req, strings.Repeat("f", 64))
	require.ErrorIs(t, err, model.ErrPricingCutoverSelection)
	assert.Contains(t, err.Error(), "different approved plan")
}

func TestValidatePricingCutoverApplyRequestMissingGates(t *testing.T) {
	setupPricingCutoverDryRunTestDB(t)
	base, _ := newPricingCutoverDryRunRequest(t)

	tests := []struct {
		name   string
		mutate func(*PricingCutoverApplyRequest)
	}{
		{"schema", func(r *PricingCutoverApplyRequest) { r.SchemaVersion = 0 }},
		{"backup", func(r *PricingCutoverApplyRequest) { r.BackupReference = "" }},
		{"confirmation phrase", func(r *PricingCutoverApplyRequest) { r.ConfirmationPhrase = "confirm" }},
		{"confirmation token", func(r *PricingCutoverApplyRequest) { r.ConfirmationToken = "" }},
		{"actor", func(r *PricingCutoverApplyRequest) { r.Actor = "" }},
		{"reason", func(r *PricingCutoverApplyRequest) { r.Reason = "" }},
		{"selections", func(r *PricingCutoverApplyRequest) { r.Selections = nil }},
		{"evidence status", func(r *PricingCutoverApplyRequest) {
			r.LogEvidenceExpectation.Status = PricingCutoverLogEvidenceUnknown
		}},
		{"evidence watermark", func(r *PricingCutoverApplyRequest) { r.LogEvidenceExpectation.Watermark = "" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := clonePricingCutoverRequest(t, base)
			tc.mutate(req)
			err := ValidatePricingCutoverApplyRequest(req)
			require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
		})
	}

	provider := &pricingCutoverStaticEvidenceProvider{}
	_, err := DryRunPricingCutover(context.Background(), base, nil)
	require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
	assert.Zero(t, provider.callCount())
}

func TestValidatePricingCutoverApplyRequestTamperAndSelectionIdentity(t *testing.T) {
	setupPricingCutoverDryRunTestDB(t)
	base, _ := newPricingCutoverDryRunRequest(t)

	t.Run("manifest tamper", func(t *testing.T) {
		req := clonePricingCutoverRequest(t, base)
		req.Manifest.Candidates[0].Reason += " tampered"
		err := ValidatePricingCutoverApplyRequest(req)
		require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
		assert.Contains(t, err.Error(), "manifest hash mismatch")
	})
	t.Run("unknown selection", func(t *testing.T) {
		req := clonePricingCutoverRequest(t, base)
		req.Selections[0].CandidateID = "pc_" + strings.Repeat("0", 64)
		err := ValidatePricingCutoverApplyRequest(req)
		require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
		assert.Contains(t, err.Error(), "unknown selected")
	})
	t.Run("duplicate selection", func(t *testing.T) {
		req := clonePricingCutoverRequest(t, base)
		require.GreaterOrEqual(t, len(req.Selections), 2)
		req.Selections[1] = req.Selections[0]
		err := ValidatePricingCutoverApplyRequest(req)
		require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
		assert.Contains(t, err.Error(), "duplicate selected")
	})
	t.Run("action tamper with canonical rehash", func(t *testing.T) {
		req := clonePricingCutoverRequest(t, base)
		req.Selections[0].Action = CutoverActionBlock
		err := ValidatePricingCutoverApplyRequest(req)
		require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
		assert.Contains(t, err.Error(), "selected action")
	})
}

func TestValidatePricingCutoverApplyRequestBlockerUnclassifiedAndUsageUnknown(t *testing.T) {
	setupPricingCutoverDryRunTestDB(t)
	base, _ := newPricingCutoverDryRunRequest(t)

	tests := []struct {
		name   string
		mutate func(*PricingCutoverApplyRequest)
	}{
		{"invalid", func(r *PricingCutoverApplyRequest) {
			r.Manifest.Candidates[0].Source = CutoverSourceInvalidConfig
			r.Manifest.Candidates[0].Blocker = true
			r.Manifest.Candidates[0].ProposedAction = CutoverActionBlock
		}},
		{"unclassified", func(r *PricingCutoverApplyRequest) {
			r.Manifest.Candidates[0].Source = CutoverSourceUnclassified
			r.Manifest.Candidates[0].Blocker = true
			r.Manifest.Candidates[0].ProposedAction = CutoverActionBlock
		}},
		{"usage unknown", func(r *PricingCutoverApplyRequest) {
			r.Manifest.UsageUnknown = true
			r.Manifest.BlocksDestructive = true
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := clonePricingCutoverRequest(t, base)
			tc.mutate(req)
			// Internal counts/blockers are intentionally rebuilt so the specific gate is reached.
			rebuildPricingCutoverManifestCounts(req.Manifest)
			rehashPricingCutoverRequest(t, req)
			err := ValidatePricingCutoverApplyRequest(req)
			require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
		})
	}
}

func rebuildPricingCutoverManifestCounts(manifest *PricingCutoverManifest) {
	manifest.Blockers = make([]PricingCutoverCandidate, 0)
	manifest.Counts.Candidates = len(manifest.Candidates)
	manifest.Counts.Blockers = 0
	manifest.Counts.LocalOverrides = 0
	manifest.Counts.AliasConflicts = 0
	manifest.Counts.OfficialFresh = 0
	manifest.Counts.OfficialStale = 0
	manifest.Counts.FallbackOnlyRoutable = 0
	manifest.Counts.Implicit37_5 = 0
	manifest.Counts.TaskPricePatch = 0
	manifest.Counts.TaskPerCall = 0
	manifest.Counts.LegacyOption = 0
	manifest.Counts.ModelsPricingConfig = 0
	manifest.Counts.UnfinishedTasks = 0
	manifest.Counts.UnclassifiedRoutable = 0
	manifest.Counts.SourceConflicts = 0
	manifest.Counts.ChannelImport = 0
	exactUnpriced := map[string]struct{}{}
	for _, candidate := range manifest.Candidates {
		if candidate.Blocker {
			manifest.Counts.Blockers++
			manifest.Blockers = append(manifest.Blockers, candidate)
		}
		if candidate.Routable && candidate.Source == CutoverSourceImplicit37_5 {
			exactUnpriced[candidate.ModelName] = struct{}{}
		}
		switch candidate.Source {
		case CutoverSourceLocalOverride:
			manifest.Counts.LocalOverrides++
		case CutoverSourceAliasConflict:
			manifest.Counts.AliasConflicts++
		case CutoverSourceOfficialFresh:
			manifest.Counts.OfficialFresh++
		case CutoverSourceOfficialStale:
			manifest.Counts.OfficialStale++
		case CutoverSourceFallbackOnly:
			manifest.Counts.FallbackOnlyRoutable++
		case CutoverSourceImplicit37_5:
			manifest.Counts.Implicit37_5++
		case CutoverSourceTaskPricePatch:
			manifest.Counts.TaskPricePatch++
		case CutoverSourceTaskPerCall:
			manifest.Counts.TaskPerCall++
		case CutoverSourceLegacyOption:
			manifest.Counts.LegacyOption++
		case CutoverSourceModelsPricingConfig:
			manifest.Counts.ModelsPricingConfig++
		case CutoverSourceChannelImport:
			manifest.Counts.ChannelImport++
		case CutoverSourceUnfinishedTask:
			manifest.Counts.UnfinishedTasks++
		case CutoverSourceUnclassified:
			manifest.Counts.UnclassifiedRoutable++
		}
	}
	for _, authority := range manifest.Authorities {
		if authority.RequiresExplicitSourceWinner {
			manifest.Counts.SourceConflicts++
		}
	}
	manifest.Counts.ExactUnpriced = len(exactUnpriced)
	manifest.Counts.RoutableClassified = manifest.Counts.Routable - manifest.Counts.UnclassifiedRoutable
}

func TestValidatePricingCutoverAliasRules(t *testing.T) {
	setupPricingCutoverDryRunTestDB(t)
	base, _ := newPricingCutoverDryRunRequest(t)
	require.GreaterOrEqual(t, len(base.Manifest.Candidates), 2)

	makeAliasRequest := func(t *testing.T, unequal bool) *PricingCutoverApplyRequest {
		req := clonePricingCutoverRequest(t, base)
		for i := range req.Manifest.Candidates {
			if req.Manifest.Candidates[i].CompleteConfig != nil {
				req.Manifest.Candidates[0], req.Manifest.Candidates[i] = req.Manifest.Candidates[i], req.Manifest.Candidates[0]
				break
			}
		}
		aliasCfg := req.Manifest.Candidates[0].CompleteConfig
		require.NotNil(t, aliasCfg)
		canonicalCfg := *aliasCfg
		if canonicalCfg.Price != nil {
			v := *canonicalCfg.Price + 1
			canonicalCfg.Price = &v
		} else if canonicalCfg.Ratio != nil {
			v := *canonicalCfg.Ratio + 1
			canonicalCfg.Ratio = &v
		}
		canonicalHash, err := model.ModelPricingConfigHash(canonicalCfg)
		require.NoError(t, err)

		alias := req.Manifest.Candidates[0]
		alias.Source = CutoverSourceAliasConflict
		alias.ModelName = "priced-alias"
		alias.CanonicalTarget = "priced-canonical"
		alias.Conflict = true
		alias.Routable = false
		if unequal {
			alias.Blocker = true
			alias.ProposedAction = CutoverActionResolveConflict
			alias.Reason = "alias_and_canonical_local_prices_differ"
		} else {
			alias.Blocker = false
			alias.ProposedAction = CutoverActionCollapseAlias
			alias.Reason = "alias_local_price_equals_canonical"
		}
		canonical := req.Manifest.Candidates[1]
		canonical.Source = CutoverSourceLocalOverride
		canonical.ModelName = "priced-canonical"
		canonical.CanonicalTarget = "priced-canonical"
		canonical.CompleteConfig = &canonicalCfg
		canonical.ConfigHash = canonicalHash
		canonical.HasExactPrice = true
		canonical.Blocker = false
		canonical.Conflict = false
		canonical.ProposedAction = CutoverActionMaterializeLocal
		canonical.Reason = "origin=admin"
		req.Manifest.Candidates[0], req.Manifest.Candidates[1] = alias, canonical
		rebuildPricingCutoverAuthorities(t, req.Manifest)
		rebuildPricingCutoverManifestCounts(req.Manifest)
		rehashPricingCutoverRequest(t, req)
		return req
	}

	t.Run("unequal requires explicit winner", func(t *testing.T) {
		req := makeAliasRequest(t, true)
		err := ValidatePricingCutoverApplyRequest(req)
		require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
		assert.Contains(t, err.Error(), "requires explicit resolution")

		aliasID, idErr := PricingCutoverCandidateID(req.Manifest.Candidates[0])
		require.NoError(t, idErr)
		req.AliasConflictResolutions = []PricingCutoverAliasConflictResolution{{
			CandidateID: aliasID, WinnerModelName: "priced-canonical", Reason: "operator reviewed both prices",
		}}
		require.NoError(t, ValidatePricingCutoverApplyRequest(req))
	})

	t.Run("equal collapse is deterministic", func(t *testing.T) {
		req := makeAliasRequest(t, false)
		// Make canonical content exactly equal to the alias content.
		req.Manifest.Candidates[1].CompleteConfig = req.Manifest.Candidates[0].CompleteConfig
		req.Manifest.Candidates[1].ConfigHash = req.Manifest.Candidates[0].ConfigHash
		rebuildPricingCutoverAuthorities(t, req.Manifest)
		rebuildPricingCutoverManifestCounts(req.Manifest)
		rehashPricingCutoverRequest(t, req)
		require.NoError(t, ValidatePricingCutoverApplyRequest(req))

		aliasID, idErr := PricingCutoverCandidateID(req.Manifest.Candidates[0])
		require.NoError(t, idErr)
		req.AliasConflictResolutions = []PricingCutoverAliasConflictResolution{{
			CandidateID: aliasID, WinnerModelName: "priced-alias", Reason: "attempt override deterministic collapse",
		}}
		err := ValidatePricingCutoverApplyRequest(req)
		require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
	})
}

func TestDryRunPricingCutoverStateDriftFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T)
		want   string
	}{
		{"revision", func(t *testing.T) {
			require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).Where("id = ?", model.PricingRuntimeStateSingletonID).Update("revision", gorm.Expr("revision + 1")).Error)
		}, "pricing revision"},
		{"active snapshot", func(t *testing.T) {
			require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).Where("id = ?", model.PricingRuntimeStateSingletonID).Update("active_official_snapshot_id", "op_drift").Error)
		}, "active snapshot"},
		{"inventory count", func(t *testing.T) {
			require.NoError(t, model.DB.Create(&model.Channel{Id: 901, Name: "drift", Type: 1, Status: common.ChannelStatusEnabled}).Error)
			require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "drift-unpriced", ChannelId: 901, Enabled: true}).Error)
		}, "inventory counts"},
		{"primary fingerprint", func(t *testing.T) {
			require.NoError(t, model.DB.Create(&model.Model{ModelName: "fingerprint-only", Status: 0}).Error)
			// Baseline includes this row; the test wrapper replaces this mutation below.
		}, "primary fingerprint"},
		{"policy", func(t *testing.T) {
			require.NoError(t, model.DB.Model(&model.BillingModifierPolicy{}).Where("policy_key = ?", model.BillingModifierPolicyKeyDefault).Updates(map[string]any{"policy_hash": strings.Repeat("a", 64), "version": gorm.Expr("version + 1")}).Error)
		}, "policy identity"},
		{"log", func(t *testing.T) {
			require.NoError(t, model.LOG_DB.Create(&model.Log{ModelName: "log-drift"}).Error)
		}, "LOG_DB fingerprint"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setupPricingCutoverDryRunTestDB(t)
			if tc.name == "primary fingerprint" {
				require.NoError(t, model.DB.Create(&model.Model{ModelName: "fingerprint-only", Status: 0}).Error)
			}
			req, evidence := newPricingCutoverDryRunRequest(t)
			if tc.name == "primary fingerprint" {
				require.NoError(t, model.DB.Model(&model.Model{}).Where("model_name = ?", "fingerprint-only").Update("status", 2).Error)
			} else {
				tc.mutate(t)
			}
			provider := &pricingCutoverStaticEvidenceProvider{evidence: evidence}
			_, err := DryRunPricingCutover(context.Background(), req, provider)
			require.ErrorIs(t, err, ErrPricingCutoverDryRunDrift)
			assert.Contains(t, err.Error(), tc.want)
			assert.Zero(t, provider.callCount(), "state drift must fail before separate evidence sampling")
		})
	}
}

func TestDryRunPricingCutoverLogEvidenceFailClosedAndRedacted(t *testing.T) {
	setupPricingCutoverDryRunTestDB(t)
	req, evidence := newPricingCutoverDryRunRequest(t)

	t.Run("unknown", func(t *testing.T) {
		provider := &pricingCutoverStaticEvidenceProvider{evidence: PricingCutoverLogEvidence{Status: PricingCutoverLogEvidenceUnknown}}
		_, err := DryRunPricingCutover(context.Background(), req, provider)
		require.ErrorIs(t, err, ErrPricingCutoverLogEvidence)
		assert.Equal(t, 1, provider.callCount())
	})
	t.Run("drift", func(t *testing.T) {
		drifted := evidence
		drifted.Count++
		provider := &pricingCutoverStaticEvidenceProvider{evidence: drifted}
		_, err := DryRunPricingCutover(context.Background(), req, provider)
		require.ErrorIs(t, err, ErrPricingCutoverLogEvidence)
		assert.Equal(t, 1, provider.callCount())
	})
	t.Run("provider error redacted", func(t *testing.T) {
		provider := &pricingCutoverStaticEvidenceProvider{err: errors.New("postgres://admin:secret@example/logdb")}
		_, err := DryRunPricingCutover(context.Background(), req, provider)
		require.ErrorIs(t, err, ErrPricingCutoverLogEvidence)
		assert.NotContains(t, err.Error(), "secret")
		assert.Equal(t, 1, provider.callCount())
	})
}

func TestValidatePricingCutoverCompleteConfigExplicitZeroVersusMissing(t *testing.T) {
	setupPricingCutoverDryRunTestDB(t)
	base, _ := newPricingCutoverDryRunRequest(t)
	req := clonePricingCutoverRequest(t, base)

	zero := 0.0
	completeZero := model.ModelPricingConfig{
		SchemaVersion: model.ModelPricingConfigSchemaV1,
		Mode:          model.ModelPricingModePerRequest,
		Price:         &zero,
	}
	hash, err := model.ModelPricingConfigHash(completeZero)
	require.NoError(t, err)
	candidate := &req.Manifest.Candidates[0]
	candidate.Source = CutoverSourceLocalOverride
	candidate.ModelName = "explicit-free-model"
	candidate.CanonicalTarget = "explicit-free-model"
	candidate.CompleteConfig = &completeZero
	candidate.ConfigHash = hash
	candidate.HasExactPrice = true
	candidate.Blocker = false
	candidate.Conflict = false
	candidate.ProposedAction = CutoverActionMaterializeLocal
	candidate.Reason = "origin=admin_free"
	rebuildPricingCutoverAuthorities(t, req.Manifest)
	rebuildPricingCutoverManifestCounts(req.Manifest)
	rehashPricingCutoverRequest(t, req)
	require.NoError(t, ValidatePricingCutoverApplyRequest(req), "explicit zero is a complete local price")

	missing := completeZero
	missing.Price = nil
	missingHash, hashErr := model.ModelPricingConfigHash(missing)
	require.NoError(t, hashErr)
	candidate = &req.Manifest.Candidates[0]
	candidate.CompleteConfig = &missing
	candidate.ConfigHash = missingHash
	rebuildPricingCutoverAuthorities(t, req.Manifest)
	rebuildPricingCutoverManifestCounts(req.Manifest)
	rehashPricingCutoverRequest(t, req)
	err = ValidatePricingCutoverApplyRequest(req)
	require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
	assert.Contains(t, err.Error(), "complete config is invalid")
}

func TestApplyPricingCutoverAtomicExactAndIdempotent(t *testing.T) {
	req, plan, evidence := preparePricingCutoverApplyPlan(t)
	beforeRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	beforeCounts := snapshotRelevantTableCounts(t)
	var txActive atomic.Bool
	pricingCutoverPrimaryTxActiveTestHook = txActive.Store
	provider := &pricingCutoverSequenceEvidenceProvider{
		evidence: []PricingCutoverLogEvidence{evidence, evidence}, txActive: &txActive,
	}

	result, err := ApplyPricingCutover(context.Background(), req, plan, provider)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Published)
	require.False(t, result.PublishPending)
	require.Equal(t, model.AppliedPricingManifestStatusSucceeded, result.Applied.Status)
	assert.Equal(t, 2, provider.callCount(), "Apply must sample initial and final evidence only outside tx")
	assert.Equal(t, beforeRevision+1, result.Applied.CommittedPricingRevision)
	assert.Equal(t, result.Applied.CommittedPricingRevision, pricingruntime.Global.LoadedRevision())

	afterCounts := snapshotRelevantTableCounts(t)
	for _, key := range []string{"official", "abilities", "aliases", "tasks", "options", "logs"} {
		assert.Equal(t, beforeCounts[key], afterCounts[key], key)
	}
	var aliasLocalCount int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Where("model_name = ?", "cutover-alias").Count(&aliasLocalCount).Error)
	assert.Zero(t, aliasLocalCount, "alias-specific current local row must be removed")
	var canonical model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", "cutover-canonical").First(&canonical).Error)
	assert.Equal(t, model.ModelPricingOverrideOriginCutover, canonical.Origin)

	var task model.Task
	require.NoError(t, model.DB.Where("task_id = ?", "cutover-task-1").First(&task).Error)
	require.NotNil(t, task.PrivateData.BillingContext)
	assert.Equal(t, result.Applied.CommittedPricingRevision, task.PrivateData.BillingContext.CapturedPricingRevision)
	assert.Equal(t, "cutover-canonical", task.PrivateData.BillingContext.CanonicalModelID)
	assert.NotEmpty(t, task.PrivateData.BillingContext.CapturedConfigHash)
	assert.Equal(t, "cutover-canonical", task.PrivateData.BillingContext.RequestedModelID)
	assert.Equal(t, "cutover-canonical", task.PrivateData.BillingContext.OriginModelName)
	assert.Equal(t, string(pricingruntime.AuthorityLocal), task.PrivateData.BillingContext.Authority)
	assert.NotEmpty(t, task.PrivateData.BillingContext.ConfigJSON)
	assert.Equal(t, task.PrivateData.BillingContext.ConfigHash, task.PrivateData.BillingContext.CapturedConfigHash)
	assert.Equal(t, model.BillingModifierPolicyKeyDefault, task.PrivateData.BillingContext.PolicyKey)
	assert.NotEmpty(t, task.PrivateData.BillingContext.PolicyJSON)
	assert.Equal(t, task.PrivateData.BillingContext.PolicyHash, task.PrivateData.BillingContext.CapturedPolicyHash)
	assert.Equal(t, result.Applied.CommittedPricingRevision, task.PrivateData.BillingContext.Revision)
	assert.Equal(t, "op_cutover_apply", task.PrivateData.BillingContext.OfficialSnapshotID)
	assert.NotEmpty(t, task.PrivateData.BillingContext.GenerationInputsHash)

	var auditRevisions []int64
	require.NoError(t, model.DB.Model(&model.ModelPricingRevision{}).
		Where("reason = ?", model.ModelPricingRevisionReasonCutover).
		Distinct("pricing_revision").Pluck("pricing_revision", &auditRevisions).Error)
	require.NotEmpty(t, auditRevisions)
	assert.Equal(t, []int64{result.Applied.CommittedPricingRevision}, auditRevisions)

	idempotent, err := ApplyPricingCutover(context.Background(), req, plan, provider)
	require.NoError(t, err)
	require.NotNil(t, idempotent)
	assert.Equal(t, result.Applied.ID, idempotent.Applied.ID)
	assert.Equal(t, 2, provider.callCount(), "idempotent replay must not resample LOG evidence")
	revisionAfterReplay, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, result.Applied.CommittedPricingRevision, revisionAfterReplay)

	differentPlan := *plan
	differentPlan.Gates = append(append([]PricingCutoverDryRunGate(nil), plan.Gates...), PricingCutoverDryRunGate{Name: "additional_review", Passed: true})
	differentPlan.PlanHash = ""
	differentPlan.PlanHash, err = hashPricingCutoverDryRunPlan(&differentPlan)
	require.NoError(t, err)
	_, err = ApplyPricingCutover(context.Background(), req, &differentPlan, provider)
	require.ErrorIs(t, err, model.ErrPricingCutoverSelection)
	differentSelection := *plan
	differentSelection.SelectionHash = strings.Repeat("a", 64)
	differentSelection.PlanHash = ""
	differentSelection.PlanHash, err = hashPricingCutoverDryRunPlan(&differentSelection)
	require.NoError(t, err)
	_, err = ApplyPricingCutover(context.Background(), req, &differentSelection, provider)
	require.ErrorIs(t, err, model.ErrPricingCutoverSelection)
}

func TestApplyPricingCutoverSchemaLeaseAndFinalGates(t *testing.T) {
	t.Run("missing apply schema", func(t *testing.T) {
		setupPricingCutoverDryRunTestDB(t)
		installPricingCutoverApplyTestHooks(t)
		req, evidence := newPricingCutoverDryRunRequest(t)
		plan, err := DryRunPricingCutover(context.Background(), req, &pricingCutoverStaticEvidenceProvider{evidence: evidence})
		require.NoError(t, err)
		_, err = ApplyPricingCutover(context.Background(), req, plan, &pricingCutoverStaticEvidenceProvider{evidence: evidence})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "schema missing")
		for _, applyModel := range model.PricingCutoverApplyModels() {
			assert.False(t, model.DB.Migrator().HasTable(applyModel), "Apply must not AutoMigrate")
		}
	})

	t.Run("lease contention", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		held, err := model.AcquirePricingMaintenanceLease("other-owner", model.PricingMaintenancePurposeCatalogSync, "test contention", 60)
		require.NoError(t, err)
		t.Cleanup(func() { _ = model.ReleasePricingMaintenanceLease(held.Owner, held.LeaseToken) })
		_, err = ApplyPricingCutover(context.Background(), req, plan, &pricingCutoverStaticEvidenceProvider{evidence: evidence})
		require.ErrorIs(t, err, model.ErrPricingMaintenanceLeaseHeld)
	})

	t.Run("lease expires before tx", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		beforeRevision, err := model.GetPricingRuntimeRevision()
		require.NoError(t, err)
		pricingCutoverBeforePrimaryTxTestHook = func() {
			require.NoError(t, model.DB.Model(&model.PricingMaintenanceLease{}).
				Where("id = ?", model.PricingMaintenanceLeaseSingletonID).Update("locked_until", int64(0)).Error)
		}
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		_, err = ApplyPricingCutover(context.Background(), req, plan, provider)
		require.ErrorIs(t, err, model.ErrPricingMaintenanceLeaseTokenMismatch)
		afterRevision, revErr := model.GetPricingRuntimeRevision()
		require.NoError(t, revErr)
		assert.Equal(t, beforeRevision, afterRevision)
	})

	t.Run("initial LOG failure", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		provider := &pricingCutoverSequenceEvidenceProvider{
			evidence: []PricingCutoverLogEvidence{evidence}, errors: []error{errors.New("log backend unavailable")},
		}
		_, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.ErrorIs(t, err, ErrPricingCutoverLogEvidence)
		assert.Equal(t, 1, provider.callCount())
	})

	t.Run("final LOG drift", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		drifted := evidence
		drifted.Watermark = "logs:max-id=changed"
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, drifted}}
		_, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.ErrorIs(t, err, ErrPricingCutoverLogEvidence)
		assert.Equal(t, 2, provider.callCount())
	})
}

func TestApplyPricingCutoverPrimaryTransactionDriftFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(t *testing.T)
	}{
		{
			name: "revision",
			mutate: func(t *testing.T) {
				require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
					Where("id = ?", model.PricingRuntimeStateSingletonID).
					Update("revision", gorm.Expr("revision + 1")).Error)
			},
		},
		{
			name: "candidate count",
			mutate: func(t *testing.T) {
				require.NoError(t, model.DB.Create(&model.Model{ModelName: "cutover-drift-count", Status: 1}).Error)
			},
		},
		{
			name: "alias hash",
			mutate: func(t *testing.T) {
				require.NoError(t, model.DB.Model(&model.CatalogModelAlias{}).
					Where("snapshot_id = ? AND normalized_expression = ?", "op_cutover_apply", "cutover-alias").
					Update("canonical_model_id", "cutover-drifted-canonical").Error)
			},
		},
		{
			name: "current candidate hash",
			mutate: func(t *testing.T) {
				require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).
					Where("model_name = ?", "cutover-canonical").
					Update("config_hash", strings.Repeat("b", 64)).Error)
			},
		},
		{
			name: "task pricing capture hash",
			mutate: func(t *testing.T) {
				var task model.Task
				require.NoError(t, model.DB.Where("task_id = ?", "cutover-task-1").First(&task).Error)
				task.PrivateData.BillingContext.ModelRatio = 3.5
				require.NoError(t, model.DB.Model(&task).Update("private_data", task.PrivateData).Error)
			},
		},
		{
			name: "official cache price",
			mutate: func(t *testing.T) {
				require.NoError(t, model.DB.Model(&model.OfficialModelPrice{}).
					Where("snapshot_id = ? AND model_name = ?", "op_cutover_apply", "cutover-official-fingerprint").
					Update("cache_read_usd_per_m_tokens", 0.25).Error)
			},
		},
		{
			name: "policy JSON",
			mutate: func(t *testing.T) {
				require.NoError(t, model.DB.Model(&model.BillingModifierPolicy{}).
					Where("policy_key = ?", model.BillingModifierPolicyKeyDefault).
					Update("policy_json", `{"changed":true}`).Error)
			},
		},
		{
			name: "task PrivateData clear including BillingContext nil",
			mutate: func(t *testing.T) {
				var task model.Task
				require.NoError(t, model.DB.Where("task_id = ?", "cutover-task-1").First(&task).Error)
				require.NoError(t, model.DB.Model(&task).Update("private_data", model.TaskPrivateData{}).Error)
			},
		},
		{
			name: "channel status",
			mutate: func(t *testing.T) {
				require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 777).
					Update("status", common.ChannelStatusManuallyDisabled).Error)
			},
		},
		{
			name: "alias precedence",
			mutate: func(t *testing.T) {
				require.NoError(t, model.DB.Model(&model.CatalogModelAlias{}).
					Where("snapshot_id = ? AND normalized_expression = ?", "op_cutover_apply", "cutover-alias").
					Update("precedence", 99).Error)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, plan, evidence := preparePricingCutoverApplyPlan(t)
			pricingCutoverBeforePrimaryTxTestHook = func() { tc.mutate(t) }
			provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
			_, err := ApplyPricingCutover(context.Background(), req, plan, provider)
			require.ErrorIs(t, err, model.ErrPricingCutoverManifestDrift)
			assert.Equal(t, 2, provider.callCount())
			_, err = model.GetAppliedPricingManifestByHash(req.ManifestHash)
			require.ErrorIs(t, err, model.ErrPricingCutoverNotFound)
		})
	}
}

func TestApplyPricingCutoverFailureHasZeroPartialWritesAndPreparedIsNotSuccess(t *testing.T) {
	t.Run("transaction failure rolls back everything", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		beforeRevision, err := model.GetPricingRuntimeRevision()
		require.NoError(t, err)
		beforeCounts := snapshotRelevantTableCounts(t)
		var beforeOverrides []model.ModelPricingOverride
		require.NoError(t, model.DB.Order("id ASC").Find(&beforeOverrides).Error)
		pricingCutoverTxFailureTestHook = func(index int) error {
			if index == 0 {
				return errors.New("injected primary failure")
			}
			return nil
		}
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		_, err = ApplyPricingCutover(context.Background(), req, plan, provider)
		require.ErrorContains(t, err, "injected primary failure")
		afterRevision, revErr := model.GetPricingRuntimeRevision()
		require.NoError(t, revErr)
		assert.Equal(t, beforeRevision, afterRevision)
		assert.Equal(t, beforeCounts, snapshotRelevantTableCounts(t))
		var afterOverrides []model.ModelPricingOverride
		require.NoError(t, model.DB.Order("id ASC").Find(&afterOverrides).Error)
		assert.Equal(t, beforeOverrides, afterOverrides)
		_, err = model.GetAppliedPricingManifestByHash(req.ManifestHash)
		require.ErrorIs(t, err, model.ErrPricingCutoverNotFound)
	})

	t.Run("prepared record never reports success", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		stored, err := common.Marshal(pricingCutoverStoredEvidence{PlanHash: plan.PlanHash})
		require.NoError(t, err)
		require.NoError(t, model.DB.Create(&model.AppliedPricingManifest{
			ManifestHash: req.ManifestHash, SchemaVersion: plan.SchemaVersion,
			BackupReference: req.BackupReference, SelectionHash: plan.SelectionHash,
			Status: model.AppliedPricingManifestStatusPrepared, EvidenceJSON: string(stored),
		}).Error)
		_, err = ApplyPricingCutover(context.Background(), req, plan, &pricingCutoverStaticEvidenceProvider{evidence: evidence})
		require.ErrorIs(t, err, model.ErrPricingCutoverIdempotent)
	})
}

func TestApplyPricingCutoverPublishPendingRecoveryAndSupersession(t *testing.T) {
	t.Run("publish failure recovers without reapply", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		publisher := &pricingCutoverMockPublisher{err: errors.New("injected publish failure")}
		pricingCutoverPublisher = publisher
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		beforeLoaded := pricingruntime.Global.Load()
		result, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.ErrorIs(t, err, ErrPricingCutoverPublishPending)
		require.NotNil(t, result)
		assert.True(t, result.PublishPending)
		assert.Equal(t, model.AppliedPricingManifestStatusCommittedPublishPending, result.Applied.Status)
		assert.Equal(t, beforeLoaded, pricingruntime.Global.Load(), "publisher failure must preserve memory generation")
		committedRevision := result.Applied.CommittedPricingRevision
		publisher.err = nil
		publisher.delegate = true
		recovered, err := RecoverPendingPricingCutovers(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, recovered)
		assert.Equal(t, 2, publisher.callCount())
		assert.Equal(t, committedRevision, pricingruntime.Global.LoadedRevision())
		afterRevision, revErr := model.GetPricingRuntimeRevision()
		require.NoError(t, revErr)
		assert.Equal(t, committedRevision, afterRevision)
		stored, err := model.GetAppliedPricingManifestByHash(req.ManifestHash)
		require.NoError(t, err)
		assert.Equal(t, model.AppliedPricingManifestStatusSucceeded, stored.Status)
		assert.Equal(t, 2, provider.callCount(), "recovery must not sample LOG evidence")
	})

	t.Run("superseded pending is terminal", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		publisher := &pricingCutoverMockPublisher{err: errors.New("publish pending")}
		pricingCutoverPublisher = publisher
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		result, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.ErrorIs(t, err, ErrPricingCutoverPublishPending)
		require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
			_, bumpErr := model.BumpPricingRuntimeRevisionTx(tx)
			return bumpErr
		}))
		publisher.err = nil
		recovered, err := RecoverPendingPricingCutovers(context.Background())
		require.NoError(t, err)
		assert.Zero(t, recovered)
		stored, err := model.GetAppliedPricingManifestByHash(req.ManifestHash)
		require.NoError(t, err)
		assert.Equal(t, model.AppliedPricingManifestStatusSuperseded, stored.Status)
		assert.Equal(t, 1, publisher.callCount(), "superseded recovery must not publish stale generation")
		activeRevision, revErr := model.GetPricingRuntimeRevision()
		require.NoError(t, revErr)
		assert.Greater(t, activeRevision, result.Applied.CommittedPricingRevision)
	})
}

func TestRollbackPricingCutoverExactRestoreIdempotentAndRecoverable(t *testing.T) {
	t.Run("exact restore and repeat idempotency", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		var beforeOverrides []model.ModelPricingOverride
		var beforePolicies []model.BillingModifierPolicy
		require.NoError(t, model.DB.Order("id ASC").Find(&beforeOverrides).Error)
		require.NoError(t, model.DB.Order("id ASC").Find(&beforePolicies).Error)
		var beforeTask model.Task
		require.NoError(t, model.DB.Where("task_id = ?", "cutover-task-1").First(&beforeTask).Error)
		beforePrivate, err := common.Marshal(beforeTask.PrivateData)
		require.NoError(t, err)
		applyProvider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		applied, err := ApplyPricingCutover(context.Background(), req, plan, applyProvider)
		require.NoError(t, err)
		rollbackProvider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		rollbackReq := PricingCutoverRollbackRequest{
			ManifestHash: req.ManifestHash, SelectionHash: plan.SelectionHash, BackupReference: req.BackupReference,
			ConfirmationPhrase: model.PricingCutoverConfirmationPhrase, ConfirmationToken: "rollback-confirm-token",
			Actor: "rollback-operator", Reason: "validated exact restore",
			ExpectedCurrentRevision: applied.Applied.CommittedPricingRevision,
			LogEvidenceExpectation:  req.LogEvidenceExpectation,
		}
		rolledBack, err := RollbackPricingCutover(context.Background(), rollbackReq, rollbackProvider)
		require.NoError(t, err)
		require.True(t, rolledBack.Published)
		require.True(t, rolledBack.RolledBack)
		assert.Greater(t, rolledBack.Applied.CommittedPricingRevision, applied.Applied.CommittedPricingRevision)
		assert.Equal(t, model.AppliedPricingManifestStatusRolledBack, rolledBack.Applied.Status)
		var storedEvidence pricingCutoverStoredEvidence
		require.NoError(t, common.Unmarshal([]byte(rolledBack.Applied.EvidenceJSON), &storedEvidence))
		require.NotNil(t, storedEvidence.RollbackInitialEvidence)
		require.NotNil(t, storedEvidence.RollbackFinalEvidence)
		assert.Equal(t, evidence, *storedEvidence.RollbackInitialEvidence)
		assert.Equal(t, evidence, *storedEvidence.RollbackFinalEvidence)
		assert.Equal(t, rollbackReq.Actor, storedEvidence.RollbackActor)
		assert.Equal(t, rollbackReq.Reason, storedEvidence.RollbackReason)
		var afterOverrides []model.ModelPricingOverride
		var afterPolicies []model.BillingModifierPolicy
		require.NoError(t, model.DB.Order("id ASC").Find(&afterOverrides).Error)
		require.NoError(t, model.DB.Order("id ASC").Find(&afterPolicies).Error)
		assert.Equal(t, beforeOverrides, afterOverrides)
		assert.Equal(t, beforePolicies, afterPolicies)
		var afterTask model.Task
		require.NoError(t, model.DB.Where("task_id = ?", "cutover-task-1").First(&afterTask).Error)
		afterPrivate, err := common.Marshal(afterTask.PrivateData)
		require.NoError(t, err)
		assert.JSONEq(t, string(beforePrivate), string(afterPrivate))

		repeat, err := RollbackPricingCutover(context.Background(), rollbackReq, rollbackProvider)
		require.NoError(t, err)
		assert.Equal(t, rolledBack.Applied.CommittedPricingRevision, repeat.Applied.CommittedPricingRevision)
		assert.Equal(t, 2, rollbackProvider.callCount(), "idempotent rollback must not resample LOG evidence")
	})

	t.Run("rollback publish failure recovers to rolled back", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		applyProvider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		applied, err := ApplyPricingCutover(context.Background(), req, plan, applyProvider)
		require.NoError(t, err)
		publisher := &pricingCutoverMockPublisher{err: errors.New("rollback publish failure")}
		pricingCutoverPublisher = publisher
		rollbackProvider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		rollbackReq := PricingCutoverRollbackRequest{
			ManifestHash: req.ManifestHash, SelectionHash: plan.SelectionHash, BackupReference: req.BackupReference,
			ConfirmationPhrase: model.PricingCutoverConfirmationPhrase, ConfirmationToken: "rollback-confirm-token-2",
			Actor: "rollback-operator", Reason: "recover rollback publication",
			ExpectedCurrentRevision: applied.Applied.CommittedPricingRevision,
			LogEvidenceExpectation:  req.LogEvidenceExpectation,
		}
		pending, err := RollbackPricingCutover(context.Background(), rollbackReq, rollbackProvider)
		require.ErrorIs(t, err, ErrPricingCutoverPublishPending)
		require.True(t, pending.PublishPending)
		assert.Equal(t, model.AppliedPricingManifestStatusRollbackPublishPending, pending.Applied.Status)
		rollbackRevision := pending.Applied.CommittedPricingRevision
		publisher.err = nil
		publisher.delegate = true
		recovered, err := RecoverPendingPricingCutovers(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 1, recovered)
		stored, err := model.GetAppliedPricingManifestByHash(req.ManifestHash)
		require.NoError(t, err)
		assert.Equal(t, model.AppliedPricingManifestStatusRolledBack, stored.Status)
		assert.Equal(t, rollbackRevision, stored.CommittedPricingRevision)
		afterRevision, err := model.GetPricingRuntimeRevision()
		require.NoError(t, err)
		assert.Equal(t, rollbackRevision, afterRevision)
	})
}

func TestDBPricingCutoverLogEvidenceProviderSamplesCurrentLOGState(t *testing.T) {
	setupPricingCutoverDryRunTestDB(t)
	require.NoError(t, model.LOG_DB.Create(&model.Log{Id: 7, ModelName: "model-b"}).Error)
	require.NoError(t, model.LOG_DB.Create(&model.Log{Id: 9, ModelName: "model-a"}).Error)
	require.NoError(t, model.LOG_DB.Create(&model.Log{Id: 10, ModelName: "model-a"}).Error)
	manifest, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	require.NoError(t, err)
	usageIndex, err := fingerprintLogUsageIndex(model.LOG_DB)
	require.NoError(t, err)

	evidence, err := (DBPricingCutoverLogEvidenceProvider{QuiescenceMode: PricingCutoverQuiescenceSamePrimaryFenced}).SamplePricingCutoverLogEvidence(context.Background())
	require.NoError(t, err)
	assert.Equal(t, PricingCutoverLogEvidenceKnown, evidence.Status)
	assert.Equal(t, manifest.LogDBFingerprint, evidence.Fingerprint)
	assert.Equal(t, usageIndex, evidence.UsageIndexFingerprint)
	assert.NotEqual(t, evidence.Fingerprint, evidence.UsageIndexFingerprint)
	assert.Equal(t, int64(3), evidence.Count)
	assert.Equal(t, "logs:max-id=10", evidence.Watermark)
	assert.Equal(t, PricingCutoverQuiescenceSamePrimaryFenced, evidence.QuiescenceMode)
	assert.Zero(t, evidence.ActiveWriters)
}

func TestDBPricingCutoverLogEvidenceProviderFailsClosed(t *testing.T) {
	old := model.LOG_DB
	model.LOG_DB = nil
	t.Cleanup(func() { model.LOG_DB = old })
	_, err := (DBPricingCutoverLogEvidenceProvider{QuiescenceMode: PricingCutoverQuiescenceSamePrimaryFenced}).SamplePricingCutoverLogEvidence(context.Background())
	require.Error(t, err)
}

func TestPricingCutoverFenceModesAndIndependentLOGFailClosed(t *testing.T) {
	t.Run("invalid free-text quiescence rejected", func(t *testing.T) {
		setupPricingCutoverDryRunTestDB(t)
		req, _ := newPricingCutoverDryRunRequest(t)
		req.LogEvidenceExpectation.QuiescenceMode = "maintenance_read_only"
		err := ValidatePricingCutoverApplyRequest(req)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
	})

	t.Run("non-zero active writers rejected", func(t *testing.T) {
		setupPricingCutoverDryRunTestDB(t)
		req, _ := newPricingCutoverDryRunRequest(t)
		req.LogEvidenceExpectation.ActiveWriters = 1
		err := ValidatePricingCutoverApplyRequest(req)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
	})

	t.Run("independent LOG pool fails closed for same_primary_fenced", func(t *testing.T) {
		setupPricingCutoverDryRunTestDB(t)
		other, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:pricing_cutover_independent_%s?mode=memory&cache=shared", t.Name())), &gorm.Config{})
		require.NoError(t, err)
		sqlDB, err := other.DB()
		require.NoError(t, err)
		t.Cleanup(func() { _ = sqlDB.Close() })
		old := model.LOG_DB
		model.LOG_DB = other
		t.Cleanup(func() { model.LOG_DB = old })
		assert.False(t, model.SamePrimaryLogDatabase())
		_, err = (DBPricingCutoverLogEvidenceProvider{QuiescenceMode: PricingCutoverQuiescenceSamePrimaryFenced}).
			SamplePricingCutoverLogEvidence(context.Background())
		assert.ErrorIs(t, err, ErrPricingCutoverFenceUnsupported)
		_, err = (DBPricingCutoverLogEvidenceProvider{QuiescenceMode: PricingCutoverQuiescenceProviderFenced}).
			SamplePricingCutoverLogEvidence(context.Background())
		assert.ErrorIs(t, err, ErrPricingCutoverFenceUnsupported)
	})

	t.Run("provider_fenced without real fence provider fails closed", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		evidence.QuiescenceMode = PricingCutoverQuiescenceProviderFenced
		req.LogEvidenceExpectation.QuiescenceMode = PricingCutoverQuiescenceProviderFenced
		req.LogEvidenceExpectation.ActiveWriters = 0
		require.NoError(t, rebindPricingCutoverPlanEvidence(t, plan, evidence))
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		_, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrPricingCutoverFenceUnsupported)
	})

	t.Run("provider_fenced acquires real provider proof", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		evidence.QuiescenceMode = PricingCutoverQuiescenceProviderFenced
		req.LogEvidenceExpectation.QuiescenceMode = PricingCutoverQuiescenceProviderFenced
		req.LogEvidenceExpectation.ActiveWriters = 0
		require.NoError(t, rebindPricingCutoverPlanEvidence(t, plan, evidence))
		provider := &pricingCutoverFencedEvidenceProvider{
			pricingCutoverSequenceEvidenceProvider: pricingCutoverSequenceEvidenceProvider{
				evidence: []PricingCutoverLogEvidence{evidence, evidence},
			},
		}
		result, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.NoError(t, err)
		require.True(t, result.Published)
		assert.Equal(t, 1, provider.acquireCount())
		assert.Equal(t, 1, provider.releaseCount())
		assert.True(t, provider.releasedCleanly())
	})
}

func TestApplyPricingCutoverFenceBlocksWritersAndPublishDoubleCheck(t *testing.T) {
	t.Run("fence before writer yields zero mutation", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		var blocked error
		pricingCutoverBeforePrimaryTxTestHook = func() {
			blocked = model.RunPricingUsageMutation(model.DB, "writer_during_fence", func(tx *gorm.DB) error {
				return tx.Create(&model.Option{Key: "fenced-during-apply", Value: "no"}).Error
			})
		}
		result, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.NoError(t, err)
		require.True(t, result.Published)
		require.Error(t, blocked)
		assert.ErrorIs(t, blocked, model.ErrPricingUsageMaintenance)
		var count int64
		require.NoError(t, model.DB.Model(&model.Option{}).Where("key = ?", "fenced-during-apply").Count(&count).Error)
		assert.Zero(t, count)
	})

	t.Run("direct publish supersession after build", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		publisher := &pricingCutoverMockPublisher{delegate: true}
		pricingCutoverPublisher = publisher
		pricingCutoverDirectAfterBuildTestHook = func(applied model.AppliedPricingManifest) {
			require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
				_, err := model.BumpPricingRuntimeRevisionTx(tx)
				return err
			}))
		}
		result, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.NoError(t, err)
		require.NotNil(t, result.Applied)
		assert.False(t, result.Published)
		assert.Equal(t, model.AppliedPricingManifestStatusSuperseded, result.Applied.Status)
		assert.Equal(t, 0, publisher.callCount(), "superseded generation must not publish")
	})

	t.Run("build drift keeps publish pending", func(t *testing.T) {
		req, plan, evidence := preparePricingCutoverApplyPlan(t)
		provider := &pricingCutoverSequenceEvidenceProvider{evidence: []PricingCutoverLogEvidence{evidence, evidence}}
		publisher := &pricingCutoverMockPublisher{delegate: true}
		pricingCutoverPublisher = publisher
		var flipped bool
		pricingCutoverDirectAfterBuildTestHook = func(applied model.AppliedPricingManifest) {
			if flipped {
				return
			}
			flipped = true
			// Bypass lease-gated writers: mutate local content under the committed
			// revision so the second exact build observes input-hash drift.
			require.NoError(t, model.DB.Exec(
				"UPDATE model_pricing_overrides SET pricing_config = ?, config_hash = ? WHERE model_name = ?",
				`{"mode":"per_token","ratio":9.9}`, "drift-hash-for-publish-check", "cutover-canonical",
			).Error)
		}
		result, err := ApplyPricingCutover(context.Background(), req, plan, provider)
		require.ErrorIs(t, err, ErrPricingCutoverPublishPending)
		require.NotNil(t, result)
		assert.True(t, result.PublishPending)
		assert.Equal(t, model.AppliedPricingManifestStatusCommittedPublishPending, result.Applied.Status)
		assert.Zero(t, publisher.callCount())
	})
}

type pricingCutoverFencedEvidenceProvider struct {
	pricingCutoverSequenceEvidenceProvider
	mu        sync.Mutex
	acquires  int
	releases  int
	lastToken string
}

func (p *pricingCutoverFencedEvidenceProvider) AcquirePricingUsageFence(_ context.Context, owner string, revision, ttlSeconds int64) (*PricingUsageFenceHandle, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.acquires++
	token := fmt.Sprintf("provider-token-%d-%s", p.acquires, owner)
	p.lastToken = token
	now := common.GetTimestamp()
	if ttlSeconds <= 0 {
		ttlSeconds = 60
	}
	return &PricingUsageFenceHandle{
		Mode: PricingCutoverQuiescenceProviderFenced, Owner: owner, Token: token,
		TokenHash: model.PricingUsageFenceTokenHash(token), ActiveWriters: 0,
		AcquiredAt: now, ExpiresAt: now + ttlSeconds, Revision: revision,
	}, nil
}

func (p *pricingCutoverFencedEvidenceProvider) ReleasePricingUsageFence(_ context.Context, handle *PricingUsageFenceHandle) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releases++
	if handle == nil || handle.Token != p.lastToken {
		return model.ErrPricingUsageFenceToken
	}
	p.lastToken = ""
	return nil
}

func (p *pricingCutoverFencedEvidenceProvider) acquireCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.acquires
}

func (p *pricingCutoverFencedEvidenceProvider) releaseCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.releases
}

func (p *pricingCutoverFencedEvidenceProvider) releasedCleanly() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.acquires == p.releases && p.lastToken == ""
}

func rebindPricingCutoverPlanEvidence(t *testing.T, plan *PricingCutoverDryRunPlan, evidence PricingCutoverLogEvidence) error {
	t.Helper()
	plan.Evidence = evidence
	payload, err := marshalStableJSON(evidence)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(payload)
	plan.EvidenceHash = fmt.Sprintf("%x", sum)
	hash, err := hashPricingCutoverDryRunPlan(plan)
	if err != nil {
		return err
	}
	plan.PlanHash = hash
	return nil
}
