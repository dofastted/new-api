package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSelectModeDefaultsToDryRunAndRejectsAmbiguity(t *testing.T) {
	mode, args, err := selectMode(nil)
	require.NoError(t, err)
	assert.Equal(t, "dry-run", mode)
	assert.Empty(t, args)

	mode, args, err = selectMode([]string{"--request", "request.json"})
	require.NoError(t, err)
	assert.Equal(t, "dry-run", mode)
	assert.Equal(t, []string{"--request", "request.json"}, args)

	mode, args, err = selectMode([]string{"--apply", "--confirm-apply"})
	require.NoError(t, err)
	assert.Equal(t, "apply", mode)
	assert.Equal(t, []string{"--confirm-apply"}, args)

	_, _, err = selectMode([]string{"apply", "--apply", "--confirm-apply"})
	require.Error(t, err)
	_, _, err = selectMode([]string{"--apply=true"})
	require.Error(t, err)
}

func TestApplyStaticGatesRejectBeforeWriteOpener(t *testing.T) {
	dir := t.TempDir()
	req, requestPath, requestHash, manifestPath := writeValidApplyArtifacts(t, dir)
	base := []string{
		"apply", "--confirm-apply", "--plan-hash", strings.Repeat("d", 64),
		"--manifest", manifestPath, "--manifest-hash", req.ManifestHash,
		"--request", requestPath, "--request-hash", requestHash,
	}
	for _, gate := range []string{"--confirm-apply", "--plan-hash", "--manifest", "--manifest-hash", "--request", "--request-hash"} {
		t.Run(strings.TrimPrefix(gate, "--"), func(t *testing.T) {
			args := removeFlag(base, gate)
			opened := 0
			deps := defaultCommandDeps()
			deps.initPrimaryWrite = func() error { opened++; return errors.New("must not open") }
			code := run(context.Background(), args, &bytes.Buffer{}, &bytes.Buffer{}, deps)
			assert.Equal(t, exitValidation, code)
			assert.Zero(t, opened)
		})
	}

	mutations := []struct {
		name string
		fn   func(*service.PricingCutoverApplyRequest)
	}{
		{"backup", func(r *service.PricingCutoverApplyRequest) { r.BackupReference = "" }},
		{"confirmation", func(r *service.PricingCutoverApplyRequest) { r.ConfirmationToken = "" }},
		{"actor", func(r *service.PricingCutoverApplyRequest) { r.Actor = "" }},
		{"expectation", func(r *service.PricingCutoverApplyRequest) { r.ExpectedPrimaryDBFingerprint = "" }},
		{"evidence", func(r *service.PricingCutoverApplyRequest) { r.LogEvidenceExpectation.Watermark = "" }},
	}
	for _, tc := range mutations {
		t.Run("request_"+tc.name, func(t *testing.T) {
			clone := cloneApplyRequest(t, req)
			tc.fn(clone)
			payload, err := json.Marshal(clone)
			require.NoError(t, err)
			path := filepath.Join(dir, "invalid-"+tc.name+".json")
			require.NoError(t, os.WriteFile(path, payload, 0o600))
			args := append([]string(nil), base...)
			setFlagValue(args, "--request", path)
			setFlagValue(args, "--request-hash", artifactHash(payload))
			opened := 0
			deps := defaultCommandDeps()
			deps.initPrimaryWrite = func() error { opened++; return errors.New("must not open") }
			code := run(context.Background(), args, &bytes.Buffer{}, &bytes.Buffer{}, deps)
			assert.Equal(t, exitValidation, code)
			assert.Zero(t, opened)
		})
	}
}

