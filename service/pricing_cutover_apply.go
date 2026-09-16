package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"gorm.io/gorm"
)

const (
	PricingCutoverApplyRequestSchemaV2 = 2
	PricingCutoverDryRunPlanSchemaV2   = 2
	// Source compatibility aliases; serialized version 1 is fail-closed.
	PricingCutoverApplyRequestSchemaV1 = PricingCutoverApplyRequestSchemaV2
	PricingCutoverDryRunPlanSchemaV1   = PricingCutoverDryRunPlanSchemaV2

	PricingCutoverLogEvidenceKnown   = "known"
	PricingCutoverLogEvidenceUnknown = "unknown"
	PricingCutoverLogEvidenceFailed  = "failed"

	PricingCutoverQuiescenceSamePrimaryFenced = "same_primary_fenced"
	PricingCutoverQuiescenceProviderFenced    = "provider_fenced"
)

var (
	ErrPricingCutoverDryRunValidation = errors.New("pricing cutover dry-run validation failed")
	ErrPricingCutoverDryRunDrift      = errors.New("pricing cutover dry-run state drift")
	ErrPricingCutoverLogEvidence      = errors.New("pricing cutover log evidence rejected")
	ErrPricingCutoverFenceUnsupported = errors.New("pricing usage fence provider unsupported")

	pricingCutoverCanonicalHashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
	pricingCutoverTaskIDPattern        = regexp.MustCompile(`(?:^|;)task_id=([0-9]+)(?: |;|$)`)
)

// PricingCutoverApplyRequest is the versioned, self-contained authorization
// envelope consumed by dry-run validation. Apply must consume the exact manifest,
// selection, aliases, expectations, and hashes validated here and recheck them
// immediately before taking a lease or writing.
type PricingCutoverApplyRequest struct {
	SchemaVersion int `json:"schema_version"`

	Manifest     *PricingCutoverManifest `json:"manifest"`
	ManifestHash string                  `json:"manifest_hash"`

	BackupReference    string `json:"backup_reference"`
	ConfirmationPhrase string `json:"confirmation_phrase"`
	ConfirmationToken  string `json:"confirmation_token"`
	Actor              string `json:"actor"`
	Reason             string `json:"reason"`

	Selections                []PricingCutoverCandidateSelection       `json:"selections"`
	AliasConflictResolutions  []PricingCutoverAliasConflictResolution  `json:"alias_conflict_resolutions"`
	SourceConflictResolutions []PricingCutoverSourceConflictResolution `json:"source_conflict_resolutions"`

	ExpectedPrimaryDBFingerprint  string               `json:"expected_primary_db_fingerprint"`
	ExpectedLogDBFingerprint      string               `json:"expected_log_db_fingerprint"`
	ExpectedCounts                PricingCutoverCounts `json:"expected_counts"`
	ExpectedPricingRevision       int64                `json:"expected_pricing_revision"`
	ExpectedActiveSnapshotID      string               `json:"expected_active_snapshot_id"`
	ExpectedModifierPolicyHash    string               `json:"expected_modifier_policy_hash"`
	ExpectedModifierPolicyVersion int64                `json:"expected_modifier_policy_version"`

	LogEvidenceExpectation PricingCutoverLogEvidenceExpectation `json:"log_evidence_expectation"`
}

// PricingCutoverCandidateSelection binds a manifest-derived candidate ID to the
// exact proposed action reviewed by the operator. The selection must cover every
// manifest candidate exactly once.
type PricingCutoverCandidateSelection struct {
	CandidateID string `json:"candidate_id"`
	Action      string `json:"action"`
}

// PricingCutoverAliasConflictResolution is required only when alias and
// canonical local prices differ. WinnerModelName must name either side.
type PricingCutoverAliasConflictResolution struct {
	CandidateID     string `json:"candidate_id"`
	WinnerModelName string `json:"winner_model_name"`
	Reason          string `json:"reason"`
}

// PricingCutoverSourceConflictResolution is the E3 approval for a canonical
// family with different complete non-local source configs. The winner must be
// one provenance candidate in the manifest authority group.
type PricingCutoverSourceConflictResolution struct {
	CanonicalTarget   string `json:"canonical_target"`
	WinnerCandidateID string `json:"winner_candidate_id"`
	Reason            string `json:"reason"`
}

// PricingCutoverLogEvidenceExpectation is recorded by the reviewer and compared
// exactly with one provider sample during dry-run.
type PricingCutoverLogEvidenceExpectation struct {
	Status                string `json:"status"`
	Fingerprint           string `json:"fingerprint"`
	Count                 int64  `json:"count"`
	Watermark             string `json:"watermark"`
	QuiescenceMode        string `json:"quiescence_mode"`
	UsageIndexFingerprint string `json:"usage_index_fingerprint"`
	ActiveWriters         int64  `json:"active_writers"`
}

// PricingCutoverLogEvidence is a credential-free, deterministic LOG_DB sample.
// Status must be known; unknown and provider failures are fail-closed.
type PricingCutoverLogEvidence struct {
	Status                string `json:"status"`
	Fingerprint           string `json:"fingerprint"`
	Count                 int64  `json:"count"`
	Watermark             string `json:"watermark"`
	QuiescenceMode        string `json:"quiescence_mode"`
	UsageIndexFingerprint string `json:"usage_index_fingerprint"`
	ActiveWriters         int64  `json:"active_writers"`
}

// LogEvidenceProvider supplies one credential-free consistent LOG snapshot.
type LogEvidenceProvider interface {
	SamplePricingCutoverLogEvidence(context.Context) (PricingCutoverLogEvidence, error)
}

// PricingUsageFenceHandle is the provider proof retained until primary commit,
// publish, and durable publish-result recording finish. Token is opaque and is
// never serialized; TokenHash is the audit identity.
type PricingUsageFenceHandle struct {
	Mode          string `json:"mode"`
	Owner         string `json:"owner"`
	Token         string `json:"-"`
	TokenHash     string `json:"token_hash"`
	ActiveWriters int64  `json:"active_writers"`
	AcquiredAt    int64  `json:"acquired_at"`
	ExpiresAt     int64  `json:"expires_at"`
	Revision      int64  `json:"revision"`
}

// PricingUsageFenceProvider is mandatory for independent SQL/ClickHouse LOG
// deployments. Implementations must stop real production writers, wait until
// active_writers is zero, provide consistent snapshots, and release token-safely.
type PricingUsageFenceProvider interface {
	LogEvidenceProvider
	AcquirePricingUsageFence(context.Context, string, int64, int64) (*PricingUsageFenceHandle, error)
	ReleasePricingUsageFence(context.Context, *PricingUsageFenceHandle) error
}

// DBPricingCutoverLogEvidenceProvider supports only a genuinely shared primary
// sql.DB pool. Independent LOG_DB/ClickHouse requires an injected production
// PricingUsageFenceProvider; the default CLI fails closed as unsupported.
type DBPricingCutoverLogEvidenceProvider struct {
	QuiescenceMode string
}

func validatePricingCutoverQuiescenceMode(mode string) error {
	switch strings.TrimSpace(mode) {
	case PricingCutoverQuiescenceSamePrimaryFenced, PricingCutoverQuiescenceProviderFenced:
		return nil
	default:
		return fmt.Errorf("%w: unsupported LOG quiescence mode", ErrPricingCutoverLogEvidence)
	}
}

// SamplePricingCutoverLogEvidence runs count, fingerprint, usage-index, and
// watermark reads under one GORM read transaction/consistent snapshot.
func (p DBPricingCutoverLogEvidenceProvider) SamplePricingCutoverLogEvidence(ctx context.Context) (PricingCutoverLogEvidence, error) {
	mode := strings.TrimSpace(p.QuiescenceMode)
	if err := validatePricingCutoverQuiescenceMode(mode); err != nil {
		return PricingCutoverLogEvidence{}, err
	}
	if mode != PricingCutoverQuiescenceSamePrimaryFenced || !model.SamePrimaryLogDatabase() {
		return PricingCutoverLogEvidence{}, ErrPricingCutoverFenceUnsupported
	}
	if model.LOG_DB == nil || !model.LOG_DB.Migrator().HasTable(&model.Log{}) {
		return PricingCutoverLogEvidence{}, errors.New("LOG schema is unavailable")
	}
	var evidence PricingCutoverLogEvidence
	err := model.LOG_DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&model.Log{}).Count(&count).Error; err != nil {
			return errors.New("LOG count query failed")
		}
		fingerprint, err := fingerprintLogDB(tx, PricingCutoverInventoryOptions{})
		if err != nil {
			return errors.New("LOG fingerprint query failed")
		}
		usageIndex, err := fingerprintLogUsageIndex(tx)
		if err != nil {
			return errors.New("LOG usage-index fingerprint query failed")
		}
		type watermarkRow struct {
			ID int `gorm:"column:id"`
		}
		var watermark watermarkRow
		if err := tx.Table("logs").Select("id").Order("id DESC").Limit(1).Scan(&watermark).Error; err != nil {
			return errors.New("LOG watermark query failed")
		}
		evidence = PricingCutoverLogEvidence{
			Status: PricingCutoverLogEvidenceKnown, Fingerprint: fingerprint,
			Count: count, Watermark: fmt.Sprintf("logs:max-id=%d", watermark.ID),
			QuiescenceMode: mode, UsageIndexFingerprint: usageIndex, ActiveWriters: 0,
		}
		return nil
	})
	return evidence, err
}

func (p DBPricingCutoverLogEvidenceProvider) AcquirePricingUsageFence(_ context.Context, owner string, revision, ttlSeconds int64) (*PricingUsageFenceHandle, error) {
	if strings.TrimSpace(p.QuiescenceMode) != PricingCutoverQuiescenceSamePrimaryFenced || !model.SamePrimaryLogDatabase() {
		return nil, ErrPricingCutoverFenceUnsupported
	}
	row, err := model.AcquirePricingUsageFence(owner, revision, ttlSeconds)
	if err != nil {
		return nil, err
	}
	return &PricingUsageFenceHandle{
		Mode: PricingCutoverQuiescenceSamePrimaryFenced, Owner: row.Owner, Token: row.Token,
		TokenHash: model.PricingUsageFenceTokenHash(row.Token), ActiveWriters: 0,
		AcquiredAt: row.AcquiredAt, ExpiresAt: row.ExpiresAt, Revision: row.Revision,
	}, nil
}

func (p DBPricingCutoverLogEvidenceProvider) ReleasePricingUsageFence(_ context.Context, handle *PricingUsageFenceHandle) error {
	if handle == nil || handle.Mode != PricingCutoverQuiescenceSamePrimaryFenced {
		return model.ErrPricingUsageFenceToken
	}
	return model.ReleasePricingUsageFence(handle.Owner, handle.Token)
}

// PricingCutoverDryRunPlan is a canonical, write-free plan for a later Apply.
// Apply must reject any mismatch during its final state and LOG evidence recheck.
type PricingCutoverDryRunPlan struct {
	SchemaVersion int `json:"schema_version"`

	ManifestHash  string `json:"manifest_hash"`
	SelectionHash string `json:"selection_hash"`
	PlanHash      string `json:"plan_hash"`

	BackupReference    string `json:"backup_reference"`
	ConfirmationPhrase string `json:"confirmation_phrase"`
	ConfirmationToken  string `json:"confirmation_token"`
	Actor              string `json:"actor"`
	Reason             string `json:"reason"`

	PrimaryDBFingerprint  string               `json:"primary_db_fingerprint"`
	LogDBFingerprint      string               `json:"log_db_fingerprint"`
	ExpectedCounts        PricingCutoverCounts `json:"expected_counts"`
	PricingRevision       int64                `json:"pricing_revision"`
	ActiveSnapshotID      string               `json:"active_snapshot_id"`
	ModifierPolicyHash    string               `json:"modifier_policy_hash"`
	ModifierPolicyVersion int64                `json:"modifier_policy_version"`

	Evidence     PricingCutoverLogEvidence `json:"evidence"`
	EvidenceHash string                    `json:"evidence_hash"`

	Actions                   []PricingCutoverPlannedAction            `json:"actions"`
	Aliases                   []PricingCutoverPlannedAlias             `json:"aliases"`
	Policies                  []PricingCutoverPlannedPolicy            `json:"policies"`
	TaskCaptures              []model.PricingCutoverTaskCapture        `json:"task_captures"`
	Gates                     []PricingCutoverDryRunGate               `json:"gates"`
	SourceConflictResolutions []PricingCutoverSourceConflictResolution `json:"source_conflict_resolutions"`

	RequiresFinalStateRecheck       bool `json:"requires_final_state_recheck"`
	RequiresFinalLogEvidenceRecheck bool `json:"requires_final_log_evidence_recheck"`
}

// PricingCutoverPlannedAction is the canonical action record consumed by Apply.
type PricingCutoverPlannedAction struct {
	CandidateID               string                              `json:"candidate_id"`
	Source                    string                              `json:"source"`
	ModelName                 string                              `json:"model_name"`
	CanonicalTarget           string                              `json:"canonical_target"`
	Action                    string                              `json:"action"`
	CompleteConfig            *model.ModelPricingConfig           `json:"complete_config,omitempty"`
	ConfigHash                string                              `json:"config_hash,omitempty"`
	PolicyHash                string                              `json:"policy_hash,omitempty"`
	AuthorityHash             string                              `json:"authority_hash"`
	AuthorityProvenance       []PricingCutoverAuthorityProvenance `json:"authority_provenance"`
	ExpectedCurrentConfigHash string                              `json:"expected_current_config_hash"`
	ResolutionReason          string                              `json:"resolution_reason,omitempty"`
	ExpectedOldCount          int                                 `json:"expected_old_count"`
	ExpectedOldRevision       int64                               `json:"expected_old_revision"`
	TargetPricingRevision     int64                               `json:"target_pricing_revision"`
}

// PricingCutoverPlannedAlias freezes deterministic equal-price collapses and
// explicit unequal-price decisions.
type PricingCutoverPlannedAlias struct {
	CandidateID              string                    `json:"candidate_id"`
	AliasModelName           string                    `json:"alias_model_name"`
	CanonicalModelName       string                    `json:"canonical_model_name"`
	WinnerModelName          string                    `json:"winner_model_name"`
	Action                   string                    `json:"action"`
	CompleteConfig           *model.ModelPricingConfig `json:"complete_config,omitempty"`
	ConfigHash               string                    `json:"config_hash,omitempty"`
	ResolutionReason         string                    `json:"resolution_reason,omitempty"`
	ExpectedCurrentAliasHash string                    `json:"expected_current_alias_hash"`
}

// PricingCutoverPlannedPolicy freezes policy identity reviewed by dry-run.
type PricingCutoverPlannedPolicy struct {
	CandidateID               string                               `json:"candidate_id"`
	PolicyKey                 string                               `json:"policy_key"`
	PolicyJSON                string                               `json:"policy_json"`
	PolicyHash                string                               `json:"policy_hash"`
	Version                   int64                                `json:"version"`
	Action                    string                               `json:"action"`
	SeedDocument              *model.BillingModifierPolicyDocument `json:"seed_document,omitempty"`
	ExpectedCurrentPolicyHash string                               `json:"expected_current_policy_hash"`
}

