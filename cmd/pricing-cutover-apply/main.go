// Command pricing-cutover-apply is an explicit, local maintenance entrypoint for
// pricing cutover dry-run, apply, rollback, and publish-only recovery. It never
// performs startup migration or schema creation.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	_ "github.com/joho/godotenv/autoload"
)

const (
	exitOK             = 0
	exitRuntime        = 1
	exitValidation     = 2
	exitDrift          = 3
	exitPublishPending = 4
	maxArtifactBytes   = 16 << 20
)

const usageText = `usage:
  pricing-cutover-apply [dry-run] --request FILE [--request-hash SHA256]
  pricing-cutover-apply [dry-run] --manifest FILE --manifest-hash HASH <explicit authorization flags>
  pricing-cutover-apply --apply --confirm-apply --plan-hash HASH --manifest FILE --manifest-hash HASH (--request FILE --request-hash SHA256 | <explicit authorization flags>)
  pricing-cutover-apply apply --confirm-apply --plan-hash HASH --manifest FILE --manifest-hash HASH (--request FILE --request-hash SHA256 | <explicit authorization flags>)
  pricing-cutover-apply rollback --confirm-rollback (--request FILE --request-hash SHA256 | <explicit rollback flags>)
  pricing-cutover-apply recover-publish

Apply request flags:
  --backup-reference --confirmation-phrase --confirmation-token --actor --reason
  --expected-primary-fingerprint --expected-log-fingerprint --expected-counts JSON
  --expected-pricing-revision --expected-active-snapshot --expected-policy-hash
  --expected-policy-version --selection JSON (repeatable) --alias-resolution JSON (repeatable)
  --log-status --log-fingerprint --log-count --log-watermark --log-quiescence
  --log-active-writers --usage-index-fingerprint

Rollback flags:
  --manifest-hash --selection-hash --applied-id --backup-reference
  --confirmation-phrase --confirmation-token --actor --reason
  --expected-current-revision --log-status --log-fingerprint --log-count
  --log-watermark --log-quiescence --log-active-writers --usage-index-fingerprint`

var errCLIValidation = errors.New("pricing cutover CLI validation failed")

type commandDeps struct {
	initPrimaryReadOnly func() error
	initLogReadOnly     func() error
	initPrimaryWrite    func() error
	loadAuthority       func() error
	requireApplySchema  func() error
	getApplied          func(string) (*model.AppliedPricingManifest, error)
	lookupApplied       func(*service.PricingCutoverApplyRequest, string) (*service.PricingCutoverApplyResult, error)
	dryRun              func(context.Context, *service.PricingCutoverApplyRequest, service.LogEvidenceProvider) (*service.PricingCutoverDryRunPlan, error)
	apply               func(context.Context, *service.PricingCutoverApplyRequest, *service.PricingCutoverDryRunPlan, service.LogEvidenceProvider) (*service.PricingCutoverApplyResult, error)
	rollback            func(context.Context, service.PricingCutoverRollbackRequest, service.LogEvidenceProvider) (*service.PricingCutoverApplyResult, error)
	recoverPublish      func(context.Context) (int, error)
}

func defaultCommandDeps() commandDeps {
	return commandDeps{
		initPrimaryReadOnly: model.InitDBReadOnly,
		initLogReadOnly:     model.InitLogDBReadOnly,
		initPrimaryWrite:    model.InitDBMaintenanceWrite,
		loadAuthority:       model.LoadOptionAuthorityReadOnly,
		requireApplySchema:  model.RequirePricingCutoverApplySchema,
		getApplied:          model.GetAppliedPricingManifestByHash,
		lookupApplied:       service.LookupPricingCutoverIdempotentResult,
		dryRun:              service.DryRunPricingCutover,
		apply:               service.ApplyPricingCutover,
		rollback:            service.RollbackPricingCutover,
		recoverPublish:      service.RecoverPendingPricingCutovers,
	}
}

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, defaultCommandDeps()))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, deps commandDeps) int {
	mode, modeArgs, err := selectMode(args)
	if err != nil {
		return writeFailure(stderr, err)
	}
	common.LoadMaintenanceReadOnlyEnv()

	switch mode {
	case "dry-run":
		err = runDryRun(ctx, modeArgs, stdout, deps)
	case "apply":
		err = runApply(ctx, modeArgs, stdout, deps)
	case "rollback":
		err = runRollback(ctx, modeArgs, stdout, deps)
	case "recover-publish":
		err = runRecoverPublish(ctx, modeArgs, stdout, deps)
	default:
		err = validationError("unknown mode")
	}
	if err != nil {
		return writeFailure(stderr, err)
	}
	return exitOK
}