func TestApplyCompletedRepeatBypassesDryRun(t *testing.T) {
	dir := t.TempDir()
	req, requestPath, requestHash, manifestPath := writeValidApplyArtifacts(t, dir)
	planHash := strings.Repeat("e", 64)
	args := []string{
		"apply", "--confirm-apply", "--plan-hash", planHash,
		"--manifest", manifestPath, "--manifest-hash", req.ManifestHash,
		"--request", requestPath, "--request-hash", requestHash,
	}

	events := make([]string, 0, 2)
	dryRunCalls, applyCalls := 0, 0
	durable := &service.PricingCutoverApplyResult{
		Applied: &model.AppliedPricingManifest{
			ID: 41, ManifestHash: req.ManifestHash, CommittedPricingRevision: 17,
			Status: model.AppliedPricingManifestStatusSucceeded,
		},
		Published: true,
	}
	deps := defaultCommandDeps()
	deps.initPrimaryWrite = func() error { return nil }
	deps.initLogReadOnly = func() error { return nil }
	deps.loadAuthority = func() error { return nil }
	deps.requireApplySchema = func() error { events = append(events, "schema"); return nil }
	deps.lookupApplied = func(got *service.PricingCutoverApplyRequest, gotPlanHash string) (*service.PricingCutoverApplyResult, error) {
		events = append(events, "lookup")
		assert.Equal(t, req.ManifestHash, got.ManifestHash)
		assert.Equal(t, planHash, gotPlanHash)
		return durable, nil
	}
	deps.dryRun = func(context.Context, *service.PricingCutoverApplyRequest, service.LogEvidenceProvider) (*service.PricingCutoverDryRunPlan, error) {
		dryRunCalls++
		return nil, errors.New("dry-run must not be called")
	}
	deps.apply = func(context.Context, *service.PricingCutoverApplyRequest, *service.PricingCutoverDryRunPlan, service.LogEvidenceProvider) (*service.PricingCutoverApplyResult, error) {
		applyCalls++
		return nil, errors.New("Apply must not be called")
	}

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr, deps)
	require.Equal(t, exitOK, code, stderr.String())
	assert.Equal(t, []string{"schema", "lookup"}, events)
	assert.Zero(t, dryRunCalls)
	assert.Zero(t, applyCalls)
	assert.JSONEq(t, fmt.Sprintf(`{"record_id":41,"manifest_hash":%q,"revision":17,"status":%q,"published":true,"publish_pending":false,"rolled_back":false}`,
		req.ManifestHash, model.AppliedPricingManifestStatusSucceeded), strings.TrimSpace(stdout.String()))
}

func TestApplyWithoutDurableRecordContinuesThroughDryRunAndApply(t *testing.T) {
	dir := t.TempDir()
	req, requestPath, requestHash, manifestPath := writeValidApplyArtifacts(t, dir)
	planHash := strings.Repeat("e", 64)
	args := []string{
		"apply", "--confirm-apply", "--plan-hash", planHash,
		"--manifest", manifestPath, "--manifest-hash", req.ManifestHash,
		"--request", requestPath, "--request-hash", requestHash,
	}

	events := make([]string, 0, 4)
	deps := defaultCommandDeps()
	deps.initPrimaryWrite = func() error { return nil }
	deps.initLogReadOnly = func() error { return nil }
	deps.loadAuthority = func() error { return nil }
	deps.requireApplySchema = func() error { events = append(events, "schema"); return nil }
	deps.lookupApplied = func(*service.PricingCutoverApplyRequest, string) (*service.PricingCutoverApplyResult, error) {
		events = append(events, "lookup")
		return nil, nil
	}
	deps.dryRun = func(context.Context, *service.PricingCutoverApplyRequest, service.LogEvidenceProvider) (*service.PricingCutoverDryRunPlan, error) {
		events = append(events, "dry-run")
		return &service.PricingCutoverDryRunPlan{PlanHash: planHash}, nil
	}
	deps.apply = func(context.Context, *service.PricingCutoverApplyRequest, *service.PricingCutoverDryRunPlan, service.LogEvidenceProvider) (*service.PricingCutoverApplyResult, error) {
		events = append(events, "apply")
		return &service.PricingCutoverApplyResult{Applied: &model.AppliedPricingManifest{
			ID: 42, ManifestHash: req.ManifestHash, CommittedPricingRevision: 18,
			Status: model.AppliedPricingManifestStatusSucceeded,
		}, Published: true}, nil
	}

	var stderr bytes.Buffer
	code := run(context.Background(), args, &bytes.Buffer{}, &stderr, deps)
	require.Equal(t, exitOK, code, stderr.String())
	assert.Equal(t, []string{"schema", "lookup", "dry-run", "apply"}, events)
}