// PricingCutoverDryRunGate is included in the plan so Apply can require the same
// closed set of successful checks before its final recheck.
type PricingCutoverDryRunGate struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
}

// PricingCutoverCandidateID derives an immutable ID from canonical candidate
// content. A manifest containing duplicate derived IDs is rejected.
func PricingCutoverCandidateID(candidate PricingCutoverCandidate) (string, error) {
	payload, err := marshalStableJSON(candidate)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("pc_%x", sum), nil
}

// ValidatePricingCutoverApplyRequest validates immutable request fields and
// manifest/selection integrity without accessing either database.
func ValidatePricingCutoverApplyRequest(req *PricingCutoverApplyRequest) error {
	_, _, err := validatePricingCutoverApplyRequest(req)
	return err
}

// LookupPricingCutoverIdempotentResult validates the exact request identity and
// returns the matching durable Apply result without rebuilding a dry-run plan.
// A nil result with a nil error means this manifest has not been applied.
func LookupPricingCutoverIdempotentResult(req *PricingCutoverApplyRequest, planHash string) (*PricingCutoverApplyResult, error) {
	candidatesByID, _, err := validatePricingCutoverApplyRequest(req)
	if err != nil {
		return nil, err
	}
	planHash = strings.TrimSpace(planHash)
	if !isCanonicalPricingCutoverHash(planHash) {
		return nil, cutoverValidationError("canonical approved plan hash is required")
	}
	_, selectionHash := pricingCutoverSelectionIdentity(req, candidatesByID)
	return pricingCutoverIdempotentResult(req.ManifestHash, selectionHash, planHash)
}

func pricingCutoverSelectionIdentity(req *PricingCutoverApplyRequest, candidatesByID map[string]PricingCutoverCandidate) ([]string, string) {
	ids := make([]string, 0, len(candidatesByID))
	for id := range candidatesByID {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	bindings := make(map[string]string, len(req.AliasConflictResolutions)+len(req.SourceConflictResolutions))
	for _, resolution := range req.AliasConflictResolutions {
		bindings["alias:"+resolution.CandidateID] = resolution.WinnerModelName + "|" + strings.TrimSpace(resolution.Reason)
	}
	resolvedSources := append([]PricingCutoverSourceConflictResolution(nil), req.SourceConflictResolutions...)
	sort.Slice(resolvedSources, func(i, j int) bool { return resolvedSources[i].CanonicalTarget < resolvedSources[j].CanonicalTarget })
	for _, resolution := range resolvedSources {
		bindings["source:"+resolution.CanonicalTarget] = resolution.WinnerCandidateID + "|" + strings.TrimSpace(resolution.Reason)
	}
	return ids, model.SelectionHashFromIDs(ids, bindings)
}

// DryRunPricingCutover validates a cutover request against a freshly regenerated
// read-only manifest and exactly one LOG evidence sample. It never migrates
// schema, acquires a lease, or writes SQL.
func DryRunPricingCutover(ctx context.Context, req *PricingCutoverApplyRequest, provider LogEvidenceProvider) (*PricingCutoverDryRunPlan, error) {
	candidatesByID, selectionsByID, err := validatePricingCutoverApplyRequest(req)
	if err != nil {
		return nil, err
	}
	if provider == nil {
		return nil, cutoverValidationError("log evidence provider is required")
	}

	current, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: current manifest unavailable", ErrPricingCutoverDryRunDrift)
	}
	if err := comparePricingCutoverCurrentState(req, current); err != nil {
		return nil, err
	}

	evidence, sampleErr := provider.SamplePricingCutoverLogEvidence(ctx)
	if sampleErr != nil {
		return nil, fmt.Errorf("%w: provider sampling failed", ErrPricingCutoverLogEvidence)
	}
	if evidence.Status != PricingCutoverLogEvidenceKnown {
		return nil, fmt.Errorf("%w: evidence status is not known", ErrPricingCutoverLogEvidence)
	}
	if !reflect.DeepEqual(evidence, PricingCutoverLogEvidence{
		Status:                req.LogEvidenceExpectation.Status,
		Fingerprint:           req.LogEvidenceExpectation.Fingerprint,
		Count:                 req.LogEvidenceExpectation.Count,
		Watermark:             req.LogEvidenceExpectation.Watermark,
		QuiescenceMode:        req.LogEvidenceExpectation.QuiescenceMode,
		UsageIndexFingerprint: req.LogEvidenceExpectation.UsageIndexFingerprint,
		ActiveWriters:         req.LogEvidenceExpectation.ActiveWriters,
	}) {
		return nil, fmt.Errorf("%w: evidence drift", ErrPricingCutoverLogEvidence)
	}

	plan, err := buildPricingCutoverDryRunPlan(req, candidatesByID, selectionsByID, evidence)
	if err != nil {
		return nil, fmt.Errorf("%w: plan construction failed", ErrPricingCutoverDryRunValidation)
	}
	return plan, nil
}

func validatePricingCutoverApplyRequest(req *PricingCutoverApplyRequest) (map[string]PricingCutoverCandidate, map[string]PricingCutoverCandidateSelection, error) {
	if req == nil {
		return nil, nil, cutoverValidationError("request is required")
	}
	if req.SchemaVersion != PricingCutoverApplyRequestSchemaV1 {
		return nil, nil, cutoverValidationError("unsupported request schema version")
	}
	if req.Manifest == nil {
		return nil, nil, cutoverValidationError("manifest is required")
	}
	manifest := req.Manifest
	if manifest.SchemaVersion != PricingCutoverManifestSchemaV1 {
		return nil, nil, cutoverValidationError("unsupported manifest schema version")
	}
	if !isCanonicalPricingCutoverHash(req.ManifestHash) || !isCanonicalPricingCutoverHash(manifest.ManifestHash) {
		return nil, nil, cutoverValidationError("canonical manifest hash is required")
	}
	computedManifestHash, err := hashPricingCutoverManifest(manifest)
	if err != nil {
		return nil, nil, cutoverValidationError("manifest cannot be canonically hashed")
	}
	if req.ManifestHash != manifest.ManifestHash || req.ManifestHash != computedManifestHash {
		return nil, nil, cutoverValidationError("manifest hash mismatch")
	}
	if err := model.ValidatePricingCutoverBackupReference(req.BackupReference); err != nil {
		return nil, nil, cutoverValidationError("backup gate rejected")
	}
	if err := model.ValidatePricingCutoverConfirmation(req.ConfirmationPhrase, req.ConfirmationToken); err != nil {
		return nil, nil, cutoverValidationError("confirmation gate rejected")
	}
	if strings.TrimSpace(req.Actor) == "" || strings.TrimSpace(req.Reason) == "" {
		return nil, nil, cutoverValidationError("actor and reason are required")
	}
	if err := validatePricingCutoverExpectedEnvelope(req); err != nil {
		return nil, nil, err
	}
	if err := validatePricingCutoverManifestInternals(manifest); err != nil {
		return nil, nil, err
	}

	candidatesByID := make(map[string]PricingCutoverCandidate, len(manifest.Candidates))
	for _, candidate := range manifest.Candidates {
		if err := validatePricingCutoverCandidate(candidate, manifest); err != nil {
			return nil, nil, err
		}
		id, idErr := PricingCutoverCandidateID(candidate)
		if idErr != nil {
			return nil, nil, cutoverValidationError("candidate ID cannot be derived")
		}
		if _, duplicate := candidatesByID[id]; duplicate {
			return nil, nil, cutoverValidationError("manifest contains duplicate candidate ID")
		}
		candidatesByID[id] = candidate
	}
	if len(candidatesByID) != manifest.Counts.Candidates {
		return nil, nil, cutoverValidationError("candidate count is incomplete")
	}

	selectionsByID := make(map[string]PricingCutoverCandidateSelection, len(req.Selections))
	for _, selection := range req.Selections {
		id := strings.TrimSpace(selection.CandidateID)
		if id == "" || strings.TrimSpace(selection.Action) == "" {
			return nil, nil, cutoverValidationError("candidate selection is incomplete")
		}
		if _, duplicate := selectionsByID[id]; duplicate {
			return nil, nil, cutoverValidationError("duplicate selected candidate ID")
		}
		candidate, known := candidatesByID[id]
		if !known {
			return nil, nil, cutoverValidationError("unknown selected candidate ID")
		}
		if selection.Action != candidate.ProposedAction {
			return nil, nil, cutoverValidationError("selected action does not match manifest")
		}
		selectionsByID[id] = PricingCutoverCandidateSelection{CandidateID: id, Action: selection.Action}
	}
	if len(selectionsByID) != len(candidatesByID) {
		return nil, nil, cutoverValidationError("candidate selection is not complete")
	}
	if err := validatePricingCutoverAliases(req, candidatesByID); err != nil {
		return nil, nil, err
	}
	if err := validatePricingCutoverSourceConflicts(req, candidatesByID); err != nil {
		return nil, nil, err
	}
	if err := validatePricingCutoverBlockers(req, candidatesByID); err != nil {
		return nil, nil, err
	}
	return candidatesByID, selectionsByID, nil
}

func validatePricingCutoverExpectedEnvelope(req *PricingCutoverApplyRequest) error {
	manifest := req.Manifest
	if !isCanonicalPricingCutoverHash(req.ExpectedPrimaryDBFingerprint) || req.ExpectedPrimaryDBFingerprint != manifest.SourceDBFingerprint {
		return cutoverValidationError("expected primary fingerprint does not match manifest")
	}
	if !isCanonicalPricingCutoverHash(req.ExpectedLogDBFingerprint) || req.ExpectedLogDBFingerprint != manifest.LogDBFingerprint {
		return cutoverValidationError("expected log fingerprint does not match manifest")
	}
	if req.ExpectedCounts != manifest.Counts {
		return cutoverValidationError("expected counts do not match manifest")
	}
	if req.ExpectedPricingRevision != manifest.PricingRevision {
		return cutoverValidationError("expected pricing revision does not match manifest")
	}
	if req.ExpectedActiveSnapshotID != manifest.OfficialSnapshotID {
		return cutoverValidationError("expected active snapshot does not match manifest")
	}
	if req.ExpectedModifierPolicyHash != manifest.ModifierPolicyHash || req.ExpectedModifierPolicyVersion != manifest.ModifierPolicyVersion {
		return cutoverValidationError("expected policy identity does not match manifest")
	}
	if !isCanonicalPricingCutoverHash(req.ExpectedModifierPolicyHash) {
		return cutoverValidationError("canonical policy hash is required")
	}
	expectation := req.LogEvidenceExpectation
	if err := validatePricingCutoverQuiescenceMode(expectation.QuiescenceMode); err != nil {
		return cutoverValidationError("unsupported log quiescence mode")
	}
	if expectation.Status != PricingCutoverLogEvidenceKnown || !isCanonicalPricingCutoverHash(expectation.Fingerprint) || expectation.Count < 0 ||
		strings.TrimSpace(expectation.Watermark) == "" || expectation.ActiveWriters != 0 ||
		!isCanonicalPricingCutoverHash(expectation.UsageIndexFingerprint) {
		return cutoverValidationError("known fenced log evidence with zero active writers is required")
	}
	if expectation.Fingerprint != req.ExpectedLogDBFingerprint {
		return cutoverValidationError("log evidence fingerprint does not match expected LOG_DB fingerprint")
	}
	return nil
}

func validatePricingCutoverManifestInternals(manifest *PricingCutoverManifest) error {
	counts := PricingCutoverCounts{Candidates: len(manifest.Candidates)}
	blockers := make([]PricingCutoverCandidate, 0)
	exactUnpriced := make(map[string]struct{})
	for _, candidate := range manifest.Candidates {
		if candidate.Blocker {
			counts.Blockers++
			blockers = append(blockers, candidate)
		}
		if candidate.Routable && candidate.Source == CutoverSourceImplicit37_5 {
			exactUnpriced[candidate.ModelName] = struct{}{}
		}
		switch candidate.Source {
		case CutoverSourceLocalOverride:
			counts.LocalOverrides++
		case CutoverSourceAliasConflict:
			counts.AliasConflicts++
		case CutoverSourceOfficialFresh:
			counts.OfficialFresh++
		case CutoverSourceOfficialStale:
			counts.OfficialStale++
		case CutoverSourceFallbackOnly:
			counts.FallbackOnlyRoutable++
		case CutoverSourceImplicit37_5:
			counts.Implicit37_5++
		case CutoverSourceTaskPricePatch:
			counts.TaskPricePatch++
		case CutoverSourceTaskPerCall:
			counts.TaskPerCall++
		case CutoverSourceLegacyOption:
			counts.LegacyOption++
		case CutoverSourceModelsPricingConfig:
			counts.ModelsPricingConfig++
		case CutoverSourceChannelImport:
			counts.ChannelImport++
		case CutoverSourceUnfinishedTask:
			counts.UnfinishedTasks++
		case CutoverSourceUnclassified:
			counts.UnclassifiedRoutable++
		}
	}
	for _, authority := range manifest.Authorities {
		if authority.RequiresExplicitSourceWinner {
			counts.SourceConflicts++
		}
	}
	counts.Routable = manifest.Counts.Routable
	counts.RoutableClassified = manifest.Counts.RoutableClassified
	counts.ExactUnpriced = len(exactUnpriced)
	if manifest.Counts.RoutableClassified+manifest.Counts.UnclassifiedRoutable != manifest.Counts.Routable {
		return cutoverValidationError("manifest routable counts are inconsistent")
	}
	expectedAuthorities, err := buildPricingCutoverCanonicalAuthorities(manifest.Candidates)
	if err != nil || !reflect.DeepEqual(expectedAuthorities, manifest.Authorities) {
		return cutoverValidationError("manifest canonical authorities are inconsistent")
	}
	if counts != manifest.Counts || !reflect.DeepEqual(blockers, manifest.Blockers) {
		return cutoverValidationError("manifest counts or blockers are inconsistent")
	}
	return nil
}

func validatePricingCutoverCandidate(candidate PricingCutoverCandidate, manifest *PricingCutoverManifest) error {
	if strings.TrimSpace(candidate.Source) == "" || strings.TrimSpace(candidate.ModelName) == "" ||
		strings.TrimSpace(candidate.CanonicalTarget) == "" || strings.TrimSpace(candidate.Reason) == "" ||
		strings.TrimSpace(candidate.ProposedAction) == "" {
		return cutoverValidationError("manifest candidate is incomplete")
	}
	if !isKnownPricingCutoverSource(candidate.Source) || !isKnownPricingCutoverAction(candidate.ProposedAction) {
		return cutoverValidationError("manifest candidate source or action is unknown")
	}
	if candidate.PolicyHash != "" && !isCanonicalPricingCutoverHash(candidate.PolicyHash) {
		return cutoverValidationError("candidate policy hash is invalid")
	}
	if candidate.ExpectedOldRevision != manifest.PricingRevision || candidate.TargetPricingRevision != manifest.PricingRevision {
		return cutoverValidationError("candidate revision is inconsistent")
	}
	if candidate.ExpectedOldCount < 0 {
		return cutoverValidationError("candidate expected count is invalid")
	}
	if candidate.Source == CutoverSourceInvalidConfig || candidate.Source == CutoverSourceUnclassified {
		return cutoverValidationError("manifest contains invalid or unclassified candidate")
	}
	if candidate.UsageUnknown || candidate.BlocksDestructive || manifest.UsageUnknown || manifest.BlocksDestructive {
		return cutoverValidationError("usage evidence is unknown or destructive actions are blocked")
	}
	if candidate.CompleteConfig == nil {
		if candidate.ConfigHash != "" || candidate.HasExactPrice {
			return cutoverValidationError("candidate config fields are inconsistent")
		}
		if actionRequiresCompleteLocalConfig(candidate.ProposedAction, candidate.Source) {
			return cutoverValidationError("complete local config is required")
		}
		return nil
	}
	if err := model.ValidateCompleteModelPricingConfig(*candidate.CompleteConfig); err != nil {
		return cutoverValidationError("candidate complete config is invalid")
	}
	hash, err := model.ModelPricingConfigHash(*candidate.CompleteConfig)
	if err != nil || !isCanonicalPricingCutoverHash(candidate.ConfigHash) || hash != candidate.ConfigHash || !candidate.HasExactPrice {
		return cutoverValidationError("candidate config hash mismatch")
	}
	return nil
}