func selectMode(args []string) (string, []string, error) {
	if len(args) == 0 {
		return "dry-run", nil, nil
	}
	switch args[0] {
	case "dry-run", "apply", "rollback", "recover-publish":
		mode := args[0]
		for _, arg := range args[1:] {
			if arg == "--apply" || strings.HasPrefix(arg, "--apply=") {
				return "", nil, validationError("ambiguous apply intent")
			}
		}
		return mode, args[1:], nil
	}
	if !strings.HasPrefix(args[0], "-") {
		return "", nil, validationError("unknown subcommand")
	}
	for i, arg := range args {
		if arg == "--apply" {
			out := append([]string(nil), args[:i]...)
			out = append(out, args[i+1:]...)
			return "apply", out, nil
		}
		if strings.HasPrefix(arg, "--apply=") {
			return "", nil, validationError("ambiguous apply flag")
		}
	}
	return "dry-run", args, nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}

type applyInputFlags struct {
	requestPath       string
	requestHash       string
	manifestPath      string
	manifestHash      string
	backupReference   string
	confirmation      string
	confirmationToken string
	actor             string
	reason            string
	expectedPrimary   string
	expectedLog       string
	expectedCounts    string
	expectedRevision  int64
	expectedActive    string
	expectedPolicy    string
	expectedPolicyVer int64
	selections        stringList
	aliases           stringList
	sources           stringList
	logStatus         string
	logFingerprint    string
	logCount          int64
	logActiveWriters  int64
	logWatermark      string
	logQuiescence     string
	usageFingerprint  string
}

func registerApplyInputFlags(fs *flag.FlagSet, in *applyInputFlags) {
	fs.StringVar(&in.requestPath, "request", "", "apply request JSON artifact")
	fs.StringVar(&in.requestHash, "request-hash", "", "exact SHA-256 of request artifact bytes")
	fs.StringVar(&in.manifestPath, "manifest", "", "manifest JSON artifact")
	fs.StringVar(&in.manifestHash, "manifest-hash", "", "exact canonical manifest hash")
	fs.StringVar(&in.backupReference, "backup-reference", "", "verified backup reference")
	fs.StringVar(&in.confirmation, "confirmation-phrase", "", "exact confirmation phrase")
	fs.StringVar(&in.confirmationToken, "confirmation-token", "", "one-time confirmation token")
	fs.StringVar(&in.actor, "actor", "", "operator identity")
	fs.StringVar(&in.reason, "reason", "", "operation reason")
	fs.StringVar(&in.expectedPrimary, "expected-primary-fingerprint", "", "expected primary fingerprint")
	fs.StringVar(&in.expectedLog, "expected-log-fingerprint", "", "expected LOG fingerprint")
	fs.StringVar(&in.expectedCounts, "expected-counts", "", "exact PricingCutoverCounts JSON")
	fs.Int64Var(&in.expectedRevision, "expected-pricing-revision", 0, "expected pricing revision")
	fs.StringVar(&in.expectedActive, "expected-active-snapshot", "", "expected active snapshot ID")
	fs.StringVar(&in.expectedPolicy, "expected-policy-hash", "", "expected modifier policy hash")
	fs.Int64Var(&in.expectedPolicyVer, "expected-policy-version", 0, "expected modifier policy version")
	fs.Var(&in.selections, "selection", "candidate selection JSON; repeatable")
	fs.Var(&in.aliases, "alias-resolution", "alias resolution JSON; repeatable")
	fs.Var(&in.sources, "source-resolution", "canonical source winner resolution JSON; repeatable")
	fs.StringVar(&in.logStatus, "log-status", "", "LOG evidence status")
	fs.StringVar(&in.logFingerprint, "log-fingerprint", "", "LOG evidence fingerprint")
	fs.Int64Var(&in.logCount, "log-count", 0, "LOG evidence row count")
	fs.StringVar(&in.logWatermark, "log-watermark", "", "LOG max-id watermark")
	fs.Int64Var(&in.logActiveWriters, "log-active-writers", 0, "active LOG/usage writers; must be zero")
	fs.StringVar(&in.logQuiescence, "log-quiescence", "", "explicit LOG quiescence mode")
	fs.StringVar(&in.usageFingerprint, "usage-index-fingerprint", "", "LOG usage-index fingerprint")
}