func TestApplyIdempotenceMismatchFailsClosedBeforeDryRun(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "selection binding", err: fmt.Errorf("%w: same manifest has a different selection", model.ErrPricingCutoverSelection)},
		{name: "plan", err: fmt.Errorf("%w: same manifest has a different approved plan", model.ErrPricingCutoverSelection)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			req, requestPath, requestHash, manifestPath := writeValidApplyArtifacts(t, dir)
			planHash := strings.Repeat("e", 64)
			args := []string{
				"apply", "--confirm-apply", "--plan-hash", planHash,
				"--manifest", manifestPath, "--manifest-hash", req.ManifestHash,
				"--request", requestPath, "--request-hash", requestHash,
			}

			dryRunCalls, applyCalls := 0, 0
			deps := defaultCommandDeps()
			deps.initPrimaryWrite = func() error { return nil }
			deps.initLogReadOnly = func() error { return nil }
			deps.loadAuthority = func() error { return nil }
			deps.requireApplySchema = func() error { return nil }
			deps.lookupApplied = func(*service.PricingCutoverApplyRequest, string) (*service.PricingCutoverApplyResult, error) {
				return nil, tc.err
			}
			deps.dryRun = func(context.Context, *service.PricingCutoverApplyRequest, service.LogEvidenceProvider) (*service.PricingCutoverDryRunPlan, error) {
				dryRunCalls++
				return nil, errors.New("dry-run must not be called")
			}
			deps.apply = func(context.Context, *service.PricingCutoverApplyRequest, *service.PricingCutoverDryRunPlan, service.LogEvidenceProvider) (*service.PricingCutoverApplyResult, error) {
				applyCalls++
				return nil, errors.New("Apply must not be called")
			}

			var stderr bytes.Buffer
			code := run(context.Background(), args, &bytes.Buffer{}, &stderr, deps)
			assert.Equal(t, exitDrift, code)
			assert.Zero(t, dryRunCalls)
			assert.Zero(t, applyCalls)
			assert.JSONEq(t, `{"error":"drift"}`, strings.TrimSpace(stderr.String()))
		})
	}
}

func TestRollbackStaticGatesRejectBeforeWriteOpener(t *testing.T) {
	dir := t.TempDir()
	artifact := validRollbackArtifact()
	payload, err := json.Marshal(artifact)
	require.NoError(t, err)
	path := filepath.Join(dir, "rollback.json")
	require.NoError(t, os.WriteFile(path, payload, 0o600))
	base := []string{"rollback", "--confirm-rollback", "--request", path, "--request-hash", artifactHash(payload)}

	for _, gate := range []string{"--confirm-rollback", "--request", "--request-hash"} {
		t.Run(strings.TrimPrefix(gate, "--"), func(t *testing.T) {
			opened := 0
			deps := defaultCommandDeps()
			deps.initPrimaryWrite = func() error { opened++; return errors.New("must not open") }
			code := run(context.Background(), removeFlag(base, gate), &bytes.Buffer{}, &bytes.Buffer{}, deps)
			assert.Equal(t, exitValidation, code)
			assert.Zero(t, opened)
		})
	}

	artifact.Request.ExpectedCurrentRevision = 0
	payload, err = json.Marshal(artifact)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, payload, 0o600))
	args := append([]string(nil), base...)
	setFlagValue(args, "--request-hash", artifactHash(payload))
	opened := 0
	deps := defaultCommandDeps()
	deps.initPrimaryWrite = func() error { opened++; return errors.New("must not open") }
	code := run(context.Background(), args, &bytes.Buffer{}, &bytes.Buffer{}, deps)
	assert.Equal(t, exitValidation, code)
	assert.Zero(t, opened)
}