func isKnownPricingCutoverSource(source string) bool {
	switch source {
	case CutoverSourceLocalOverride, CutoverSourceModelsPricingConfig, CutoverSourceLegacyOption,
		CutoverSourceChannelImport,
		CutoverSourceFallbackOnly, CutoverSourceImplicit37_5, CutoverSourceTaskPricePatch,
		CutoverSourceTaskPerCall, CutoverSourceAliasConflict, CutoverSourceOfficialFresh,
		CutoverSourceOfficialStale, CutoverSourceModifierPolicy, CutoverSourceModifierFormula,
		CutoverSourceUnfinishedTask, CutoverSourceInvalidConfig, CutoverSourceUnclassified:
		return true
	default:
		return false
	}
}

func isKnownPricingCutoverAction(action string) bool {
	switch action {
	case CutoverActionMaterializeLocal, CutoverActionCollapseAlias, CutoverActionResolveConflict,
		CutoverActionDrainTask, CutoverActionBlock, CutoverActionKeepOfficial,
		CutoverActionReview, CutoverActionSeedPolicy:
		return true
	default:
		return false
	}
}

func actionRequiresCompleteLocalConfig(action, source string) bool {
	switch action {
	case CutoverActionMaterializeLocal, CutoverActionCollapseAlias, CutoverActionResolveConflict, CutoverActionDrainTask, CutoverActionKeepOfficial:
		return true
	case CutoverActionReview:
		return source == CutoverSourceTaskPerCall
	default:
		return false
	}
}

func validatePricingCutoverAliases(req *PricingCutoverApplyRequest, candidatesByID map[string]PricingCutoverCandidate) error {
	resolutions := make(map[string]PricingCutoverAliasConflictResolution, len(req.AliasConflictResolutions))
	for _, resolution := range req.AliasConflictResolutions {
		id := strings.TrimSpace(resolution.CandidateID)
		if id == "" || strings.TrimSpace(resolution.WinnerModelName) == "" || strings.TrimSpace(resolution.Reason) == "" {
			return cutoverValidationError("alias conflict resolution is incomplete")
		}
		if _, duplicate := resolutions[id]; duplicate {
			return cutoverValidationError("duplicate alias conflict resolution")
		}
		candidate, known := candidatesByID[id]
		if !known || !isUnequalAliasCandidate(candidate) {
			return cutoverValidationError("alias resolution references a non-conflict candidate")
		}
		if resolution.WinnerModelName != candidate.ModelName && resolution.WinnerModelName != candidate.CanonicalTarget {
			return cutoverValidationError("alias resolution winner is not a conflict side")
		}
		resolutions[id] = resolution
	}
	for id, candidate := range candidatesByID {
		if candidate.Source != CutoverSourceAliasConflict {
			continue
		}
		switch candidate.Reason {
		case "alias_and_canonical_local_prices_differ":
			if candidate.ProposedAction != CutoverActionResolveConflict || !candidate.Blocker {
				return cutoverValidationError("unequal alias conflict metadata is inconsistent")
			}
			canonical, ok := findPricingCutoverConfigCandidate(candidate.CanonicalTarget, candidatesByID)
			if !ok || canonical.CompleteConfig == nil || candidate.CompleteConfig == nil ||
				model.ModelPricingConfigsEqual(*candidate.CompleteConfig, *canonical.CompleteConfig) {
				return cutoverValidationError("unequal alias conflict prices are not distinct")
			}
			if _, ok := resolutions[id]; !ok {
				return cutoverValidationError("unequal alias conflict requires explicit resolution")
			}
		case "alias_local_price_equals_canonical":
			if candidate.ProposedAction != CutoverActionCollapseAlias || candidate.Blocker {
				return cutoverValidationError("equal alias collapse metadata is inconsistent")
			}
			canonical, ok := findPricingCutoverConfigCandidate(candidate.CanonicalTarget, candidatesByID)
			if !ok || canonical.CompleteConfig == nil || candidate.CompleteConfig == nil ||
				!model.ModelPricingConfigsEqual(*candidate.CompleteConfig, *canonical.CompleteConfig) {
				return cutoverValidationError("equal alias collapse prices differ")
			}
			if _, ok := resolutions[id]; ok {
				return cutoverValidationError("equal alias collapse must remain deterministic")
			}
		case "alias_specific_local_row_without_canonical":
			if candidate.ProposedAction != CutoverActionCollapseAlias || candidate.Blocker {
				return cutoverValidationError("alias-only collapse metadata is inconsistent")
			}
			if _, ok := resolutions[id]; ok {
				return cutoverValidationError("alias-only collapse must remain deterministic")
			}
		default:
			return cutoverValidationError("alias conflict reason is unknown")
		}
	}
	return nil
}

func validatePricingCutoverSourceConflicts(req *PricingCutoverApplyRequest, candidatesByID map[string]PricingCutoverCandidate) error {
	authorities := make(map[string]PricingCutoverCanonicalAuthority, len(req.Manifest.Authorities))
	for _, authority := range req.Manifest.Authorities {
		canonical := strings.TrimSpace(authority.CanonicalTarget)
		if canonical == "" || !isCanonicalPricingCutoverHash(authority.AuthorityHash) {
			return cutoverValidationError("canonical authority is incomplete")
		}
		if _, duplicate := authorities[canonical]; duplicate {
			return cutoverValidationError("duplicate canonical authority")
		}
		authorities[canonical] = authority
		if authority.WinnerCandidateID != "" {
			winner, ok := candidatesByID[authority.WinnerCandidateID]
			if !ok || winner.CanonicalTarget != canonical || winner.ConfigHash != authority.WinnerConfigHash || winner.Source != authority.WinnerSource {
				return cutoverValidationError("canonical authority winner is inconsistent")
			}
			if winner.Source == CutoverSourceModelsPricingConfig {
				for _, provenance := range authority.Provenance {
					if provenance.Source == CutoverSourceLocalOverride || provenance.Source == CutoverSourceAliasConflict {
						return cutoverValidationError("projection cannot win over existing local authority")
					}
				}
			}
		}
	}
	resolutions := make(map[string]PricingCutoverSourceConflictResolution, len(req.SourceConflictResolutions))
	for _, resolution := range req.SourceConflictResolutions {
		canonical := strings.TrimSpace(resolution.CanonicalTarget)
		winnerID := strings.TrimSpace(resolution.WinnerCandidateID)
		if canonical == "" || winnerID == "" || strings.TrimSpace(resolution.Reason) == "" {
			return cutoverValidationError("source conflict resolution is incomplete")
		}
		if _, duplicate := resolutions[canonical]; duplicate {
			return cutoverValidationError("duplicate source conflict resolution")
		}
		authority, ok := authorities[canonical]
		if !ok || !authority.RequiresExplicitSourceWinner {
			return cutoverValidationError("source resolution references an unknown or already-decided authority")
		}
		winner, ok := candidatesByID[winnerID]
		if !ok || winner.CanonicalTarget != canonical || winner.CompleteConfig == nil {
			return cutoverValidationError("source resolution winner is unknown or outside the canonical authority")
		}
		member := false
		for _, provenance := range authority.Provenance {
			if provenance.CandidateID == winnerID {
				member = true
				break
			}
		}
		if !member || isPricingCutoverOfficialSource(winner.Source) {
			return cutoverValidationError("source resolution winner is a loser or official fallback")
		}
		resolutions[canonical] = resolution
	}
	for canonical, authority := range authorities {
		_, resolved := resolutions[canonical]
		if authority.RequiresExplicitSourceWinner != resolved {
			if authority.RequiresExplicitSourceWinner {
				return cutoverValidationError("canonical source conflict requires explicit winner resolution")
			}
			return cutoverValidationError("unexpected source conflict resolution")
		}
	}
	return nil
}

func validatePricingCutoverBlockers(req *PricingCutoverApplyRequest, candidatesByID map[string]PricingCutoverCandidate) error {
	resolved := make(map[string]struct{}, len(req.AliasConflictResolutions))
	for _, resolution := range req.AliasConflictResolutions {
		resolved[strings.TrimSpace(resolution.CandidateID)] = struct{}{}
	}
	for id, candidate := range candidatesByID {
		if !candidate.Blocker {
			continue
		}
		if isUnequalAliasCandidate(candidate) {
			if _, ok := resolved[id]; ok {
				continue
			}
		}
		if candidate.Source == CutoverSourceModifierPolicy && candidate.ProposedAction == CutoverActionSeedPolicy && isCanonicalPricingCutoverHash(candidate.PolicyHash) {
			continue
		}
		return cutoverValidationError("manifest contains an unresolved blocker")
	}
	return nil
}

func isUnequalAliasCandidate(candidate PricingCutoverCandidate) bool {
	return candidate.Source == CutoverSourceAliasConflict && candidate.Reason == "alias_and_canonical_local_prices_differ"
}

func isEqualAliasCandidate(candidate PricingCutoverCandidate) bool {
	return candidate.Source == CutoverSourceAliasConflict && candidate.ProposedAction == CutoverActionCollapseAlias
}

func comparePricingCutoverCurrentState(req *PricingCutoverApplyRequest, current *PricingCutoverManifest) error {
	if current == nil {
		return fmt.Errorf("%w: current manifest missing", ErrPricingCutoverDryRunDrift)
	}
	if current.PricingRevision != req.ExpectedPricingRevision {
		return fmt.Errorf("%w: pricing revision changed", ErrPricingCutoverDryRunDrift)
	}
	if current.OfficialSnapshotID != req.ExpectedActiveSnapshotID {
		return fmt.Errorf("%w: active snapshot changed", ErrPricingCutoverDryRunDrift)
	}
	if current.ModifierPolicyHash != req.ExpectedModifierPolicyHash || current.ModifierPolicyVersion != req.ExpectedModifierPolicyVersion {
		return fmt.Errorf("%w: policy identity changed", ErrPricingCutoverDryRunDrift)
	}
	if current.Counts != req.ExpectedCounts {
		return fmt.Errorf("%w: inventory counts changed", ErrPricingCutoverDryRunDrift)
	}
	if current.SourceDBFingerprint != req.ExpectedPrimaryDBFingerprint {
		return fmt.Errorf("%w: primary fingerprint changed", ErrPricingCutoverDryRunDrift)
	}
	if current.LogDBFingerprint != req.ExpectedLogDBFingerprint {
		return fmt.Errorf("%w: LOG_DB fingerprint changed", ErrPricingCutoverDryRunDrift)
	}
	if current.ManifestHash != req.ManifestHash {
		return fmt.Errorf("%w: manifest content changed", ErrPricingCutoverDryRunDrift)
	}
	return nil
}

func loadBillingModifierPolicyCutoverTarget(policyKey string) (model.BillingModifierPolicyDocument, error) {
	if strings.TrimSpace(policyKey) != model.BillingModifierPolicyKeyDefault {
		return model.BillingModifierPolicyDocument{}, cutoverValidationError("unsupported billing modifier policy key")
	}
	var row model.BillingModifierPolicy
	err := model.DB.Where("policy_key = ?", policyKey).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return model.BuildBillingModifierMigrationTemplate(), nil
	}
	if err != nil {
		return model.BillingModifierPolicyDocument{}, err
	}
	var current model.BillingModifierPolicyDocument
	if err := common.UnmarshalJsonStr(row.PolicyJSON, &current); err != nil {
		return model.BillingModifierPolicyDocument{}, fmt.Errorf("decode billing modifier policy cutover target: %w", err)
	}
	upgraded, _, err := model.UpgradeBillingModifierPolicyTaskRatios(current)
	if err != nil {
		return model.BillingModifierPolicyDocument{}, err
	}
	return upgraded, nil
}

