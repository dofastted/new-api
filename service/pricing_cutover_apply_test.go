package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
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
	evidence := PricingCutoverLogEvidence{
		Status:      PricingCutoverLogEvidenceKnown,
		Fingerprint: manifest.LogDBFingerprint,
		Count:       logCount,
		Watermark:   "logs:max-id=0",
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
	assert.Len(t, plan1.Actions, len(req.Manifest.Candidates))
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
		case CutoverSourceUnfinishedTask:
			manifest.Counts.UnfinishedTasks++
		case CutoverSourceUnclassified:
			manifest.Counts.UnclassifiedRoutable++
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
	rebuildPricingCutoverManifestCounts(req.Manifest)
	rehashPricingCutoverRequest(t, req)
	err = ValidatePricingCutoverApplyRequest(req)
	require.ErrorIs(t, err, ErrPricingCutoverDryRunValidation)
	assert.Contains(t, err.Error(), "complete config is invalid")
}