func TestRecoverPublishDoesNotOpenLOGOrCallApply(t *testing.T) {
	primaryCalls, logCalls, applyCalls := 0, 0, 0
	deps := defaultCommandDeps()
	deps.initPrimaryWrite = func() error { primaryCalls++; return nil }
	deps.initLogReadOnly = func() error { logCalls++; return nil }
	deps.requireApplySchema = func() error { return nil }
	deps.apply = func(context.Context, *service.PricingCutoverApplyRequest, *service.PricingCutoverDryRunPlan, service.LogEvidenceProvider) (*service.PricingCutoverApplyResult, error) {
		applyCalls++
		return nil, nil
	}
	deps.recoverPublish = func(context.Context) (int, error) { return 2, nil }
	var stdout bytes.Buffer
	code := run(context.Background(), []string{"recover-publish"}, &stdout, &bytes.Buffer{}, deps)
	assert.Equal(t, exitOK, code)
	assert.Equal(t, 1, primaryCalls)
	assert.Zero(t, logCalls)
	assert.Zero(t, applyCalls)
	assert.JSONEq(t, `{"recovered":2}`, strings.TrimSpace(stdout.String()))
}

func TestRedactedPlanOutputIsCanonicalAndOmitsAuthorizationSecrets(t *testing.T) {
	plan := &service.PricingCutoverDryRunPlan{
		SchemaVersion: service.PricingCutoverDryRunPlanSchemaV1,
		PlanHash:      strings.Repeat("a", 64), BackupReference: "backup/private/reference",
		ConfirmationPhrase: model.PricingCutoverConfirmationPhrase,
		ConfirmationToken:  "one-time-super-secret", Actor: "operator", Reason: "reviewed",
	}
	var out bytes.Buffer
	require.NoError(t, writeRedactedPlan(&out, plan))
	text := strings.TrimSpace(out.String())
	assert.NotContains(t, text, "backup/private/reference")
	assert.NotContains(t, text, model.PricingCutoverConfirmationPhrase)
	assert.NotContains(t, text, "one-time-super-secret")
	assert.Contains(t, text, `"plan_hash":"`+plan.PlanHash+`"`)
	var decoded any
	require.NoError(t, json.Unmarshal([]byte(text), &decoded))
	var second bytes.Buffer
	require.NoError(t, writeRedactedPlan(&second, plan))
	assert.Equal(t, out.String(), second.String())
}

func TestRequestArtifactTamperRejectedAndErrorRedacted(t *testing.T) {
	dir := t.TempDir()
	req, requestPath, requestHash, manifestPath := writeValidApplyArtifacts(t, dir)
	file, err := os.OpenFile(requestPath, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteString(" ")
	require.NoError(t, err)
	require.NoError(t, file.Close())

	opened := 0
	deps := defaultCommandDeps()
	deps.initPrimaryWrite = func() error { opened++; return errors.New("postgres://admin:dsn-secret@example/db") }
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{
		"apply", "--confirm-apply", "--plan-hash", strings.Repeat("d", 64),
		"--manifest", manifestPath, "--manifest-hash", req.ManifestHash,
		"--request", requestPath, "--request-hash", requestHash,
	}, &stdout, &stderr, deps)
	assert.Equal(t, exitValidation, code)
	assert.Zero(t, opened)
	assert.NotContains(t, stderr.String(), "dsn-secret")
	assert.NotContains(t, stderr.String(), requestPath)
}

func TestWriteOpenerErrorIsRedacted(t *testing.T) {
	dir := t.TempDir()
	req, requestPath, requestHash, manifestPath := writeValidApplyArtifacts(t, dir)
	deps := defaultCommandDeps()
	deps.initPrimaryWrite = func() error {
		return errors.New("postgres://admin:dsn-secret@example/db")
	}
	var stderr bytes.Buffer
	code := run(context.Background(), []string{
		"apply", "--confirm-apply", "--plan-hash", strings.Repeat("d", 64),
		"--manifest", manifestPath, "--manifest-hash", req.ManifestHash,
		"--request", requestPath, "--request-hash", requestHash,
	}, &bytes.Buffer{}, &stderr, deps)
	assert.Equal(t, exitRuntime, code)
	assert.JSONEq(t, `{"error":"runtime"}`, strings.TrimSpace(stderr.String()))
	assert.NotContains(t, stderr.String(), "dsn-secret")
}