func buildPricingCutoverDryRunPlan(req *PricingCutoverApplyRequest, candidatesByID map[string]PricingCutoverCandidate, selectionsByID map[string]PricingCutoverCandidateSelection, evidence PricingCutoverLogEvidence) (*PricingCutoverDryRunPlan, error) {
	ids, selectionHash := pricingCutoverSelectionIdentity(req, candidatesByID)

	aliasByID := make(map[string]PricingCutoverAliasConflictResolution, len(req.AliasConflictResolutions))
	for _, resolution := range req.AliasConflictResolutions {
		aliasByID[resolution.CandidateID] = resolution
	}
	sourceByCanonical := make(map[string]PricingCutoverSourceConflictResolution, len(req.SourceConflictResolutions))
	resolvedSources := append([]PricingCutoverSourceConflictResolution(nil), req.SourceConflictResolutions...)
	sort.Slice(resolvedSources, func(i, j int) bool { return resolvedSources[i].CanonicalTarget < resolvedSources[j].CanonicalTarget })
	for _, resolution := range resolvedSources {
		sourceByCanonical[resolution.CanonicalTarget] = resolution
	}

	actions := make([]PricingCutoverPlannedAction, 0, len(req.Manifest.Authorities))
	aliases := make([]PricingCutoverPlannedAlias, 0)
	policies := make([]PricingCutoverPlannedPolicy, 0)
	taskCaptures := make([]model.PricingCutoverTaskCapture, 0)
	for _, id := range ids {
		candidate := candidatesByID[id]
		selection := selectionsByID[id]
		if candidate.Source == CutoverSourceAliasConflict {
			alias, err := buildPricingCutoverPlannedAlias(id, candidate, candidatesByID, aliasByID)
			if err != nil {
				return nil, err
			}
			aliases = append(aliases, alias)
		}
		if candidate.Source == CutoverSourceModifierPolicy {
			currentHash, err := hashCurrentPricingCutoverPolicyTx(model.DB, candidate.ModelName)
			if err != nil {
				return nil, err
			}
			policy := PricingCutoverPlannedPolicy{
				CandidateID: id, PolicyKey: candidate.ModelName, PolicyHash: candidate.PolicyHash,
				Version: req.ExpectedModifierPolicyVersion, Action: selection.Action,
				ExpectedCurrentPolicyHash: currentHash,
			}
			if selection.Action == CutoverActionSeedPolicy {
				doc, err := loadBillingModifierPolicyCutoverTarget(candidate.ModelName)
				if err != nil {
					return nil, err
				}
				payload, hash, err := model.MarshalBillingModifierPolicyDocument(doc)
				if err != nil || hash != candidate.PolicyHash {
					return nil, cutoverValidationError("seed policy document hash mismatch")
				}
				policy.SeedDocument = &doc
				policy.PolicyJSON = payload
			} else {
				var row model.BillingModifierPolicy
				if err := model.DB.Where("policy_key = ?", candidate.ModelName).First(&row).Error; err != nil {
					return nil, err
				}
				rawHash := sha256.Sum256([]byte(row.PolicyJSON))
				if strings.TrimSpace(row.PolicyHash) != candidate.PolicyHash || fmt.Sprintf("%x", rawHash) != candidate.PolicyHash {
					return nil, cutoverValidationError("stored policy JSON/hash mismatch")
				}
				policy.PolicyJSON = row.PolicyJSON
			}
			policies = append(policies, policy)
		}
		if candidate.Source == CutoverSourceUnfinishedTask {
			capture, err := buildPricingCutoverTaskCapture(candidate)
			if err != nil {
				return nil, err
			}
			taskCaptures = append(taskCaptures, capture)
		}
	}
	for _, authority := range req.Manifest.Authorities {
		winnerID := authority.WinnerCandidateID
		resolutionReason := ""
		if resolution, ok := sourceByCanonical[authority.CanonicalTarget]; ok {
			winnerID, resolutionReason = resolution.WinnerCandidateID, resolution.Reason
		}
		if winnerID == "" {
			// Unequal alias-local conflict is resolved by the pre-existing alias
			// decision, then represented by this one canonical action.
			for id, resolution := range aliasByID {
				candidate := candidatesByID[id]
				if candidate.CanonicalTarget != authority.CanonicalTarget {
					continue
				}
				winner, ok := findPricingCutoverConfigCandidate(resolution.WinnerModelName, candidatesByID)
				if ok {
					winnerID, resolutionReason = pricingCutoverCandidateIDMustFind(winner, candidatesByID), resolution.Reason
					break
				}
			}
		}
		winner, ok := candidatesByID[winnerID]
		if !ok || winner.CompleteConfig == nil {
			return nil, cutoverValidationError("canonical authority winner is missing")
		}
		currentHash, err := hashCurrentCanonicalConfigStateTx(model.DB, authority.CanonicalTarget, authority.Provenance)
		if err != nil {
			return nil, err
		}
		action := CutoverActionMaterializeLocal
		if isPricingCutoverOfficialSource(winner.Source) {
			action = CutoverActionKeepOfficial
		}
		actions = append(actions, PricingCutoverPlannedAction{
			CandidateID: winnerID, Source: winner.Source, ModelName: winner.ModelName,
			CanonicalTarget: authority.CanonicalTarget, Action: action,
			CompleteConfig: winner.CompleteConfig, ConfigHash: winner.ConfigHash, PolicyHash: winner.PolicyHash,
			AuthorityHash: authority.AuthorityHash, AuthorityProvenance: authority.Provenance,
			ExpectedCurrentConfigHash: currentHash, ResolutionReason: resolutionReason,
			ExpectedOldCount: winner.ExpectedOldCount, ExpectedOldRevision: winner.ExpectedOldRevision,
			TargetPricingRevision: winner.TargetPricingRevision,
		})
	}
	sort.Slice(actions, func(i, j int) bool { return actions[i].CanonicalTarget < actions[j].CanonicalTarget })
	actionsByCanonical := make(map[string]PricingCutoverPlannedAction, len(actions))
	for _, action := range actions {
		actionsByCanonical[action.CanonicalTarget] = action
	}
	var capturePolicy *PricingCutoverPlannedPolicy
	for i := range policies {
		if policies[i].PolicyKey == model.BillingModifierPolicyKeyDefault {
			capturePolicy = &policies[i]
			break
		}
	}
	if len(taskCaptures) > 0 && capturePolicy == nil {
		return nil, cutoverValidationError("unfinished task capture policy is missing")
	}
	for i := range taskCaptures {
		action, ok := actionsByCanonical[taskCaptures[i].CanonicalModelID]
		if !ok || action.CompleteConfig == nil {
			return nil, cutoverValidationError("unfinished task canonical action is missing")
		}
		configJSON, err := common.Marshal(action.CompleteConfig)
		if err != nil {
			return nil, err
		}
		configHash := sha256.Sum256(configJSON)
		if fmt.Sprintf("%x", configHash) != action.ConfigHash {
			return nil, cutoverValidationError("unfinished task canonical config JSON/hash mismatch")
		}
		authority := string(pricingruntime.AuthorityLocal)
		if action.Action == CutoverActionKeepOfficial {
			authority = string(pricingruntime.AuthorityOfficial)
		}
		taskCaptures[i].Authority = authority
		taskCaptures[i].ConfigJSON = string(configJSON)
		taskCaptures[i].ConfigHash = action.ConfigHash
		taskCaptures[i].PolicyKey = capturePolicy.PolicyKey
		taskCaptures[i].PolicyJSON = capturePolicy.PolicyJSON
		taskCaptures[i].PolicyHash = capturePolicy.PolicyHash
		taskCaptures[i].OfficialSnapshotID = req.Manifest.OfficialSnapshotID
		taskCaptures[i].ManifestHash = req.ManifestHash
	}

	evidencePayload, err := marshalStableJSON(evidence)
	if err != nil {
		return nil, err
	}
	evidenceSum := sha256.Sum256(evidencePayload)
	plan := &PricingCutoverDryRunPlan{
		SchemaVersion: PricingCutoverDryRunPlanSchemaV2,
		ManifestHash:  req.ManifestHash, SelectionHash: selectionHash,
		BackupReference: req.BackupReference, ConfirmationPhrase: req.ConfirmationPhrase,
		ConfirmationToken: req.ConfirmationToken, Actor: req.Actor, Reason: req.Reason,
		PrimaryDBFingerprint: req.ExpectedPrimaryDBFingerprint, LogDBFingerprint: req.ExpectedLogDBFingerprint,
		ExpectedCounts: req.ExpectedCounts, PricingRevision: req.ExpectedPricingRevision,
		ActiveSnapshotID: req.ExpectedActiveSnapshotID, ModifierPolicyHash: req.ExpectedModifierPolicyHash,
		ModifierPolicyVersion: req.ExpectedModifierPolicyVersion,
		Evidence:              evidence, EvidenceHash: fmt.Sprintf("%x", evidenceSum), Actions: actions,
		Aliases: aliases, Policies: policies, TaskCaptures: taskCaptures,
		SourceConflictResolutions: resolvedSources,
		Gates: []PricingCutoverDryRunGate{
			{Name: "request_and_manifest_schema", Passed: true}, {Name: "canonical_manifest_hash", Passed: true},
			{Name: "backup_confirmation_actor_reason", Passed: true}, {Name: "complete_candidate_selection", Passed: true},
			{Name: "alias_conflicts_resolved", Passed: true}, {Name: "source_conflicts_resolved", Passed: true},
			{Name: "one_action_per_canonical", Passed: true}, {Name: "no_blockers_or_unknown_usage", Passed: true},
			{Name: "primary_state_exact_match", Passed: true}, {Name: "log_evidence_exact_match", Passed: true},
		},
		RequiresFinalStateRecheck: true, RequiresFinalLogEvidenceRecheck: true,
	}
	planHash, err := hashPricingCutoverDryRunPlan(plan)
	if err != nil {
		return nil, err
	}
	plan.PlanHash = planHash
	return plan, nil
}

func pricingCutoverCandidateIDMustFind(candidate PricingCutoverCandidate, candidatesByID map[string]PricingCutoverCandidate) string {
	for id, item := range candidatesByID {
		if reflect.DeepEqual(item, candidate) {
			return id
		}
	}
	return ""
}

func buildPricingCutoverPlannedAlias(id string, candidate PricingCutoverCandidate, candidatesByID map[string]PricingCutoverCandidate, resolutions map[string]PricingCutoverAliasConflictResolution) (PricingCutoverPlannedAlias, error) {
	winner := candidate.ModelName
	reason := ""
	if candidate.Reason == "alias_local_price_equals_canonical" {
		winner = candidate.CanonicalTarget
	}
	if resolution, ok := resolutions[id]; ok {
		winner = resolution.WinnerModelName
		reason = resolution.Reason
	}
	winnerCandidate, ok := findPricingCutoverConfigCandidate(winner, candidatesByID)
	if !ok || winnerCandidate.CompleteConfig == nil {
		return PricingCutoverPlannedAlias{}, cutoverValidationError("alias winner has no complete config")
	}
	aliasHash, err := hashCurrentPricingCutoverAliasTx(model.DB, candidate.ModelName, candidate.CanonicalTarget)
	if err != nil {
		return PricingCutoverPlannedAlias{}, err
	}
	return PricingCutoverPlannedAlias{
		CandidateID: id, AliasModelName: candidate.ModelName, CanonicalModelName: candidate.CanonicalTarget,
		WinnerModelName: winner, Action: candidate.ProposedAction, CompleteConfig: winnerCandidate.CompleteConfig,
		ConfigHash: winnerCandidate.ConfigHash, ResolutionReason: reason, ExpectedCurrentAliasHash: aliasHash,
	}, nil
}

func findPricingCutoverConfigCandidate(modelName string, candidatesByID map[string]PricingCutoverCandidate) (PricingCutoverCandidate, bool) {
	matches := make([]PricingCutoverCandidate, 0)
	for _, candidate := range candidatesByID {
		if candidate.ModelName == modelName && candidate.CompleteConfig != nil &&
			(candidate.Source == CutoverSourceLocalOverride || candidate.Source == CutoverSourceAliasConflict || candidate.Source == CutoverSourceModelsPricingConfig) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return PricingCutoverCandidate{}, false
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Source != matches[j].Source {
			return matches[i].Source < matches[j].Source
		}
		return matches[i].ConfigHash < matches[j].ConfigHash
	})
	return matches[0], true
}

func buildPricingCutoverTaskCapture(candidate PricingCutoverCandidate) (model.PricingCutoverTaskCapture, error) {
	match := pricingCutoverTaskIDPattern.FindStringSubmatch(candidate.Reason)
	if len(match) != 2 {
		return model.PricingCutoverTaskCapture{}, cutoverValidationError("unfinished task target lacks row identity")
	}
	var taskRowID int64
	if _, err := fmt.Sscanf(match[1], "%d", &taskRowID); err != nil || taskRowID <= 0 {
		return model.PricingCutoverTaskCapture{}, cutoverValidationError("unfinished task target row identity is invalid")
	}
	var task model.Task
	if model.DB == nil || model.DB.Where("id = ?", taskRowID).First(&task).Error != nil {
		return model.PricingCutoverTaskCapture{}, fmt.Errorf("%w: unfinished task target changed", ErrPricingCutoverDryRunDrift)
	}
	taskHash, err := hashCurrentPricingCutoverTask(task)
	if err != nil {
		return model.PricingCutoverTaskCapture{}, err
	}
	requested := strings.TrimSpace(candidate.ModelName)
	origin := requested
	if bc := task.PrivateData.BillingContext; bc != nil {
		if value := strings.TrimSpace(bc.RequestedModelID); value != "" {
			requested = value
		}
		if value := strings.TrimSpace(bc.OriginModelName); value != "" {
			origin = value
		}
	}
	return model.PricingCutoverTaskCapture{
		TaskRowID: task.ID, TaskID: task.TaskID, ModelName: candidate.ModelName,
		RequestedModelID: requested, OriginModelName: origin,
		CanonicalModelID: candidate.CanonicalTarget, ConfigHash: candidate.ConfigHash,
		PolicyHash: candidate.PolicyHash, PricingRevision: candidate.TargetPricingRevision,
		ExpectedTaskHash: taskHash,
	}, nil
}

type pricingCutoverConfigHashState struct {
	Config     model.ModelPricingConfig `json:"config"`
	ConfigHash string                   `json:"config_hash"`
}

func hashCurrentCanonicalConfigStateTx(tx *gorm.DB, canonical string, provenance []PricingCutoverAuthorityProvenance) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("database is not initialized")
	}
	type sourceRow struct {
		CandidateID    string `json:"candidate_id"`
		Source         string `json:"source"`
		ModelName      string `json:"model_name"`
		SourceRecordID string `json:"source_record_id,omitempty"`
		ContentHash    string `json:"content_hash"`
	}
	rows := make([]sourceRow, 0, len(provenance))
	for _, item := range provenance {
		var current any
		switch item.Source {
		case CutoverSourceLocalOverride, CutoverSourceAliasConflict:
			var row model.ModelPricingOverride
			if err := tx.Where("model_name = ?", item.ModelName).First(&row).Error; err != nil {
				return "", err
			}
			current = struct {
				ModelName     string `json:"model_name"`
				PricingConfig string `json:"pricing_config"`
				ConfigHash    string `json:"config_hash"`
				Origin        string `json:"origin"`
				ChannelID     *int   `json:"channel_id"`
				CandidateHash string `json:"candidate_hash"`
				Version       int64  `json:"version"`
			}{row.ModelName, row.PricingConfig, row.ConfigHash, row.Origin, row.ChannelID, row.CandidateHash, row.Version}
		case CutoverSourceModelsPricingConfig:
			var row model.Model
			if err := tx.Where("model_name = ?", item.ModelName).First(&row).Error; err != nil {
				return "", err
			}
			current = struct {
				ModelName     string `json:"model_name"`
				PricingConfig string `json:"pricing_config"`
				Status        int    `json:"status"`
				SyncOfficial  int    `json:"sync_official"`
				NameRule      int    `json:"name_rule"`
			}{row.ModelName, row.PricingConfig, row.Status, row.SyncOfficial, row.NameRule}
		case CutoverSourceChannelImport:
			var row model.ChannelPricingImportCandidate
			if err := tx.Where("candidate_id = ?", item.SourceRecordID).First(&row).Error; err != nil {
				return "", err
			}
			current = struct {
				CandidateID           string `json:"candidate_id"`
				ChannelID             int    `json:"channel_id"`
				CandidateHash         string `json:"candidate_hash"`
				PayloadJSON           string `json:"payload_json"`
				ObservedAuthorityJSON string `json:"observed_authority_json"`
				ExpiresAt             int64  `json:"expires_at"`
			}{row.CandidateID, row.ChannelID, row.CandidateHash, row.PayloadJSON, row.ObservedAuthorityJSON, row.ExpiresAt}
		case CutoverSourceOfficialFresh, CutoverSourceOfficialStale:
			var row model.OfficialModelPrice
			if err := tx.Where("active = ? AND model_name = ?", true, item.ModelName).Order("snapshot_id ASC, provider ASC, id ASC").First(&row).Error; err != nil {
				return "", err
			}
			current = row
		case CutoverSourceTaskPricePatch, CutoverSourceTaskPerCall:
			cfg, hash, ok := derivePerCallCompleteTarget(item.ModelName)
			if !ok {
				return "", fmt.Errorf("current task price source missing for %s", item.ModelName)
			}
			current = pricingCutoverConfigHashState{Config: cfg, ConfigHash: hash}
		case CutoverSourceLegacyOption, CutoverSourceFallbackOnly:
			cfg, ok := lookupLegacyComplete(item.ModelName)
			if !ok {
				return "", fmt.Errorf("current legacy price source missing for %s", item.ModelName)
			}
			hash, err := model.ModelPricingConfigHash(cfg)
			if err != nil {
				return "", err
			}
			current = pricingCutoverConfigHashState{Config: cfg, ConfigHash: hash}
		case CutoverSourceImplicit37_5:
			cfg, hash, err := deriveImplicit37_5CompleteTarget(item.ModelName)
			if err != nil {
				return "", err
			}
			current = pricingCutoverConfigHashState{Config: cfg, ConfigHash: hash}
		default:
			return "", fmt.Errorf("unsupported canonical provenance source %s", item.Source)
		}
		hash, err := hashPricingCutoverContent(current)
		if err != nil {
			return "", err
		}
		rows = append(rows, sourceRow{item.CandidateID, item.Source, item.ModelName, item.SourceRecordID, hash})
	}
	return hashPricingCutoverContent(struct {
		Canonical string      `json:"canonical"`
		Rows      []sourceRow `json:"rows"`
	}{canonical, rows})
}