var explicitApplyFlagNames = []string{
	"backup-reference", "confirmation-phrase", "confirmation-token", "actor", "reason",
	"expected-primary-fingerprint", "expected-log-fingerprint", "expected-counts",
	"expected-pricing-revision", "expected-active-snapshot", "expected-policy-hash",
	"expected-policy-version", "selection", "log-status", "log-fingerprint", "log-count",
	"log-watermark", "log-quiescence", "log-active-writers", "usage-index-fingerprint",
}

func runDryRun(ctx context.Context, args []string, stdout io.Writer, deps commandDeps) error {
	fs := newFlagSet("dry-run")
	var in applyInputFlags
	registerApplyInputFlags(fs, &in)
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return validationError("invalid dry-run flags")
	}
	req, err := loadApplyRequest(in, visitedFlags(fs), false)
	if err != nil {
		return err
	}
	if err := deps.initPrimaryReadOnly(); err != nil {
		return errors.New("primary read-only initialization failed")
	}
	if err := deps.initLogReadOnly(); err != nil {
		return errors.New("LOG read-only initialization failed")
	}
	ratio_setting.InitRatioSettings()
	if err := deps.loadAuthority(); err != nil {
		return errors.New("pricing authority load failed")
	}
	provider := service.DBPricingCutoverLogEvidenceProvider{QuiescenceMode: req.LogEvidenceExpectation.QuiescenceMode}
	plan, err := deps.dryRun(ctx, req, provider)
	if err != nil {
		return err
	}
	return writeRedactedPlan(stdout, plan)
}

func runApply(ctx context.Context, args []string, stdout io.Writer, deps commandDeps) error {
	fs := newFlagSet("apply")
	var in applyInputFlags
	registerApplyInputFlags(fs, &in)
	confirm := fs.Bool("confirm-apply", false, "confirm apply execution")
	planHash := fs.String("plan-hash", "", "exact approved dry-run plan hash")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return validationError("invalid apply flags")
	}
	if !*confirm || !isCanonicalHash(*planHash) {
		return validationError("apply confirmation and canonical plan hash are required")
	}
	req, err := loadApplyRequest(in, visitedFlags(fs), true)
	if err != nil {
		return err
	}
	if err := deps.initPrimaryWrite(); err != nil {
		return errors.New("primary maintenance initialization failed")
	}
	if err := deps.initLogReadOnly(); err != nil {
		return errors.New("LOG read-only initialization failed")
	}
	ratio_setting.InitRatioSettings()
	if err := deps.loadAuthority(); err != nil {
		return errors.New("pricing authority load failed")
	}
	if err := deps.requireApplySchema(); err != nil {
		return errors.New("apply schema preflight failed")
	}
	existing, err := deps.lookupApplied(req, strings.TrimSpace(*planHash))
	if err != nil {
		return err
	}
	if existing != nil {
		return writeResult(stdout, existing)
	}
	provider := service.DBPricingCutoverLogEvidenceProvider{QuiescenceMode: req.LogEvidenceExpectation.QuiescenceMode}
	plan, err := deps.dryRun(ctx, req, provider)
	if err != nil {
		return err
	}
	if plan.PlanHash != strings.TrimSpace(*planHash) {
		return fmt.Errorf("%w: approved plan hash changed", service.ErrPricingCutoverDryRunDrift)
	}
	result, err := deps.apply(ctx, req, plan, provider)
	if err != nil {
		if result != nil && service.IsPricingCutoverPublishPending(err) {
			_ = writeResult(stdout, result)
		}
		return err
	}
	return writeResult(stdout, result)
}