func TestIsolatedApplyRollbackSmoke(t *testing.T) {
	db := setupIsolatedCutoverDB(t)
	manifest, err := service.GeneratePricingCutoverManifest(service.PricingCutoverInventoryOptions{})
	require.NoError(t, err)
	evidence, err := (service.DBPricingCutoverLogEvidenceProvider{QuiescenceMode: service.PricingCutoverQuiescenceSamePrimaryFenced}).SamplePricingCutoverLogEvidence(context.Background())
	require.NoError(t, err)
	req := requestForManifest(t, manifest, evidence)
	plan, err := service.DryRunPricingCutover(context.Background(), req, service.DBPricingCutoverLogEvidenceProvider{QuiescenceMode: evidence.QuiescenceMode})
	require.NoError(t, err)

	dir := t.TempDir()
	requestPayload, err := json.Marshal(req)
	require.NoError(t, err)
	manifestPayload, err := json.Marshal(manifest)
	require.NoError(t, err)
	requestPath := filepath.Join(dir, "request.json")
	manifestPath := filepath.Join(dir, "manifest.json")
	require.NoError(t, os.WriteFile(requestPath, requestPayload, 0o600))
	require.NoError(t, os.WriteFile(manifestPath, manifestPayload, 0o600))

	deps := defaultCommandDeps()
	deps.initPrimaryWrite = func() error { return nil }
	deps.initLogReadOnly = func() error { return nil }
	deps.loadAuthority = model.LoadOptionAuthorityReadOnly
	var applyOut, applyErr bytes.Buffer
	code := run(context.Background(), []string{
		"apply", "--confirm-apply", "--plan-hash", plan.PlanHash,
		"--manifest", manifestPath, "--manifest-hash", manifest.ManifestHash,
		"--request", requestPath, "--request-hash", artifactHash(requestPayload),
	}, &applyOut, &applyErr, deps)
	require.Equal(t, exitOK, code, applyErr.String())

	applied, err := model.GetAppliedPricingManifestByHash(manifest.ManifestHash)
	require.NoError(t, err)

	repeatDeps := deps
	repeatDryRunCalls, repeatApplyCalls := 0, 0
	repeatDeps.dryRun = func(context.Context, *service.PricingCutoverApplyRequest, service.LogEvidenceProvider) (*service.PricingCutoverDryRunPlan, error) {
		repeatDryRunCalls++
		return nil, errors.New("repeat must bypass dry-run")
	}
	repeatDeps.apply = func(context.Context, *service.PricingCutoverApplyRequest, *service.PricingCutoverDryRunPlan, service.LogEvidenceProvider) (*service.PricingCutoverApplyResult, error) {
		repeatApplyCalls++
		return nil, errors.New("repeat must bypass Apply")
	}
	var repeatOut, repeatErr bytes.Buffer
	code = run(context.Background(), []string{
		"apply", "--confirm-apply", "--plan-hash", plan.PlanHash,
		"--manifest", manifestPath, "--manifest-hash", manifest.ManifestHash,
		"--request", requestPath, "--request-hash", artifactHash(requestPayload),
	}, &repeatOut, &repeatErr, repeatDeps)
	require.Equal(t, exitOK, code, repeatErr.String())
	assert.Zero(t, repeatDryRunCalls)
	assert.Zero(t, repeatApplyCalls)
	assert.Equal(t, applyOut.String(), repeatOut.String())
	afterRepeat, err := model.GetAppliedPricingManifestByHash(manifest.ManifestHash)
	require.NoError(t, err)
	assert.Equal(t, applied, afterRepeat)
	revisionAfterRepeat, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, applied.CommittedPricingRevision, revisionAfterRepeat)
	rollback := rollbackArtifact{SchemaVersion: 1, AppliedID: applied.ID, Request: service.PricingCutoverRollbackRequest{
		ManifestHash: manifest.ManifestHash, SelectionHash: applied.SelectionHash,
		BackupReference: req.BackupReference, ConfirmationPhrase: model.PricingCutoverConfirmationPhrase,
		ConfirmationToken: "rollback-confirm-token", Actor: "rollback-operator", Reason: "isolated exact restore",
		ExpectedCurrentRevision: applied.CommittedPricingRevision, LogEvidenceExpectation: req.LogEvidenceExpectation,
	}}
	rollbackPayload, err := json.Marshal(rollback)
	require.NoError(t, err)
	rollbackPath := filepath.Join(dir, "rollback.json")
	require.NoError(t, os.WriteFile(rollbackPath, rollbackPayload, 0o600))
	var rollbackOut, rollbackErr bytes.Buffer
	code = run(context.Background(), []string{
		"rollback", "--confirm-rollback", "--request", rollbackPath, "--request-hash", artifactHash(rollbackPayload),
	}, &rollbackOut, &rollbackErr, deps)
	require.Equal(t, exitOK, code, rollbackErr.String())

	stored, err := model.GetAppliedPricingManifestByHash(manifest.ManifestHash)
	require.NoError(t, err)
	assert.Equal(t, model.AppliedPricingManifestStatusRolledBack, stored.Status)
	assert.Greater(t, stored.CommittedPricingRevision, applied.CommittedPricingRevision)
	var overrideCount int64
	require.NoError(t, db.Model(&model.ModelPricingOverride{}).Count(&overrideCount).Error)
	assert.Zero(t, overrideCount)
}