func hashCurrentPricingCutoverAliasTx(tx *gorm.DB, alias, canonical string) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("database is not initialized")
	}
	var aliases []model.CatalogModelAlias
	if err := tx.Where("normalized_expression IN ? OR canonical_model_id IN ?", []string{alias, canonical}, []string{alias, canonical}).
		Order("snapshot_id ASC, normalized_expression ASC, match_kind ASC, precedence DESC, id ASC").Find(&aliases).Error; err != nil {
		return "", err
	}
	var overrides []model.ModelPricingOverride
	if err := tx.Where("model_name IN ?", []string{alias, canonical}).Order("model_name ASC, id ASC").Find(&overrides).Error; err != nil {
		return "", err
	}
	return hashPricingCutoverContent(struct {
		Alias     string                       `json:"alias"`
		Canonical string                       `json:"canonical"`
		Aliases   []model.CatalogModelAlias    `json:"aliases"`
		Overrides []model.ModelPricingOverride `json:"overrides"`
	}{alias, canonical, aliases, overrides})
}

func hashCurrentPricingCutoverPolicyTx(tx *gorm.DB, key string) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("database is not initialized")
	}
	var row model.BillingModifierPolicy
	err := tx.Where("policy_key = ?", key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return hashPricingCutoverContent(struct {
			PolicyKey string `json:"policy_key"`
			Missing   bool   `json:"missing"`
		}{key, true})
	}
	if err != nil {
		return "", err
	}
	return hashPricingCutoverContent(struct {
		PolicyKey     string `json:"policy_key"`
		SchemaVersion int    `json:"schema_version"`
		PolicyJSON    string `json:"policy_json"`
		PolicyHash    string `json:"policy_hash"`
		Version       int64  `json:"version"`
	}{row.PolicyKey, row.SchemaVersion, row.PolicyJSON, row.PolicyHash, row.Version})
}

func hashCurrentPricingCutoverTask(task model.Task) (string, error) {
	return hashPricingCutoverContent(struct {
		ID             int64                     `json:"id"`
		TaskID         string                    `json:"task_id"`
		PrivateData    model.TaskPrivateData     `json:"private_data"`
		BillingContext *model.TaskBillingContext `json:"billing_context"`
		Model          string                    `json:"model"`
		Status         model.TaskStatus          `json:"status"`
		Platform       constant.TaskPlatform     `json:"platform"`
	}{task.ID, task.TaskID, task.PrivateData, task.PrivateData.BillingContext, pricingCutoverTaskModelName(task), task.Status, task.Platform})
}

func pricingCutoverTaskModelName(task model.Task) string {
	name := strings.TrimSpace(task.Properties.OriginModelName)
	if name == "" {
		name = strings.TrimSpace(task.Properties.UpstreamModelName)
	}
	if name == "" && task.PrivateData.BillingContext != nil {
		name = strings.TrimSpace(task.PrivateData.BillingContext.OriginModelName)
	}
	return name
}

func hashPricingCutoverDryRunPlan(plan *PricingCutoverDryRunPlan) (string, error) {
	clone := *plan
	clone.PlanHash = ""
	payload, err := common.Marshal(&clone)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum), nil
}

func isCanonicalPricingCutoverHash(value string) bool {
	return pricingCutoverCanonicalHashPattern.MatchString(value)
}

func cutoverValidationError(detail string) error {
	return fmt.Errorf("%w: %s", ErrPricingCutoverDryRunValidation, detail)
}

// readPricingCutoverRuntimeStateReadOnly deliberately avoids model.GetPricingRuntimeState,
// whose legacy compatibility path can mirror an option. Inventory and dry-run are
// forbidden from creating/backfilling the singleton or writing that mirror.
func readPricingCutoverRuntimeStateReadOnly() (*model.PricingRuntimeState, error) {
	if model.DB == nil {
		return nil, fmt.Errorf("database is not initialized")
	}
	var state model.PricingRuntimeState
	if err := model.DB.Where("id = ?", model.PricingRuntimeStateSingletonID).First(&state).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("pricing runtime state is missing")
		}
		return nil, fmt.Errorf("pricing runtime state read failed")
	}
	return &state, nil
}

func loadActiveOfficialPricingRowsReadOnly(snapshotID string) ([]model.OfficialModelPrice, error) {
	if model.DB == nil {
		return nil, fmt.Errorf("database is not initialized")
	}
	var rows []model.OfficialModelPrice
	if snapshotID != "" {
		if err := model.DB.Where("snapshot_id = ?", snapshotID).Find(&rows).Error; err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			return rows, nil
		}
	}
	if err := model.DB.Where("active = ?", true).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// PricingCutoverPublisher atomically publishes one fully built immutable pricing generation.
type PricingCutoverPublisher interface {
	Publish(context.Context, *pricingruntime.PricingGeneration) error
}

type defaultPricingCutoverPublisher struct{}

func (defaultPricingCutoverPublisher) Publish(_ context.Context, gen *pricingruntime.PricingGeneration) error {
	return model.PublishOnlyShadowPricingGeneration(gen)
}

var (
	ErrPricingCutoverPublishPending = errors.New("pricing cutover committed; immutable generation publish pending recovery")

	pricingCutoverPublisher                  PricingCutoverPublisher = defaultPricingCutoverPublisher{}
	pricingCutoverBeforePrimaryTxTestHook    func()
	pricingCutoverTxFailureTestHook          func(int) error
	pricingCutoverRecoveryAfterBuildTestHook func(model.AppliedPricingManifest)
	pricingCutoverDirectAfterBuildTestHook   func(model.AppliedPricingManifest)
	pricingCutoverPrimaryTxActiveTestHook    func(bool)
)

// PricingCutoverApplyResult reports the durable primary commit and publication state.
type PricingCutoverApplyResult struct {
	Applied        *model.AppliedPricingManifest `json:"applied"`
	Published      bool                          `json:"published"`
	PublishPending bool                          `json:"publish_pending"`
	RolledBack     bool                          `json:"rolled_back"`
}

// PricingCutoverRollbackRequest authorizes exact restoration of one applied manifest.
type PricingCutoverRollbackRequest struct {
	ManifestHash            string                               `json:"manifest_hash"`
	SelectionHash           string                               `json:"selection_hash"`
	BackupReference         string                               `json:"backup_reference"`
	ConfirmationPhrase      string                               `json:"confirmation_phrase"`
	ConfirmationToken       string                               `json:"confirmation_token"`
	Actor                   string                               `json:"actor"`
	Reason                  string                               `json:"reason"`
	ExpectedCurrentRevision int64                                `json:"expected_current_revision"`
	LogEvidenceExpectation  PricingCutoverLogEvidenceExpectation `json:"log_evidence_expectation"`
}

type pricingCutoverStoredEvidence struct {
	model.PricingCutoverApplyEvidence
	PlanHash                string                     `json:"plan_hash"`
	InitialEvidence         PricingCutoverLogEvidence  `json:"initial_evidence"`
	FinalEvidence           PricingCutoverLogEvidence  `json:"final_evidence"`
	UsageFence              *PricingUsageFenceHandle   `json:"usage_fence,omitempty"`
	RollbackUsageFence      *PricingUsageFenceHandle   `json:"rollback_usage_fence,omitempty"`
	RollbackInitialEvidence *PricingCutoverLogEvidence `json:"rollback_initial_evidence,omitempty"`
	RollbackFinalEvidence   *PricingCutoverLogEvidence `json:"rollback_final_evidence,omitempty"`
	RollbackActor           string                     `json:"rollback_actor,omitempty"`
	RollbackReason          string                     `json:"rollback_reason,omitempty"`
}

type pricingCutoverForbiddenCounts struct {
	Tables             map[string]int64
	NonTargetOverrides int64
}

// ApplyPricingCutover consumes the exact approved dry-run plan, commits all
// canonical local/policy/task changes atomically, then publishes the committed generation.
func ApplyPricingCutover(ctx context.Context, req *PricingCutoverApplyRequest, approved *PricingCutoverDryRunPlan, provider LogEvidenceProvider) (*PricingCutoverApplyResult, error) {
	if err := model.RequirePricingCutoverApplySchema(); err != nil {
		return nil, err
	}
	if err := validatePricingCutoverApprovedPlan(req, approved); err != nil {
		return nil, err
	}
	if existing, err := pricingCutoverIdempotentResult(req.ManifestHash, approved.SelectionHash, approved.PlanHash); err != nil || existing != nil {
		return existing, err
	}
	if provider == nil {
		return nil, cutoverValidationError("log evidence provider is required")
	}

	leaseOwner, err := newPricingCutoverLeaseOwner(req.Actor, approved.PlanHash)
	if err != nil {
		return nil, err
	}
	lease, err := model.AcquirePricingMaintenanceLease(leaseOwner, model.PricingMaintenancePurposeCutover, req.Reason, model.PricingMaintenanceLeaseDefaultTTLSeconds)
	if err != nil {
		return nil, err
	}
	defer func(owner, token string) { _ = model.ReleasePricingMaintenanceLease(owner, token) }(lease.Owner, lease.LeaseToken)

	initialPlan, err := DryRunPricingCutover(ctx, req, provider)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(initialPlan, approved) {
		return nil, fmt.Errorf("%w: approved plan differs from exact initial replan", model.ErrPricingCutoverManifestDrift)
	}

	usageFence, releaseUsageFence, err := acquirePricingCutoverUsageFence(ctx, provider, approved.Evidence.QuiescenceMode, leaseOwner, approved.PricingRevision)
	if err != nil {
		return nil, err
	}
	defer func() { _ = releaseUsageFence() }()

	finalManifest, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: final manifest unavailable", model.ErrPricingCutoverManifestDrift)
	}
	if err := comparePricingCutoverCurrentState(req, finalManifest); err != nil {
		return nil, err
	}
	finalEvidence, err := sampleExactPricingCutoverEvidence(ctx, provider, approved.Evidence)
	if err != nil {
		return nil, err
	}
	if pricingCutoverBeforePrimaryTxTestHook != nil {
		pricingCutoverBeforePrimaryTxTestHook()
	}

	if err := renewPricingCutoverUsageFence(usageFence); err != nil {
		return nil, err
	}

	var committed *model.AppliedPricingManifest
	var existingResult *PricingCutoverApplyResult
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		if pricingCutoverPrimaryTxActiveTestHook != nil {
			pricingCutoverPrimaryTxActiveTestHook(true)
			defer pricingCutoverPrimaryTxActiveTestHook(false)
		}
		if err := model.LockPricingRuntimeAuthorityTx(tx, "pricing_cutover_apply"); err != nil {
			return err
		}
		if err := validatePricingCutoverLeaseTx(tx, lease); err != nil {
			return err
		}
		if err := validatePricingCutoverUsageFenceTx(tx, usageFence); err != nil {
			return err
		}
		if existing, err := pricingCutoverIdempotentResultTx(tx, req.ManifestHash, approved.SelectionHash, approved.PlanHash); err != nil || existing != nil {
			existingResult = existing
			return err
		}

		var state model.PricingRuntimeState
		if err := tx.Where("id = ?", model.PricingRuntimeStateSingletonID).First(&state).Error; err != nil {
			return err
		}
		if state.Revision != approved.PricingRevision || strings.TrimSpace(state.ActiveOfficialSnapshotID) != strings.TrimSpace(approved.ActiveSnapshotID) {
			return fmt.Errorf("%w: runtime authority changed", model.ErrPricingCutoverManifestDrift)
		}
		fingerprint, err := fingerprintPrimaryDB(tx, state.Revision)
		if err != nil {
			return err
		}
		if fingerprint != approved.PrimaryDBFingerprint {
			return fmt.Errorf("%w: primary fingerprint changed inside transaction", model.ErrPricingCutoverManifestDrift)
		}
		if err := validatePricingCutoverActionStateTx(tx, req, approved); err != nil {
			return err
		}

		targets := pricingCutoverTargetNames(approved)
		before, err := capturePricingCutoverForbiddenCounts(tx, targets)
		if err != nil {
			return err
		}
		overrides, err := model.CaptureOverridesSnapshotTx(tx)
		if err != nil {
			return err
		}
		policies, err := model.CapturePoliciesSnapshotTx(tx)
		if err != nil {
			return err
		}
		targetRevision := approved.PricingRevision + 1
		taskCaptures, err := capturePricingCutoverTasksTx(tx, approved.TaskCaptures, targetRevision)
		if err != nil {
			return err
		}
		snapshot := model.PricingCutoverRollbackSnapshot{
			PricingRevision: approved.PricingRevision, OfficialSnapshotID: approved.ActiveSnapshotID,
			Overrides: overrides, Policies: policies, TaskCaptures: taskCaptures,
			DeletedAliasKeys: pricingCutoverDeletedAliases(approved), MaterializedModels: pricingCutoverMaterializedModels(approved),
			PointerProvenance:   fmt.Sprintf("runtime_state:%d:%s", approved.PricingRevision, approved.ActiveSnapshotID),
			PolicyRevisionsNote: "immutable policy revision audits are append-only; rollback restores live policy rows exactly",
		}
		rollbackJSON, err := model.MarshalRollbackSnapshot(snapshot)
		if err != nil {
			return err
		}
		storedEvidence := pricingCutoverStoredEvidence{
			PricingCutoverApplyEvidence: model.PricingCutoverApplyEvidence{
				BackupReference: approved.BackupReference, ConfirmationPhrase: approved.ConfirmationPhrase,
				ConfirmationToken: approved.ConfirmationToken, QuiescenceMode: finalEvidence.QuiescenceMode,
				UsageIndexFingerprint: finalEvidence.UsageIndexFingerprint, LogWatermark: finalEvidence.Watermark,
				LogFingerprintBefore: initialPlan.Evidence.Fingerprint, LogFingerprintFinal: finalEvidence.Fingerprint,
				PrimaryFingerprint: fingerprint, LeaseOwner: lease.Owner, LeaseToken: lease.LeaseToken,
				Actor: approved.Actor, Reason: approved.Reason,
			},
			PlanHash: approved.PlanHash, InitialEvidence: initialPlan.Evidence, FinalEvidence: finalEvidence,
			UsageFence: usageFence,
		}
		evidenceJSON, err := common.Marshal(storedEvidence)
		if err != nil {
			return err
		}
		countsJSON, err := common.Marshal(approved.ExpectedCounts)
		if err != nil {
			return err
		}
		applied := &model.AppliedPricingManifest{
			ManifestHash: approved.ManifestHash, SchemaVersion: approved.SchemaVersion,
			BackupReference: approved.BackupReference, SelectionHash: approved.SelectionHash,
			Status: model.AppliedPricingManifestStatusPrepared, Actor: approved.Actor, Reason: approved.Reason,
			EvidenceJSON: string(evidenceJSON), CountsJSON: string(countsJSON), RollbackSnapshotJSON: model.PricingCutoverRollbackSnapshotJSON(rollbackJSON),
			SourceDBFingerprint: approved.PrimaryDBFingerprint, LogDBFingerprint: approved.LogDBFingerprint,
			ExpectedPricingRevision: approved.PricingRevision, OfficialSnapshotID: approved.ActiveSnapshotID,
		}
		if err := tx.Create(applied).Error; err != nil {
			return err
		}

		for index, action := range approved.Actions {
			if err := applyPricingCutoverActionTx(tx, action, approved.Actor, targetRevision); err != nil {
				return err
			}
			if pricingCutoverTxFailureTestHook != nil {
				if err := pricingCutoverTxFailureTestHook(index); err != nil {
					return err
				}
			}
		}
		for _, alias := range approved.Aliases {
			if err := applyPricingCutoverAliasTx(tx, alias, approved.Actor, targetRevision); err != nil {
				return err
			}
		}
		for _, policy := range approved.Policies {
			if policy.Action == CutoverActionSeedPolicy {
				if policy.SeedDocument == nil {
					return fmt.Errorf("%w: seed policy document missing", model.ErrPricingCutoverManifestDrift)
				}
				written, err := model.UpsertBillingModifierPolicyForCutoverTx(tx, *policy.SeedDocument, approved.Actor, targetRevision)
				if err != nil {
					return err
				}
				if written.PolicyHash != policy.PolicyHash || written.PolicyJSON != policy.PolicyJSON {
					return fmt.Errorf("%w: seeded policy content changed", model.ErrPricingCutoverManifestDrift)
				}
			}
		}
		generationInputsHash, err := model.BuildPricingCutoverGenerationInputsHashTx(tx, targetRevision, approved.ActiveSnapshotID)
		if err != nil {
			return err
		}
		for i := range taskCaptures {
			taskCaptures[i].PricingRevision = targetRevision
			taskCaptures[i].OfficialSnapshotID = approved.ActiveSnapshotID
			taskCaptures[i].GenerationInputsHash = generationInputsHash
			taskCaptures[i].ManifestHash = approved.ManifestHash
		}
		snapshot.TaskCaptures = taskCaptures
		rollbackJSON, err = model.MarshalRollbackSnapshot(snapshot)
		if err != nil {
			return err
		}
		if err := tx.Model(applied).Update("rollback_snapshot_json", model.PricingCutoverRollbackSnapshotJSON(rollbackJSON)).Error; err != nil {
			return err
		}
		applied.RollbackSnapshotJSON = model.PricingCutoverRollbackSnapshotJSON(rollbackJSON)
		for _, capture := range taskCaptures {
			if err := model.ApplyTaskSettlementCaptureTx(tx, capture); err != nil {
				return err
			}
		}
		newRevision, err := model.BumpPricingRuntimeRevisionTx(tx)
		if err != nil {
			return err
		}
		if newRevision != targetRevision {
			return fmt.Errorf("%w: runtime revision did not advance exactly once", model.ErrPricingCutoverManifestDrift)
		}
		after, err := capturePricingCutoverForbiddenCounts(tx, targets)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(before, after) {
			return fmt.Errorf("%w: forbidden table or non-target pricing counts changed", model.ErrPricingCutoverManifestDrift)
		}
		now := common.GetTimestamp()
		if err := tx.Model(applied).Updates(map[string]any{
			"status":                     model.AppliedPricingManifestStatusCommittedPublishPending,
			"committed_pricing_revision": newRevision, "updated_at": now,
		}).Error; err != nil {
			return err
		}
		applied.Status = model.AppliedPricingManifestStatusCommittedPublishPending
		applied.CommittedPricingRevision = newRevision
		applied.UpdatedAt = now
		committed = applied
		return nil
	})
	if err != nil {
		return nil, err
	}
	if existingResult != nil {
		return existingResult, nil
	}
	return publishPricingCutoverCommit(ctx, committed)
}