func loadApplyRequest(in applyInputFlags, visited map[string]bool, requireManifestBinding bool) (*service.PricingCutoverApplyRequest, error) {
	if in.requestPath != "" {
		for _, name := range explicitApplyFlagNames {
			if visited[name] {
				return nil, validationError("request artifact cannot be mixed with explicit authorization flags")
			}
		}
		if visited["alias-resolution"] {
			return nil, validationError("request artifact cannot be mixed with explicit alias resolutions")
		}
		if visited["source-resolution"] {
			return nil, validationError("request artifact cannot be mixed with explicit source resolutions")
		}
		if !isCanonicalHash(in.requestHash) {
			return nil, validationError("request artifact hash is required")
		}
		payload, err := readArtifact(in.requestPath)
		if err != nil || artifactHash(payload) != strings.TrimSpace(in.requestHash) {
			return nil, validationError("request artifact integrity rejected")
		}
		var req service.PricingCutoverApplyRequest
		if err := decodeStrictJSON(payload, &req); err != nil {
			return nil, validationError("request artifact JSON rejected")
		}
		if err := bindManifest(&req, in, requireManifestBinding); err != nil {
			return nil, err
		}
		if err := service.ValidatePricingCutoverApplyRequest(&req); err != nil {
			return nil, err
		}
		return &req, nil
	}
	if in.requestHash != "" {
		return nil, validationError("request hash without request artifact")
	}
	for _, name := range explicitApplyFlagNames {
		if !visited[name] {
			return nil, validationError("explicit authorization gate missing")
		}
	}
	manifest, err := loadManifest(in.manifestPath, in.manifestHash)
	if err != nil {
		return nil, err
	}
	var counts service.PricingCutoverCounts
	if err := decodeStrictJSON([]byte(in.expectedCounts), &counts); err != nil {
		return nil, validationError("expected counts JSON rejected")
	}
	selections := make([]service.PricingCutoverCandidateSelection, 0, len(in.selections))
	for _, raw := range in.selections {
		var item service.PricingCutoverCandidateSelection
		if err := decodeStrictJSON([]byte(raw), &item); err != nil {
			return nil, validationError("selection JSON rejected")
		}
		selections = append(selections, item)
	}
	aliases := make([]service.PricingCutoverAliasConflictResolution, 0, len(in.aliases))
	for _, raw := range in.aliases {
		var item service.PricingCutoverAliasConflictResolution
		if err := decodeStrictJSON([]byte(raw), &item); err != nil {
			return nil, validationError("alias resolution JSON rejected")
		}
		aliases = append(aliases, item)
	}
	sources := make([]service.PricingCutoverSourceConflictResolution, 0, len(in.sources))
	for _, raw := range in.sources {
		var item service.PricingCutoverSourceConflictResolution
		if err := decodeStrictJSON([]byte(raw), &item); err != nil {
			return nil, validationError("source resolution JSON rejected")
		}
		sources = append(sources, item)
	}
	req := &service.PricingCutoverApplyRequest{
		SchemaVersion: service.PricingCutoverApplyRequestSchemaV1, Manifest: manifest, ManifestHash: in.manifestHash,
		BackupReference: in.backupReference, ConfirmationPhrase: in.confirmation, ConfirmationToken: in.confirmationToken,
		Actor: in.actor, Reason: in.reason, Selections: selections, AliasConflictResolutions: aliases,
		SourceConflictResolutions:    sources,
		ExpectedPrimaryDBFingerprint: in.expectedPrimary, ExpectedLogDBFingerprint: in.expectedLog,
		ExpectedCounts: counts, ExpectedPricingRevision: in.expectedRevision, ExpectedActiveSnapshotID: in.expectedActive,
		ExpectedModifierPolicyHash: in.expectedPolicy, ExpectedModifierPolicyVersion: in.expectedPolicyVer,
		LogEvidenceExpectation: service.PricingCutoverLogEvidenceExpectation{
			Status: in.logStatus, Fingerprint: in.logFingerprint, Count: in.logCount, Watermark: in.logWatermark,
			QuiescenceMode: in.logQuiescence, UsageIndexFingerprint: in.usageFingerprint,
			ActiveWriters: in.logActiveWriters,
		},
	}
	if err := service.ValidatePricingCutoverApplyRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

func bindManifest(req *service.PricingCutoverApplyRequest, in applyInputFlags, required bool) error {
	if in.manifestPath == "" && in.manifestHash == "" {
		if required {
			return validationError("exact manifest path and hash are required")
		}
		return nil
	}
	manifest, err := loadManifest(in.manifestPath, in.manifestHash)
	if err != nil {
		return err
	}
	left, _ := json.Marshal(req.Manifest)
	right, _ := json.Marshal(manifest)
	if req.ManifestHash != in.manifestHash || !strings.EqualFold(artifactHash(left), artifactHash(right)) {
		return validationError("request and manifest artifacts differ")
	}
	req.Manifest = manifest
	return nil
}

func loadManifest(path, expectedHash string) (*service.PricingCutoverManifest, error) {
	if strings.TrimSpace(path) == "" || !isCanonicalHash(expectedHash) {
		return nil, validationError("exact manifest path and hash are required")
	}
	payload, err := readArtifact(path)
	if err != nil {
		return nil, validationError("manifest artifact unavailable")
	}
	var manifest service.PricingCutoverManifest
	if err := decodeStrictJSON(payload, &manifest); err != nil || manifest.ManifestHash != strings.TrimSpace(expectedHash) {
		return nil, validationError("manifest artifact integrity rejected")
	}
	return &manifest, nil
}

type rollbackArtifact struct {
	SchemaVersion int                                   `json:"schema_version"`
	AppliedID     int64                                 `json:"applied_id"`
	Request       service.PricingCutoverRollbackRequest `json:"request"`
}

type rollbackFlags struct {
	requestPath, requestHash, manifestHash, selectionHash string
	backupReference, confirmation, confirmationToken      string
	actor, reason, logStatus, logFingerprint              string
	logWatermark, logQuiescence, usageFingerprint         string
	appliedID, expectedRevision, logCount                 int64
	logActiveWriters                                      int64
}

func runRollback(ctx context.Context, args []string, stdout io.Writer, deps commandDeps) error {
	fs := newFlagSet("rollback")
	var in rollbackFlags
	fs.StringVar(&in.requestPath, "request", "", "rollback request JSON artifact")
	fs.StringVar(&in.requestHash, "request-hash", "", "exact SHA-256 of rollback request artifact")
	fs.StringVar(&in.manifestHash, "manifest-hash", "", "applied manifest hash")
	fs.StringVar(&in.selectionHash, "selection-hash", "", "applied selection hash")
	fs.Int64Var(&in.appliedID, "applied-id", 0, "applied manifest record ID")
	fs.StringVar(&in.backupReference, "backup-reference", "", "verified backup reference")
	fs.StringVar(&in.confirmation, "confirmation-phrase", "", "exact confirmation phrase")
	fs.StringVar(&in.confirmationToken, "confirmation-token", "", "one-time rollback token")
	fs.StringVar(&in.actor, "actor", "", "operator identity")
	fs.StringVar(&in.reason, "reason", "", "rollback reason")
	fs.Int64Var(&in.expectedRevision, "expected-current-revision", 0, "expected current pricing revision")
	fs.StringVar(&in.logStatus, "log-status", "", "LOG evidence status")
	fs.StringVar(&in.logFingerprint, "log-fingerprint", "", "LOG evidence fingerprint")
	fs.Int64Var(&in.logCount, "log-count", 0, "LOG evidence row count")
	fs.Int64Var(&in.logActiveWriters, "log-active-writers", 0, "active LOG/usage writers; must be zero")
	fs.StringVar(&in.logWatermark, "log-watermark", "", "LOG max-id watermark")
	fs.StringVar(&in.logQuiescence, "log-quiescence", "", "explicit LOG quiescence mode")
	fs.StringVar(&in.usageFingerprint, "usage-index-fingerprint", "", "LOG usage-index fingerprint")
	confirm := fs.Bool("confirm-rollback", false, "confirm rollback execution")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || !*confirm {
		return validationError("rollback confirmation and flags are required")
	}
	artifact, err := loadRollbackRequest(in, visitedFlags(fs))
	if err != nil {
		return err
	}
	if err := deps.initPrimaryWrite(); err != nil {
		return errors.New("primary maintenance initialization failed")
	}
	if err := deps.initLogReadOnly(); err != nil {
		return errors.New("LOG read-only initialization failed")
	}
	if err := deps.requireApplySchema(); err != nil {
		return errors.New("apply schema preflight failed")
	}
	applied, err := deps.getApplied(artifact.Request.ManifestHash)
	if err != nil {
		return err
	}
	if applied.ID != artifact.AppliedID {
		return fmt.Errorf("%w: applied record identity changed", model.ErrPricingCutoverManifestDrift)
	}
	provider := service.DBPricingCutoverLogEvidenceProvider{QuiescenceMode: artifact.Request.LogEvidenceExpectation.QuiescenceMode}
	result, err := deps.rollback(ctx, artifact.Request, provider)
	if err != nil {
		if result != nil && service.IsPricingCutoverPublishPending(err) {
			_ = writeResult(stdout, result)
		}
		return err
	}
	return writeResult(stdout, result)
}

var explicitRollbackFlagNames = []string{
	"manifest-hash", "selection-hash", "applied-id", "backup-reference", "confirmation-phrase",
	"confirmation-token", "actor", "reason", "expected-current-revision", "log-status",
	"log-fingerprint", "log-count", "log-watermark", "log-quiescence", "log-active-writers", "usage-index-fingerprint",
}

func loadRollbackRequest(in rollbackFlags, visited map[string]bool) (*rollbackArtifact, error) {
	if in.requestPath != "" {
		for _, name := range explicitRollbackFlagNames {
			if visited[name] {
				return nil, validationError("rollback request cannot be mixed with explicit gates")
			}
		}
		if !isCanonicalHash(in.requestHash) {
			return nil, validationError("rollback request artifact hash is required")
		}
		payload, err := readArtifact(in.requestPath)
		if err != nil || artifactHash(payload) != strings.TrimSpace(in.requestHash) {
			return nil, validationError("rollback request artifact integrity rejected")
		}
		var artifact rollbackArtifact
		if err := decodeStrictJSON(payload, &artifact); err != nil || artifact.SchemaVersion != 1 || artifact.AppliedID <= 0 {
			return nil, validationError("rollback request artifact rejected")
		}
		if err := service.ValidatePricingCutoverRollbackRequest(artifact.Request); err != nil {
			return nil, validationError("rollback authorization rejected")
		}
		return &artifact, nil
	}
	if in.requestHash != "" {
		return nil, validationError("rollback request hash without artifact")
	}
	for _, name := range explicitRollbackFlagNames {
		if !visited[name] {
			return nil, validationError("rollback gate missing")
		}
	}
	artifact := &rollbackArtifact{SchemaVersion: 1, AppliedID: in.appliedID, Request: service.PricingCutoverRollbackRequest{
		ManifestHash: in.manifestHash, SelectionHash: in.selectionHash, BackupReference: in.backupReference,
		ConfirmationPhrase: in.confirmation, ConfirmationToken: in.confirmationToken, Actor: in.actor, Reason: in.reason,
		ExpectedCurrentRevision: in.expectedRevision, LogEvidenceExpectation: service.PricingCutoverLogEvidenceExpectation{
			Status: in.logStatus, Fingerprint: in.logFingerprint, Count: in.logCount, Watermark: in.logWatermark,
			QuiescenceMode: in.logQuiescence, UsageIndexFingerprint: in.usageFingerprint,
			ActiveWriters: in.logActiveWriters,
		},
	}}
	if artifact.AppliedID <= 0 {
		return nil, validationError("positive applied record ID is required")
	}
	if err := service.ValidatePricingCutoverRollbackRequest(artifact.Request); err != nil {
		return nil, validationError("rollback authorization rejected")
	}
	return artifact, nil
}

func runRecoverPublish(ctx context.Context, args []string, stdout io.Writer, deps commandDeps) error {
	fs := newFlagSet("recover-publish")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return validationError("recover-publish accepts no flags")
	}
	if err := deps.initPrimaryWrite(); err != nil {
		return errors.New("primary maintenance initialization failed")
	}
	if err := deps.requireApplySchema(); err != nil {
		return errors.New("apply schema preflight failed")
	}
	recovered, err := deps.recoverPublish(ctx)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(struct {
		Recovered int `json:"recovered"`
	}{Recovered: recovered})
	_, err = fmt.Fprintln(stdout, string(payload))
	return err
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func visitedFlags(fs *flag.FlagSet) map[string]bool {
	out := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { out[f.Name] = true })
	return out
}