func writeValidApplyArtifacts(t *testing.T, dir string) (*service.PricingCutoverApplyRequest, string, string, string) {
	t.Helper()
	manifest := &service.PricingCutoverManifest{
		SchemaVersion:       service.PricingCutoverManifestSchemaV1,
		SourceDBFingerprint: strings.Repeat("a", 64), LogDBFingerprint: strings.Repeat("b", 64),
		PricingRevision: 1, ModifierPolicyHash: strings.Repeat("c", 64), ModifierPolicyVersion: 1,
		Candidates: []service.PricingCutoverCandidate{}, Authorities: []service.PricingCutoverCanonicalAuthority{},
		Blockers: []service.PricingCutoverCandidate{},
	}
	clone := *manifest
	payload, err := json.Marshal(&clone)
	require.NoError(t, err)
	sum := sha256.Sum256(payload)
	manifest.ManifestHash = fmt.Sprintf("%x", sum)
	evidence := service.PricingCutoverLogEvidence{
		Status: service.PricingCutoverLogEvidenceKnown, Fingerprint: manifest.LogDBFingerprint,
		Watermark: "logs:max-id=0", QuiescenceMode: service.PricingCutoverQuiescenceSamePrimaryFenced,
		UsageIndexFingerprint: strings.Repeat("d", 64), ActiveWriters: 0,
	}
	req := requestForManifest(t, manifest, evidence)
	requestPayload, err := json.Marshal(req)
	require.NoError(t, err)
	manifestPayload, err := json.Marshal(manifest)
	require.NoError(t, err)
	requestPath := filepath.Join(dir, "request.json")
	manifestPath := filepath.Join(dir, "manifest.json")
	require.NoError(t, os.WriteFile(requestPath, requestPayload, 0o600))
	require.NoError(t, os.WriteFile(manifestPath, manifestPayload, 0o600))
	return req, requestPath, artifactHash(requestPayload), manifestPath
}