// RecoverPendingPricingCutovers publishes exact committed generations only.
// It never acquires a lease, samples LOG_DB, reapplies rows, or bumps revision.
func RecoverPendingPricingCutovers(ctx context.Context) (int, error) {
	if err := model.RequirePricingCutoverApplySchema(); err != nil {
		return 0, err
	}
	rows, err := model.ListCommittedPublishPendingAppliedManifests(50)
	if err != nil {
		return 0, err
	}
	recovered := 0
	var errs []error
	for _, row := range rows {
		match, state, err := pricingCutoverActiveMatches(&row)
		if err != nil {
			errs = append(errs, fmt.Errorf("manifest %s active precheck: %w", row.ManifestHash, err))
			continue
		}
		if !match {
			if err := markPricingCutoverSuperseded(&row, state); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		loaded := pricingruntime.Global.Load()
		if loaded != nil && loaded.Revision == row.CommittedPricingRevision && strings.TrimSpace(loaded.OfficialSnapshotID) == strings.TrimSpace(row.OfficialSnapshotID) {
			if err := model.MarkAppliedPricingManifestPublishResult(row.ManifestHash, true, ""); err != nil {
				errs = append(errs, err)
				continue
			}
			recovered++
			continue
		}
		if pricingruntime.Global.LoadedRevision() > row.CommittedPricingRevision {
			errs = append(errs, fmt.Errorf("manifest %s refuses memory revision downgrade", row.ManifestHash))
			continue
		}
		gen, err := model.BuildShadowPricingGenerationExact(row.CommittedPricingRevision, row.OfficialSnapshotID)
		if err != nil {
			errs = append(errs, fmt.Errorf("manifest %s exact generation build: %w", row.ManifestHash, err))
			continue
		}
		if pricingCutoverRecoveryAfterBuildTestHook != nil {
			pricingCutoverRecoveryAfterBuildTestHook(row)
		}
		match, state, err = pricingCutoverActiveMatches(&row)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !match {
			if err := markPricingCutoverSuperseded(&row, state); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := pricingCutoverPublisher.Publish(ctx, gen); err != nil {
			_ = model.MarkAppliedPricingManifestPublishResult(row.ManifestHash, false, err.Error())
			errs = append(errs, fmt.Errorf("manifest %s publish: %w", row.ManifestHash, err))
			continue
		}
		if err := model.MarkAppliedPricingManifestPublishResult(row.ManifestHash, true, ""); err != nil {
			errs = append(errs, err)
			continue
		}
		recovered++
	}
	return recovered, errors.Join(errs...)
}

// RollbackPricingCutover restores the exact pre-apply local, policy, task, and
// active pointer state under a strictly larger pricing revision, then publishes it.
func RollbackPricingCutover(ctx context.Context, req PricingCutoverRollbackRequest, provider LogEvidenceProvider) (*PricingCutoverApplyResult, error) {
	if err := model.RequirePricingCutoverApplySchema(); err != nil {
		return nil, err
	}
	if err := validatePricingCutoverRollbackRequest(req); err != nil {
		return nil, err
	}
	applied, err := model.GetAppliedPricingManifestByHash(req.ManifestHash)
	if err != nil {
		return nil, err
	}
	if applied.SelectionHash != req.SelectionHash || applied.BackupReference != req.BackupReference {
		return nil, fmt.Errorf("%w: manifest selection or backup reference mismatch", model.ErrPricingCutoverRollback)
	}
	if applied.Status == model.AppliedPricingManifestStatusRolledBack {
		return &PricingCutoverApplyResult{Applied: applied, Published: true, RolledBack: true}, nil
	}
	if applied.Status == model.AppliedPricingManifestStatusRollbackPublishPending {
		return &PricingCutoverApplyResult{Applied: applied, PublishPending: true, RolledBack: true}, fmt.Errorf("%w: manifest=%s revision=%d", ErrPricingCutoverPublishPending, applied.ManifestHash, applied.CommittedPricingRevision)
	}
	if applied.Status != model.AppliedPricingManifestStatusSucceeded && applied.Status != model.AppliedPricingManifestStatusCommittedPublishPending {
		return nil, fmt.Errorf("%w: status=%s", model.ErrPricingCutoverRollback, applied.Status)
	}
	if provider == nil {
		return nil, fmt.Errorf("%w: log evidence provider is required", model.ErrPricingCutoverRollback)
	}
	leaseOwner, err := newPricingCutoverLeaseOwner(req.Actor, req.ManifestHash+req.ConfirmationToken)
	if err != nil {
		return nil, err
	}
	lease, err := model.AcquirePricingMaintenanceLease(leaseOwner, model.PricingMaintenancePurposeCutover, req.Reason, model.PricingMaintenanceLeaseDefaultTTLSeconds)
	if err != nil {
		return nil, err
	}
	defer func(owner, token string) { _ = model.ReleasePricingMaintenanceLease(owner, token) }(lease.Owner, lease.LeaseToken)
	initialEvidence, err := sampleExactPricingCutoverEvidence(ctx, provider, rollbackExpectationEvidence(req.LogEvidenceExpectation))
	if err != nil {
		return nil, err
	}
	usageFence, releaseUsageFence, err := acquirePricingCutoverUsageFence(ctx, provider, req.LogEvidenceExpectation.QuiescenceMode, leaseOwner, req.ExpectedCurrentRevision)
	if err != nil {
		return nil, err
	}
	defer func() { _ = releaseUsageFence() }()
	finalEvidence, err := sampleExactPricingCutoverEvidence(ctx, provider, initialEvidence)
	if err != nil {
		return nil, err
	}
	if pricingCutoverBeforePrimaryTxTestHook != nil {
		pricingCutoverBeforePrimaryTxTestHook()
	}

	if err := renewPricingCutoverUsageFence(usageFence); err != nil {
		return nil, err
	}

	var rolledBack *model.AppliedPricingManifest
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		if pricingCutoverPrimaryTxActiveTestHook != nil {
			pricingCutoverPrimaryTxActiveTestHook(true)
			defer pricingCutoverPrimaryTxActiveTestHook(false)
		}
		if err := model.LockPricingRuntimeAuthorityTx(tx, "pricing_cutover_rollback"); err != nil {
			return err
		}
		if err := validatePricingCutoverLeaseTx(tx, lease); err != nil {
			return err
		}
		if err := validatePricingCutoverUsageFenceTx(tx, usageFence); err != nil {
			return err
		}
		var current model.AppliedPricingManifest
		if err := tx.Where("id = ?", applied.ID).First(&current).Error; err != nil {
			return err
		}
		if current.Status == model.AppliedPricingManifestStatusRolledBack {
			rolledBack = &current
			return nil
		}
		if current.Status != applied.Status || current.SelectionHash != req.SelectionHash || current.BackupReference != req.BackupReference {
			return fmt.Errorf("%w: applied record changed", model.ErrPricingCutoverRollback)
		}
		var state model.PricingRuntimeState
		if err := tx.Where("id = ?", model.PricingRuntimeStateSingletonID).First(&state).Error; err != nil {
			return err
		}
		if state.Revision != req.ExpectedCurrentRevision || state.Revision != current.CommittedPricingRevision ||
			strings.TrimSpace(state.ActiveOfficialSnapshotID) != strings.TrimSpace(current.OfficialSnapshotID) {
			return fmt.Errorf("%w: current runtime revision or pointer changed", model.ErrPricingCutoverRollback)
		}
		snapshot, err := model.UnmarshalRollbackSnapshot(string(current.RollbackSnapshotJSON))
		if err != nil {
			return err
		}
		before, err := capturePricingCutoverForbiddenCounts(tx, pricingCutoverRollbackTargetNames(snapshot))
		if err != nil {
			return err
		}
		targetRevision := state.Revision + 1
		if err := model.RestoreOverridesSnapshotTx(tx, snapshot.Overrides, req.Actor, targetRevision); err != nil {
			return err
		}
		if err := model.RestorePoliciesSnapshotTx(tx, snapshot.Policies, req.Actor, targetRevision); err != nil {
			return err
		}
		for _, capture := range snapshot.TaskCaptures {
			if err := model.RestoreTaskBillingContextTx(tx, capture.TaskRowID, capture.PreviousBillingJSON); err != nil {
				return err
			}
		}
		if err := tx.Model(&model.PricingRuntimeState{}).Where("id = ?", model.PricingRuntimeStateSingletonID).
			Update("active_official_snapshot_id", snapshot.OfficialSnapshotID).Error; err != nil {
			return err
		}
		newRevision, err := model.BumpPricingRuntimeRevisionTx(tx)
		if err != nil {
			return err
		}
		if newRevision != targetRevision || newRevision <= current.CommittedPricingRevision {
			return fmt.Errorf("%w: rollback revision did not strictly increase", model.ErrPricingCutoverRollback)
		}
		after, err := capturePricingCutoverForbiddenCounts(tx, pricingCutoverRollbackTargetNames(snapshot))
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(before.Tables, after.Tables) || before.NonTargetOverrides != after.NonTargetOverrides {
			return fmt.Errorf("%w: forbidden counts changed during rollback", model.ErrPricingCutoverRollback)
		}
		var storedEvidence pricingCutoverStoredEvidence
		if err := common.Unmarshal([]byte(current.EvidenceJSON), &storedEvidence); err != nil {
			return err
		}
		storedEvidence.RollbackInitialEvidence = &initialEvidence
		storedEvidence.RollbackFinalEvidence = &finalEvidence
		storedEvidence.RollbackUsageFence = usageFence
		storedEvidence.RollbackActor = strings.TrimSpace(req.Actor)
		storedEvidence.RollbackReason = strings.TrimSpace(req.Reason)
		rollbackEvidenceJSON, err := common.Marshal(storedEvidence)
		if err != nil {
			return err
		}
		now := common.GetTimestamp()
		if err := tx.Model(&current).Updates(map[string]any{
			"status":                     model.AppliedPricingManifestStatusRollbackPublishPending,
			"committed_pricing_revision": newRevision, "official_snapshot_id": snapshot.OfficialSnapshotID,
			"publish_error": "", "rolled_back_by_manifest_id": current.ID,
			"actor": strings.TrimSpace(req.Actor), "reason": strings.TrimSpace(req.Reason),
			"evidence_json": string(rollbackEvidenceJSON), "updated_at": now,
		}).Error; err != nil {
			return err
		}
		current.Status = model.AppliedPricingManifestStatusRollbackPublishPending
		current.CommittedPricingRevision = newRevision
		current.OfficialSnapshotID = snapshot.OfficialSnapshotID
		current.Actor = strings.TrimSpace(req.Actor)
		current.Reason = strings.TrimSpace(req.Reason)
		current.UpdatedAt = now
		rolledBack = &current
		return nil
	})
	if err != nil {
		return nil, err
	}
	if rolledBack.Status == model.AppliedPricingManifestStatusRolledBack {
		return &PricingCutoverApplyResult{Applied: rolledBack, Published: true, RolledBack: true}, nil
	}
	result, err := publishPricingCutoverCommit(ctx, rolledBack)
	if result != nil {
		result.RolledBack = true
	}
	return result, err
}