func readArtifact(path string) ([]byte, error) {
	file, err := os.Open(strings.TrimSpace(path))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, maxArtifactBytes+1))
	if err != nil || len(payload) > maxArtifactBytes {
		return nil, errors.New("artifact read rejected")
	}
	return payload, nil
}

func decodeStrictJSON(payload []byte, out any) error {
	decoder := json.NewDecoder(strings.NewReader(string(payload)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("trailing JSON content")
	}
	return nil
}

func artifactHash(payload []byte) string {
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum)
}

func isCanonicalHash(value string) bool {
	value = strings.TrimSpace(value)
	if len(value) != 64 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func validationError(detail string) error {
	return fmt.Errorf("%w: %s", errCLIValidation, detail)
}

func writeRedactedPlan(out io.Writer, plan *service.PricingCutoverDryRunPlan) error {
	if plan == nil {
		return errors.New("dry-run returned no plan")
	}
	redacted := *plan
	redacted.BackupReference = "[REDACTED]"
	redacted.ConfirmationPhrase = "[REDACTED]"
	redacted.ConfirmationToken = "[REDACTED]"
	payload, err := json.Marshal(struct {
		PlanHash string                            `json:"plan_hash"`
		Plan     *service.PricingCutoverDryRunPlan `json:"plan"`
	}{PlanHash: plan.PlanHash, Plan: &redacted})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(payload))
	return err
}