func requestForManifest(t *testing.T, manifest *service.PricingCutoverManifest, evidence service.PricingCutoverLogEvidence) *service.PricingCutoverApplyRequest {
	t.Helper()
	req := &service.PricingCutoverApplyRequest{
		SchemaVersion: service.PricingCutoverApplyRequestSchemaV1, Manifest: manifest, ManifestHash: manifest.ManifestHash,
		BackupReference: "backup/pricing-cutover-001", ConfirmationPhrase: model.PricingCutoverConfirmationPhrase,
		ConfirmationToken: "apply-confirm-token", Actor: "pricing-operator", Reason: "isolated reviewed cutover",
		ExpectedPrimaryDBFingerprint: manifest.SourceDBFingerprint, ExpectedLogDBFingerprint: manifest.LogDBFingerprint,
		ExpectedCounts: manifest.Counts, ExpectedPricingRevision: manifest.PricingRevision,
		ExpectedActiveSnapshotID: manifest.OfficialSnapshotID, ExpectedModifierPolicyHash: manifest.ModifierPolicyHash,
		ExpectedModifierPolicyVersion: manifest.ModifierPolicyVersion,
		LogEvidenceExpectation: service.PricingCutoverLogEvidenceExpectation{
			Status: evidence.Status, Fingerprint: evidence.Fingerprint, Count: evidence.Count,
			Watermark: evidence.Watermark, QuiescenceMode: evidence.QuiescenceMode,
			UsageIndexFingerprint: evidence.UsageIndexFingerprint, ActiveWriters: evidence.ActiveWriters,
		},
		Selections:               []service.PricingCutoverCandidateSelection{},
		AliasConflictResolutions: []service.PricingCutoverAliasConflictResolution{},
	}
	for _, candidate := range manifest.Candidates {
		id, err := service.PricingCutoverCandidateID(candidate)
		require.NoError(t, err)
		req.Selections = append(req.Selections, service.PricingCutoverCandidateSelection{CandidateID: id, Action: candidate.ProposedAction})
	}
	require.NoError(t, service.ValidatePricingCutoverApplyRequest(req))
	return req
}

func validRollbackArtifact() rollbackArtifact {
	return rollbackArtifact{SchemaVersion: 1, AppliedID: 7, Request: service.PricingCutoverRollbackRequest{
		ManifestHash: strings.Repeat("a", 64), SelectionHash: strings.Repeat("b", 64),
		BackupReference: "backup/pricing-cutover-001", ConfirmationPhrase: model.PricingCutoverConfirmationPhrase,
		ConfirmationToken: "rollback-token", Actor: "rollback-operator", Reason: "reviewed exact restore",
		ExpectedCurrentRevision: 2, LogEvidenceExpectation: service.PricingCutoverLogEvidenceExpectation{
			Status: service.PricingCutoverLogEvidenceKnown, Fingerprint: strings.Repeat("c", 64), Count: 0,
			Watermark: "logs:max-id=0", QuiescenceMode: service.PricingCutoverQuiescenceSamePrimaryFenced,
			UsageIndexFingerprint: strings.Repeat("e", 64), ActiveWriters: 0,
		},
	}}
}

func cloneApplyRequest(t *testing.T, req *service.PricingCutoverApplyRequest) *service.PricingCutoverApplyRequest {
	t.Helper()
	payload, err := json.Marshal(req)
	require.NoError(t, err)
	var clone service.PricingCutoverApplyRequest
	require.NoError(t, json.Unmarshal(payload, &clone))
	return &clone
}

func removeFlag(args []string, target string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] != target {
			out = append(out, args[i])
			continue
		}
		if target != "--confirm-apply" && target != "--confirm-rollback" && i+1 < len(args) {
			i++
		}
	}
	return out
}

func setFlagValue(args []string, target, value string) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == target {
			args[i+1] = value
			return
		}
	}
}

func setupIsolatedCutoverDB(t *testing.T) *gorm.DB {
	t.Helper()
	t.Setenv("TASK_PRICE_PATCH", "")
	dsn := fmt.Sprintf("file:cli_cutover_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	oldDB, oldLog := model.DB, model.LOG_DB
	oldMain, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	ratio_setting.InitRatioSettings()
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLog
		common.SetDatabaseTypes(oldMain, oldLogType)
		ratio_setting.InitRatioSettings()
		pricingruntime.Global.ClearForTest()
		_ = sqlDB.Close()
	})
	require.NoError(t, db.AutoMigrate(
		&model.Model{}, &model.Vendor{}, &model.Channel{}, &model.Ability{}, &model.Option{},
		&model.ModelPricingOverride{}, &model.OfficialPricingSnapshot{}, &model.OfficialModelPrice{},
		&model.Task{}, &model.SystemTaskLock{}, &model.Log{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
	require.NoError(t, model.EnsurePricingCutoverApplySchema())
	return db
}