func validatePricingCutoverApprovedPlan(req *PricingCutoverApplyRequest, plan *PricingCutoverDryRunPlan) error {
	if err := ValidatePricingCutoverApplyRequest(req); err != nil {
		return err
	}
	if plan == nil || plan.SchemaVersion != PricingCutoverDryRunPlanSchemaV1 {
		return cutoverValidationError("approved dry-run plan is required")
	}
	hash, err := hashPricingCutoverDryRunPlan(plan)
	if err != nil || hash != plan.PlanHash || !isCanonicalPricingCutoverHash(plan.PlanHash) {
		return cutoverValidationError("approved plan hash mismatch")
	}
	if plan.ManifestHash != req.ManifestHash || plan.BackupReference != req.BackupReference ||
		plan.ConfirmationPhrase != req.ConfirmationPhrase || plan.ConfirmationToken != req.ConfirmationToken ||
		plan.Actor != req.Actor || plan.Reason != req.Reason {
		return cutoverValidationError("approved plan envelope differs from request")
	}
	if !plan.RequiresFinalStateRecheck || !plan.RequiresFinalLogEvidenceRecheck {
		return cutoverValidationError("approved plan lacks final recheck gates")
	}
	for _, gate := range plan.Gates {
		if !gate.Passed {
			return cutoverValidationError("approved plan contains failed gate")
		}
	}
	if err := validatePricingCutoverPlanActions(req, plan); err != nil {
		return err
	}
	return nil
}

func validatePricingCutoverPlanActions(req *PricingCutoverApplyRequest, plan *PricingCutoverDryRunPlan) error {
	if len(plan.Actions) != len(req.Manifest.Authorities) {
		return cutoverValidationError("approved plan must contain exactly one action per canonical authority")
	}
	candidates := make(map[string]PricingCutoverCandidate, len(req.Manifest.Candidates))
	for _, candidate := range req.Manifest.Candidates {
		id, err := PricingCutoverCandidateID(candidate)
		if err != nil {
			return cutoverValidationError("candidate ID cannot be derived")
		}
		candidates[id] = candidate
	}
	sourceWinners := make(map[string]string, len(req.SourceConflictResolutions))
	for _, resolution := range req.SourceConflictResolutions {
		sourceWinners[resolution.CanonicalTarget] = resolution.WinnerCandidateID
	}
	aliasWinners := make(map[string]string)
	for _, resolution := range req.AliasConflictResolutions {
		candidate, ok := candidates[resolution.CandidateID]
		if !ok {
			return cutoverValidationError("alias resolution candidate is unknown")
		}
		winner, ok := findPricingCutoverConfigCandidate(resolution.WinnerModelName, candidates)
		if !ok {
			return cutoverValidationError("alias resolution winner is unknown")
		}
		aliasWinners[candidate.CanonicalTarget] = pricingCutoverCandidateIDMustFind(winner, candidates)
	}
	seen := make(map[string]struct{}, len(plan.Actions))
	for _, action := range plan.Actions {
		if _, duplicate := seen[action.CanonicalTarget]; duplicate {
			return cutoverValidationError("duplicate canonical action")
		}
		seen[action.CanonicalTarget] = struct{}{}
		var authority *PricingCutoverCanonicalAuthority
		for i := range req.Manifest.Authorities {
			if req.Manifest.Authorities[i].CanonicalTarget == action.CanonicalTarget {
				authority = &req.Manifest.Authorities[i]
				break
			}
		}
		if authority == nil || action.AuthorityHash != authority.AuthorityHash || !reflect.DeepEqual(action.AuthorityProvenance, authority.Provenance) {
			return cutoverValidationError("action references unknown canonical authority")
		}
		expectedWinner := authority.WinnerCandidateID
		if winner := sourceWinners[action.CanonicalTarget]; winner != "" {
			expectedWinner = winner
		}
		if expectedWinner == "" {
			expectedWinner = aliasWinners[action.CanonicalTarget]
		}
		if expectedWinner == "" || action.CandidateID != expectedWinner {
			return cutoverValidationError("action references a loser authority candidate")
		}
		candidate, ok := candidates[action.CandidateID]
		if !ok || candidate.CanonicalTarget != action.CanonicalTarget || candidate.Source != action.Source || candidate.ConfigHash != action.ConfigHash || !reflect.DeepEqual(candidate.CompleteConfig, action.CompleteConfig) {
			return cutoverValidationError("canonical action content differs from winner candidate")
		}
		expectedAction := CutoverActionMaterializeLocal
		if isPricingCutoverOfficialSource(candidate.Source) {
			expectedAction = CutoverActionKeepOfficial
		}
		if action.Action != expectedAction || !isCanonicalPricingCutoverHash(action.ExpectedCurrentConfigHash) {
			return cutoverValidationError("canonical winner action is invalid")
		}
	}
	return nil
}

func acquirePricingCutoverUsageFence(ctx context.Context, provider LogEvidenceProvider, mode, owner string, revision int64) (*PricingUsageFenceHandle, func() error, error) {
	mode = strings.TrimSpace(mode)
	if err := validatePricingCutoverQuiescenceMode(mode); err != nil {
		return nil, nil, err
	}
	var handle *PricingUsageFenceHandle
	var release func() error
	switch mode {
	case PricingCutoverQuiescenceSamePrimaryFenced:
		if !model.SamePrimaryLogDatabase() {
			return nil, nil, ErrPricingCutoverFenceUnsupported
		}
		row, err := model.AcquirePricingUsageFence(owner, revision, model.PricingUsageFenceDefaultTTLSeconds)
		if err != nil {
			return nil, nil, err
		}
		handle = &PricingUsageFenceHandle{
			Mode: mode, Owner: row.Owner, Token: row.Token, TokenHash: model.PricingUsageFenceTokenHash(row.Token),
			ActiveWriters: 0, AcquiredAt: row.AcquiredAt, ExpiresAt: row.ExpiresAt, Revision: row.Revision,
		}
		release = func() error { return model.ReleasePricingUsageFence(handle.Owner, handle.Token) }
	case PricingCutoverQuiescenceProviderFenced:
		fenced, ok := provider.(PricingUsageFenceProvider)
		if !ok {
			return nil, nil, ErrPricingCutoverFenceUnsupported
		}
		var err error
		handle, err = fenced.AcquirePricingUsageFence(ctx, owner, revision, model.PricingUsageFenceDefaultTTLSeconds)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: provider acquire failed", ErrPricingCutoverLogEvidence)
		}
		release = func() error { return fenced.ReleasePricingUsageFence(ctx, handle) }
	}
	if handle == nil || handle.Mode != mode || strings.TrimSpace(handle.Owner) == "" || strings.TrimSpace(handle.Token) == "" ||
		handle.TokenHash != model.PricingUsageFenceTokenHash(handle.Token) || !isCanonicalPricingCutoverHash(handle.TokenHash) ||
		handle.ActiveWriters != 0 || handle.Revision != revision || handle.AcquiredAt <= 0 || handle.ExpiresAt <= common.GetTimestamp() {
		if release != nil {
			_ = release()
		}
		return nil, nil, fmt.Errorf("%w: invalid provider fence proof", ErrPricingCutoverLogEvidence)
	}
	released := false
	return handle, func() error {
		if released {
			return nil
		}
		released = true
		return release()
	}, nil
}

func renewPricingCutoverUsageFence(handle *PricingUsageFenceHandle) error {
	if handle == nil {
		return ErrPricingCutoverFenceUnsupported
	}
	if handle.Mode != PricingCutoverQuiescenceSamePrimaryFenced {
		if handle.ExpiresAt <= common.GetTimestamp() || handle.ActiveWriters != 0 {
			return fmt.Errorf("%w: provider fence expired", ErrPricingCutoverLogEvidence)
		}
		return nil
	}
	row, err := model.RenewPricingUsageFence(handle.Owner, handle.Token, model.PricingUsageFenceDefaultTTLSeconds)
	if err != nil {
		return err
	}
	handle.ExpiresAt = row.ExpiresAt
	return nil
}

func validatePricingCutoverUsageFenceTx(tx *gorm.DB, handle *PricingUsageFenceHandle) error {
	if handle == nil {
		return ErrPricingCutoverFenceUnsupported
	}
	if handle.Mode == PricingCutoverQuiescenceProviderFenced {
		if handle.ActiveWriters != 0 || handle.ExpiresAt <= common.GetTimestamp() {
			return fmt.Errorf("%w: provider fence proof is no longer valid", ErrPricingCutoverLogEvidence)
		}
		return nil
	}
	return model.ValidatePricingUsageFenceTx(tx, handle.Owner, handle.Token, handle.Revision)
}

func sampleExactPricingCutoverEvidence(ctx context.Context, provider LogEvidenceProvider, expected PricingCutoverLogEvidence) (PricingCutoverLogEvidence, error) {
	evidence, err := provider.SamplePricingCutoverLogEvidence(ctx)
	if err != nil {
		return PricingCutoverLogEvidence{}, fmt.Errorf("%w: provider sampling failed", ErrPricingCutoverLogEvidence)
	}
	if evidence.Status != PricingCutoverLogEvidenceKnown || !reflect.DeepEqual(evidence, expected) {
		return PricingCutoverLogEvidence{}, fmt.Errorf("%w: evidence drift", ErrPricingCutoverLogEvidence)
	}
	return evidence, nil
}

func rollbackExpectationEvidence(expectation PricingCutoverLogEvidenceExpectation) PricingCutoverLogEvidence {
	return PricingCutoverLogEvidence{
		Status: expectation.Status, Fingerprint: expectation.Fingerprint, Count: expectation.Count,
		Watermark: expectation.Watermark, QuiescenceMode: expectation.QuiescenceMode,
		UsageIndexFingerprint: expectation.UsageIndexFingerprint,
		ActiveWriters:         expectation.ActiveWriters,
	}
}

// ValidatePricingCutoverRollbackRequest validates every rollback authorization
// gate without accessing either database.
func ValidatePricingCutoverRollbackRequest(req PricingCutoverRollbackRequest) error {
	return validatePricingCutoverRollbackRequest(req)
}

func validatePricingCutoverRollbackRequest(req PricingCutoverRollbackRequest) error {
	if !isCanonicalPricingCutoverHash(req.ManifestHash) || !isCanonicalPricingCutoverHash(req.SelectionHash) {
		return fmt.Errorf("%w: canonical manifest and selection hashes are required", model.ErrPricingCutoverRollback)
	}
	if err := model.ValidatePricingCutoverBackupReference(req.BackupReference); err != nil {
		return fmt.Errorf("%w: backup reference rejected", model.ErrPricingCutoverRollback)
	}
	if err := model.ValidatePricingCutoverConfirmation(req.ConfirmationPhrase, req.ConfirmationToken); err != nil {
		return fmt.Errorf("%w: confirmation rejected", model.ErrPricingCutoverRollback)
	}
	if strings.TrimSpace(req.Actor) == "" || strings.TrimSpace(req.Reason) == "" || req.ExpectedCurrentRevision <= 0 {
		return fmt.Errorf("%w: actor, reason, and current revision are required", model.ErrPricingCutoverRollback)
	}
	expected := rollbackExpectationEvidence(req.LogEvidenceExpectation)
	if err := validatePricingCutoverQuiescenceMode(expected.QuiescenceMode); err != nil {
		return fmt.Errorf("%w: unsupported LOG fence mode", model.ErrPricingCutoverRollback)
	}
	if expected.Status != PricingCutoverLogEvidenceKnown || !isCanonicalPricingCutoverHash(expected.Fingerprint) ||
		expected.Count < 0 || strings.TrimSpace(expected.Watermark) == "" || expected.ActiveWriters != 0 ||
		!isCanonicalPricingCutoverHash(expected.UsageIndexFingerprint) {
		return fmt.Errorf("%w: exact fenced LOG evidence gates are required", model.ErrPricingCutoverRollback)
	}
	return nil
}

func newPricingCutoverLeaseOwner(actor, identity string) (string, error) {
	nonce, err := common.GenerateRandomCharsKey(12)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(actor) + "\n" + strings.TrimSpace(identity) + "\n" + nonce))
	return fmt.Sprintf("pricing-cutover:%x", sum[:16]), nil
}

func validatePricingCutoverLeaseTx(tx *gorm.DB, lease *model.PricingMaintenanceLease) error {
	if lease == nil {
		return model.ErrPricingMaintenanceLeaseTokenMismatch
	}
	var current model.PricingMaintenanceLease
	if err := tx.Where("id = ?", model.PricingMaintenanceLeaseSingletonID).First(&current).Error; err != nil {
		return err
	}
	if current.Owner != lease.Owner || current.LeaseToken != lease.LeaseToken || current.Purpose != model.PricingMaintenancePurposeCutover || current.LockedUntil < common.GetTimestamp() {
		return model.ErrPricingMaintenanceLeaseTokenMismatch
	}
	return nil
}