func writeResult(out io.Writer, result *service.PricingCutoverApplyResult) error {
	if result == nil || result.Applied == nil {
		return errors.New("cutover returned no durable record")
	}
	payload, err := json.Marshal(struct {
		RecordID       int64  `json:"record_id"`
		ManifestHash   string `json:"manifest_hash"`
		Revision       int64  `json:"revision"`
		Status         string `json:"status"`
		Published      bool   `json:"published"`
		PublishPending bool   `json:"publish_pending"`
		RolledBack     bool   `json:"rolled_back"`
	}{
		RecordID: result.Applied.ID, ManifestHash: result.Applied.ManifestHash,
		Revision: result.Applied.CommittedPricingRevision, Status: result.Applied.Status,
		Published: result.Published, PublishPending: result.PublishPending, RolledBack: result.RolledBack,
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(payload))
	return err
}

func writeFailure(stderr io.Writer, err error) int {
	code, category := exitRuntime, "runtime"
	switch {
	case service.IsPricingCutoverPublishPending(err):
		code, category = exitPublishPending, "publish_pending"
	case errors.Is(err, errCLIValidation), errors.Is(err, service.ErrPricingCutoverDryRunValidation),
		errors.Is(err, model.ErrPricingCutoverConfirmation), errors.Is(err, model.ErrPricingCutoverBackupReference):
		code, category = exitValidation, "validation"
	case errors.Is(err, service.ErrPricingCutoverDryRunDrift), errors.Is(err, service.ErrPricingCutoverLogEvidence),
		errors.Is(err, model.ErrPricingCutoverManifestDrift), errors.Is(err, model.ErrPricingCutoverSelection),
		errors.Is(err, model.ErrPricingCutoverRollback), errors.Is(err, model.ErrPricingCutoverNotFound):
		code, category = exitDrift, "drift"
	}
	payload, _ := json.Marshal(struct {
		Error string `json:"error"`
	}{Error: category})
	fmt.Fprintln(stderr, string(payload))
	if code == exitValidation {
		fmt.Fprintln(stderr, usageText)
	}
	return code
}