func pricingCutoverIdempotentResult(manifestHash, selectionHash, planHash string) (*PricingCutoverApplyResult, error) {
	item, err := model.GetAppliedPricingManifestByHash(manifestHash)
	if errors.Is(err, model.ErrPricingCutoverNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return pricingCutoverExistingResult(item, selectionHash, planHash)
}

func pricingCutoverIdempotentResultTx(tx *gorm.DB, manifestHash, selectionHash, planHash string) (*PricingCutoverApplyResult, error) {
	var item model.AppliedPricingManifest
	err := tx.Where("manifest_hash = ?", manifestHash).First(&item).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return pricingCutoverExistingResult(&item, selectionHash, planHash)
}

func pricingCutoverExistingResult(item *model.AppliedPricingManifest, selectionHash, planHash string) (*PricingCutoverApplyResult, error) {
	if item.SelectionHash != selectionHash {
		return nil, fmt.Errorf("%w: same manifest has a different selection", model.ErrPricingCutoverSelection)
	}
	var stored pricingCutoverStoredEvidence
	if err := common.Unmarshal([]byte(item.EvidenceJSON), &stored); err != nil || stored.PlanHash != planHash {
		return nil, fmt.Errorf("%w: same manifest has a different approved plan", model.ErrPricingCutoverSelection)
	}
	switch item.Status {
	case model.AppliedPricingManifestStatusSucceeded:
		return &PricingCutoverApplyResult{Applied: item, Published: true}, nil
	case model.AppliedPricingManifestStatusCommittedPublishPending:
		return &PricingCutoverApplyResult{Applied: item, PublishPending: true}, nil
	case model.AppliedPricingManifestStatusPrepared:
		return nil, fmt.Errorf("%w: prepared record is not a completed apply", model.ErrPricingCutoverIdempotent)
	default:
		return nil, fmt.Errorf("%w: manifest status=%s", model.ErrPricingCutoverIdempotent, item.Status)
	}
}

func validatePricingCutoverActionStateTx(tx *gorm.DB, req *PricingCutoverApplyRequest, plan *PricingCutoverDryRunPlan) error {
	if err := validatePricingCutoverPlanActions(req, plan); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(plan.Actions))
	for _, action := range plan.Actions {
		if _, duplicate := seen[action.CanonicalTarget]; duplicate {
			return fmt.Errorf("%w: duplicate canonical action %s", model.ErrPricingCutoverSelection, action.CanonicalTarget)
		}
		seen[action.CanonicalTarget] = struct{}{}
		currentHash, err := hashCurrentCanonicalConfigStateTx(tx, action.CanonicalTarget, action.AuthorityProvenance)
		if err != nil {
			return err
		}
		if currentHash != action.ExpectedCurrentConfigHash {
			return fmt.Errorf("%w: canonical config changed for %s", model.ErrPricingCutoverManifestDrift, action.CanonicalTarget)
		}
	}
	if len(seen) != len(req.Manifest.Authorities) {
		return fmt.Errorf("%w: canonical action coverage changed", model.ErrPricingCutoverSelection)
	}
	for _, alias := range plan.Aliases {
		currentHash, err := hashCurrentPricingCutoverAliasTx(tx, alias.AliasModelName, alias.CanonicalModelName)
		if err != nil {
			return err
		}
		if currentHash != alias.ExpectedCurrentAliasHash {
			return fmt.Errorf("%w: alias state changed for %s", model.ErrPricingCutoverManifestDrift, alias.AliasModelName)
		}
	}
	for _, policy := range plan.Policies {
		currentHash, err := hashCurrentPricingCutoverPolicyTx(tx, policy.PolicyKey)
		if err != nil {
			return err
		}
		if currentHash != policy.ExpectedCurrentPolicyHash {
			return fmt.Errorf("%w: policy state changed for %s", model.ErrPricingCutoverManifestDrift, policy.PolicyKey)
		}
	}
	for _, capture := range plan.TaskCaptures {
		var task model.Task
		if err := tx.Where("id = ?", capture.TaskRowID).First(&task).Error; err != nil {
			return err
		}
		currentHash, err := hashCurrentPricingCutoverTask(task)
		if err != nil {
			return err
		}
		if currentHash != capture.ExpectedTaskHash {
			return fmt.Errorf("%w: task state changed for %d", model.ErrPricingCutoverManifestDrift, capture.TaskRowID)
		}
	}
	return nil
}

func applyPricingCutoverActionTx(tx *gorm.DB, action PricingCutoverPlannedAction, actor string, revision int64) error {
	switch action.Action {
	case CutoverActionMaterializeLocal:
		if action.CompleteConfig == nil {
			return fmt.Errorf("%w: complete local config missing for %s", model.ErrPricingCutoverManifestDrift, action.ModelName)
		}
		hash, err := model.ModelPricingConfigHash(*action.CompleteConfig)
		if err != nil || hash != action.ConfigHash {
			return fmt.Errorf("%w: config hash changed for %s", model.ErrPricingCutoverManifestDrift, action.ModelName)
		}
		_, err = model.WriteLocalCompletePriceForCutoverTx(tx, model.LocalPriceWriteOptions{
			CanonicalModelID: action.CanonicalTarget, Config: *action.CompleteConfig,
			Origin: model.ModelPricingOverrideOriginCutover, Actor: actor,
			CandidateHash: action.CandidateID, Reason: model.ModelPricingRevisionReasonCutover,
		}, revision)
		return err
	case CutoverActionKeepOfficial, CutoverActionReview, CutoverActionDrainTask, CutoverActionSeedPolicy,
		CutoverActionCollapseAlias, CutoverActionResolveConflict:
		return nil
	default:
		return fmt.Errorf("%w: unsupported planned action %s", model.ErrPricingCutoverSelection, action.Action)
	}
}

func applyPricingCutoverAliasTx(tx *gorm.DB, alias PricingCutoverPlannedAlias, actor string, revision int64) error {
	if alias.Action != CutoverActionCollapseAlias && alias.Action != CutoverActionResolveConflict {
		return fmt.Errorf("%w: unsupported alias action", model.ErrPricingCutoverSelection)
	}
	if alias.CompleteConfig == nil {
		return fmt.Errorf("%w: alias winner config missing", model.ErrPricingCutoverManifestDrift)
	}
	hash, err := model.ModelPricingConfigHash(*alias.CompleteConfig)
	if err != nil || hash != alias.ConfigHash {
		return fmt.Errorf("%w: alias winner config hash changed", model.ErrPricingCutoverManifestDrift)
	}
	_, err = model.DeleteLocalPriceForCutoverTx(tx, alias.AliasModelName, actor, revision)
	return err
}

func capturePricingCutoverTasksTx(tx *gorm.DB, planned []model.PricingCutoverTaskCapture, revision int64) ([]model.PricingCutoverTaskCapture, error) {
	out := make([]model.PricingCutoverTaskCapture, 0, len(planned))
	for _, capture := range planned {
		var task model.Task
		if err := tx.Where("id = ?", capture.TaskRowID).First(&task).Error; err != nil {
			return nil, err
		}
		currentTaskHash, hashErr := hashCurrentPricingCutoverTask(task)
		if hashErr != nil {
			return nil, hashErr
		}
		if currentTaskHash != capture.ExpectedTaskHash {
			return nil, fmt.Errorf("%w: task %d content changed", model.ErrPricingCutoverManifestDrift, task.ID)
		}
		status := strings.TrimSpace(string(task.Status))
		if status == string(model.TaskStatusSuccess) || status == string(model.TaskStatusFailure) || status == string(model.TaskStatusUnknown) {
			return nil, fmt.Errorf("%w: task %d settled before apply", model.ErrPricingCutoverManifestDrift, task.ID)
		}
		modelName := strings.TrimSpace(task.Properties.OriginModelName)
		if modelName == "" {
			modelName = strings.TrimSpace(task.Properties.UpstreamModelName)
		}
		if modelName == "" && task.PrivateData.BillingContext != nil {
			modelName = strings.TrimSpace(task.PrivateData.BillingContext.OriginModelName)
		}
		if task.TaskID != capture.TaskID || modelName != capture.ModelName {
			return nil, fmt.Errorf("%w: task %d identity changed", model.ErrPricingCutoverManifestDrift, task.ID)
		}
		canonical, err := model.ResolveCanonicalModelIDTx(tx, modelName)
		if err != nil || canonical != capture.CanonicalModelID {
			return nil, fmt.Errorf("%w: task %d canonical identity changed", model.ErrPricingCutoverManifestDrift, task.ID)
		}
		privateJSON, err := common.Marshal(task.PrivateData)
		if err != nil {
			return nil, err
		}
		capture.PreviousBillingJSON = string(privateJSON)
		capture.PricingRevision = revision
		out = append(out, capture)
	}
	return out, nil
}

func capturePricingCutoverForbiddenCounts(tx *gorm.DB, targets []string) (pricingCutoverForbiddenCounts, error) {
	counts := pricingCutoverForbiddenCounts{Tables: map[string]int64{}}
	tables := []struct {
		name string
		row  any
	}{
		{"channels", &model.Channel{}}, {"abilities", &model.Ability{}},
		{"provider_groups", &model.ProviderGroup{}}, {"provider_group_channels", &model.ProviderGroupChannel{}},
		{"tokens", &model.Token{}}, {"official_model_prices", &model.OfficialModelPrice{}},
		{"options", &model.Option{}}, {"models", &model.Model{}}, {"catalog_model_aliases", &model.CatalogModelAlias{}},
	}
	for _, table := range tables {
		if !tx.Migrator().HasTable(table.row) {
			counts.Tables[table.name] = -1
			continue
		}
		var count int64
		if err := tx.Model(table.row).Count(&count).Error; err != nil {
			return counts, err
		}
		counts.Tables[table.name] = count
	}
	query := tx.Model(&model.ModelPricingOverride{})
	if len(targets) > 0 {
		query = query.Where("model_name NOT IN ?", targets)
	}
	if err := query.Count(&counts.NonTargetOverrides).Error; err != nil {
		return counts, err
	}
	return counts, nil
}

func pricingCutoverTargetNames(plan *PricingCutoverDryRunPlan) []string {
	set := map[string]struct{}{}
	for _, action := range plan.Actions {
		if action.Action == CutoverActionMaterializeLocal {
			set[action.CanonicalTarget] = struct{}{}
		}
	}
	for _, alias := range plan.Aliases {
		set[alias.AliasModelName] = struct{}{}
		set[alias.CanonicalModelName] = struct{}{}
	}
	return sortedPricingCutoverNames(set)
}

func pricingCutoverRollbackTargetNames(snapshot model.PricingCutoverRollbackSnapshot) []string {
	set := map[string]struct{}{}
	for _, row := range snapshot.Overrides {
		set[row.ModelName] = struct{}{}
	}
	for _, name := range snapshot.DeletedAliasKeys {
		set[name] = struct{}{}
	}
	for _, name := range snapshot.MaterializedModels {
		set[name] = struct{}{}
	}
	return sortedPricingCutoverNames(set)
}

func sortedPricingCutoverNames(set map[string]struct{}) []string {
	result := make([]string, 0, len(set))
	for name := range set {
		if name = strings.TrimSpace(name); name != "" {
			result = append(result, name)
		}
	}
	sort.Strings(result)
	return result
}

func pricingCutoverDeletedAliases(plan *PricingCutoverDryRunPlan) []string {
	set := map[string]struct{}{}
	for _, alias := range plan.Aliases {
		set[alias.AliasModelName] = struct{}{}
	}
	return sortedPricingCutoverNames(set)
}

func pricingCutoverMaterializedModels(plan *PricingCutoverDryRunPlan) []string {
	set := map[string]struct{}{}
	for _, action := range plan.Actions {
		if action.Action == CutoverActionMaterializeLocal && action.Source != CutoverSourceAliasConflict {
			set[action.CanonicalTarget] = struct{}{}
		}
	}
	for _, alias := range plan.Aliases {
		set[alias.CanonicalModelName] = struct{}{}
	}
	return sortedPricingCutoverNames(set)
}

func publishPricingCutoverCommit(ctx context.Context, applied *model.AppliedPricingManifest) (*PricingCutoverApplyResult, error) {
	if applied == nil {
		return nil, fmt.Errorf("applied pricing manifest is nil")
	}
	rolledBack := applied.Status == model.AppliedPricingManifestStatusRollbackPublishPending
	match, state, err := pricingCutoverActiveMatches(applied)
	if err != nil {
		return nil, err
	}
	if !match {
		if err := markPricingCutoverSuperseded(applied, state); err != nil {
			return nil, err
		}
		current, err := model.GetAppliedPricingManifestByHash(applied.ManifestHash)
		return &PricingCutoverApplyResult{Applied: current, RolledBack: rolledBack}, err
	}

	gen, buildErr := model.BuildShadowPricingGenerationExact(applied.CommittedPricingRevision, applied.OfficialSnapshotID)
	if pricingCutoverDirectAfterBuildTestHook != nil {
		pricingCutoverDirectAfterBuildTestHook(*applied)
	}
	match, state, err = pricingCutoverActiveMatches(applied)
	if err != nil {
		return nil, err
	}
	if !match {
		if err := markPricingCutoverSuperseded(applied, state); err != nil {
			return nil, err
		}
		current, err := model.GetAppliedPricingManifestByHash(applied.ManifestHash)
		return &PricingCutoverApplyResult{Applied: current, RolledBack: rolledBack}, err
	}
	if buildErr == nil {
		// A second exact build detects mutable local/policy content changed without
		// the required revision bump during the first build window.
		var verify *pricingruntime.PricingGeneration
		verify, buildErr = model.BuildShadowPricingGenerationExact(applied.CommittedPricingRevision, applied.OfficialSnapshotID)
		if buildErr == nil && verify.BuiltFromInputsHash != gen.BuiltFromInputsHash {
			buildErr = model.ErrPricingCutoverManifestDrift
		}
	}
	if buildErr == nil {
		buildErr = pricingCutoverPublisher.Publish(ctx, gen)
	}
	if buildErr != nil {
		_ = model.MarkAppliedPricingManifestPublishResult(applied.ManifestHash, false, "publication content unavailable; recovery required")
		current, getErr := model.GetAppliedPricingManifestByHash(applied.ManifestHash)
		if getErr == nil {
			applied = current
		}
		return &PricingCutoverApplyResult{Applied: applied, PublishPending: true, RolledBack: rolledBack},
			fmt.Errorf("%w: manifest=%s revision=%d", ErrPricingCutoverPublishPending, applied.ManifestHash, applied.CommittedPricingRevision)
	}

	// Post-publish active recheck: never mark the old identity succeeded if a
	// concurrent revision superseded it during publication.
	match, state, err = pricingCutoverActiveMatches(applied)
	if err != nil {
		return nil, err
	}
	if !match {
		if err := markPricingCutoverSuperseded(applied, state); err != nil {
			return nil, err
		}
		current, err := model.GetAppliedPricingManifestByHash(applied.ManifestHash)
		return &PricingCutoverApplyResult{Applied: current, RolledBack: rolledBack}, err
	}
	if err := model.MarkAppliedPricingManifestPublishResult(applied.ManifestHash, true, ""); err != nil {
		return nil, err
	}
	current, err := model.GetAppliedPricingManifestByHash(applied.ManifestHash)
	if err != nil {
		return nil, err
	}
	return &PricingCutoverApplyResult{Applied: current, Published: true, RolledBack: current.Status == model.AppliedPricingManifestStatusRolledBack}, nil
}

func pricingCutoverActiveMatches(applied *model.AppliedPricingManifest) (bool, *model.PricingRuntimeState, error) {
	state, err := model.GetPricingRuntimeState()
	if err != nil {
		return false, nil, err
	}
	if state == nil {
		return false, nil, fmt.Errorf("pricing runtime state is nil")
	}
	return state.Revision == applied.CommittedPricingRevision &&
		strings.TrimSpace(state.ActiveOfficialSnapshotID) == strings.TrimSpace(applied.OfficialSnapshotID), state, nil
}

func markPricingCutoverSuperseded(applied *model.AppliedPricingManifest, state *model.PricingRuntimeState) error {
	detail := "superseded by missing active runtime state"
	if state != nil {
		detail = fmt.Sprintf("superseded: committed revision=%d snapshot=%s; active revision=%d snapshot=%s",
			applied.CommittedPricingRevision, applied.OfficialSnapshotID, state.Revision, state.ActiveOfficialSnapshotID)
	}
	result := model.DB.Model(&model.AppliedPricingManifest{}).
		Where("id = ? AND status = ?", applied.ID, applied.Status).
		Updates(map[string]any{"status": model.AppliedPricingManifestStatusSuperseded, "publish_error": detail, "updated_at": common.GetTimestamp()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return model.ErrPricingCutoverManifestDrift
	}
	return nil
}

// IsPricingCutoverPublishPending reports the typed post-commit recovery outcome.
func IsPricingCutoverPublishPending(err error) bool {
	return err != nil && errors.Is(err, ErrPricingCutoverPublishPending)
}
