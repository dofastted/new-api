package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
)

const (
	PricingCutoverApplyRequestSchemaV1 = 1
	PricingCutoverDryRunPlanSchemaV1   = 1

	PricingCutoverLogEvidenceKnown   = "known"
	PricingCutoverLogEvidenceUnknown = "unknown"
	PricingCutoverLogEvidenceFailed  = "failed"
)

var (
	ErrPricingCutoverDryRunValidation = errors.New("pricing cutover dry-run validation failed")
	ErrPricingCutoverDryRunDrift      = errors.New("pricing cutover dry-run state drift")
	ErrPricingCutoverLogEvidence      = errors.New("pricing cutover log evidence rejected")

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

	Selections               []PricingCutoverCandidateSelection      `json:"selections"`
	AliasConflictResolutions []PricingCutoverAliasConflictResolution `json:"alias_conflict_resolutions"`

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

// PricingCutoverLogEvidenceExpectation is recorded by the reviewer and compared
// exactly with one provider sample during dry-run.
type PricingCutoverLogEvidenceExpectation struct {
	Status      string `json:"status"`
	Fingerprint string `json:"fingerprint"`
	Count       int64  `json:"count"`
	Watermark   string `json:"watermark"`
}

// PricingCutoverLogEvidence is a credential-free, deterministic LOG_DB sample.
// Status must be known; unknown and provider failures are fail-closed.
type PricingCutoverLogEvidence struct {
	Status      string `json:"status"`
	Fingerprint string `json:"fingerprint"`
	Count       int64  `json:"count"`
	Watermark   string `json:"watermark"`
}

// LogEvidenceProvider supplies the separately reviewed LOG evidence. Dry-run
// invokes SamplePricingCutoverLogEvidence exactly once.
type LogEvidenceProvider interface {
	SamplePricingCutoverLogEvidence(context.Context) (PricingCutoverLogEvidence, error)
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

	Actions      []PricingCutoverPlannedAction     `json:"actions"`
	Aliases      []PricingCutoverPlannedAlias      `json:"aliases"`
	Policies     []PricingCutoverPlannedPolicy     `json:"policies"`
	TaskCaptures []model.PricingCutoverTaskCapture `json:"task_captures"`
	Gates        []PricingCutoverDryRunGate        `json:"gates"`

	RequiresFinalStateRecheck       bool `json:"requires_final_state_recheck"`
	RequiresFinalLogEvidenceRecheck bool `json:"requires_final_log_evidence_recheck"`
}

// PricingCutoverPlannedAction is the canonical action record consumed by Apply.
type PricingCutoverPlannedAction struct {
	CandidateID           string                    `json:"candidate_id"`
	Source                string                    `json:"source"`
	ModelName             string                    `json:"model_name"`
	CanonicalTarget       string                    `json:"canonical_target"`
	Action                string                    `json:"action"`
	CompleteConfig        *model.ModelPricingConfig `json:"complete_config,omitempty"`
	ConfigHash            string                    `json:"config_hash,omitempty"`
	PolicyHash            string                    `json:"policy_hash,omitempty"`
	ExpectedOldCount      int                       `json:"expected_old_count"`
	ExpectedOldRevision   int64                     `json:"expected_old_revision"`
	TargetPricingRevision int64                     `json:"target_pricing_revision"`
}

// PricingCutoverPlannedAlias freezes deterministic equal-price collapses and
// explicit unequal-price decisions.
type PricingCutoverPlannedAlias struct {
	CandidateID        string                    `json:"candidate_id"`
	AliasModelName     string                    `json:"alias_model_name"`
	CanonicalModelName string                    `json:"canonical_model_name"`
	WinnerModelName    string                    `json:"winner_model_name"`
	Action             string                    `json:"action"`
	CompleteConfig     *model.ModelPricingConfig `json:"complete_config,omitempty"`
	ConfigHash         string                    `json:"config_hash,omitempty"`
	ResolutionReason   string                    `json:"resolution_reason,omitempty"`
}

// PricingCutoverPlannedPolicy freezes policy identity reviewed by dry-run.
type PricingCutoverPlannedPolicy struct {
	CandidateID  string                               `json:"candidate_id"`
	PolicyKey    string                               `json:"policy_key"`
	PolicyHash   string                               `json:"policy_hash"`
	Version      int64                                `json:"version"`
	Action       string                               `json:"action"`
	SeedDocument *model.BillingModifierPolicyDocument `json:"seed_document,omitempty"`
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
		Status:      req.LogEvidenceExpectation.Status,
		Fingerprint: req.LogEvidenceExpectation.Fingerprint,
		Count:       req.LogEvidenceExpectation.Count,
		Watermark:   req.LogEvidenceExpectation.Watermark,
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
	if expectation.Status != PricingCutoverLogEvidenceKnown || !isCanonicalPricingCutoverHash(expectation.Fingerprint) || expectation.Count < 0 || strings.TrimSpace(expectation.Watermark) == "" {
		return cutoverValidationError("known log evidence expectation is required")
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
		case CutoverSourceUnfinishedTask:
			counts.UnfinishedTasks++
		case CutoverSourceUnclassified:
			counts.UnclassifiedRoutable++
		}
	}
	counts.Routable = manifest.Counts.Routable
	counts.RoutableClassified = manifest.Counts.RoutableClassified
	counts.ExactUnpriced = len(exactUnpriced)
	if manifest.Counts.RoutableClassified+manifest.Counts.UnclassifiedRoutable != manifest.Counts.Routable {
		return cutoverValidationError("manifest routable counts are inconsistent")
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

func buildPricingCutoverDryRunPlan(req *PricingCutoverApplyRequest, candidatesByID map[string]PricingCutoverCandidate, selectionsByID map[string]PricingCutoverCandidateSelection, evidence PricingCutoverLogEvidence) (*PricingCutoverDryRunPlan, error) {
	ids := make([]string, 0, len(candidatesByID))
	for id := range candidatesByID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := candidatesByID[ids[i]], candidatesByID[ids[j]]
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.ModelName != b.ModelName {
			return a.ModelName < b.ModelName
		}
		if a.CanonicalTarget != b.CanonicalTarget {
			return a.CanonicalTarget < b.CanonicalTarget
		}
		return ids[i] < ids[j]
	})

	resolutionByID := make(map[string]PricingCutoverAliasConflictResolution, len(req.AliasConflictResolutions))
	selectionAliasHash := make(map[string]string, len(req.AliasConflictResolutions))
	for _, resolution := range req.AliasConflictResolutions {
		resolutionByID[resolution.CandidateID] = resolution
		selectionAliasHash[resolution.CandidateID] = resolution.WinnerModelName
	}

	actions := make([]PricingCutoverPlannedAction, 0, len(ids))
	aliases := make([]PricingCutoverPlannedAlias, 0)
	policies := make([]PricingCutoverPlannedPolicy, 0)
	taskCaptures := make([]model.PricingCutoverTaskCapture, 0)
	for _, id := range ids {
		candidate := candidatesByID[id]
		selection := selectionsByID[id]
		actions = append(actions, PricingCutoverPlannedAction{
			CandidateID: id, Source: candidate.Source, ModelName: candidate.ModelName,
			CanonicalTarget: candidate.CanonicalTarget, Action: selection.Action,
			CompleteConfig: candidate.CompleteConfig, ConfigHash: candidate.ConfigHash,
			PolicyHash: candidate.PolicyHash, ExpectedOldCount: candidate.ExpectedOldCount,
			ExpectedOldRevision:   candidate.ExpectedOldRevision,
			TargetPricingRevision: candidate.TargetPricingRevision,
		})
		if candidate.Source == CutoverSourceAliasConflict {
			alias, err := buildPricingCutoverPlannedAlias(id, candidate, candidatesByID, resolutionByID)
			if err != nil {
				return nil, err
			}
			aliases = append(aliases, alias)
		}
		if candidate.Source == CutoverSourceModifierPolicy {
			policy := PricingCutoverPlannedPolicy{
				CandidateID: id, PolicyKey: candidate.ModelName, PolicyHash: candidate.PolicyHash,
				Version: req.ExpectedModifierPolicyVersion, Action: selection.Action,
			}
			if selection.Action == CutoverActionSeedPolicy {
				doc := model.BuildBillingModifierMigrationTemplate()
				hash, err := model.BillingModifierPolicyHash(doc)
				if err != nil || hash != candidate.PolicyHash {
					return nil, cutoverValidationError("seed policy document hash mismatch")
				}
				policy.SeedDocument = &doc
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

	evidencePayload, err := marshalStableJSON(evidence)
	if err != nil {
		return nil, err
	}
	evidenceSum := sha256.Sum256(evidencePayload)
	selectionHash := model.SelectionHashFromIDs(ids, selectionAliasHash)
	plan := &PricingCutoverDryRunPlan{
		SchemaVersion: PricingCutoverDryRunPlanSchemaV1,
		ManifestHash:  req.ManifestHash, SelectionHash: selectionHash,
		BackupReference: req.BackupReference, ConfirmationPhrase: req.ConfirmationPhrase,
		ConfirmationToken: req.ConfirmationToken, Actor: req.Actor, Reason: req.Reason,
		PrimaryDBFingerprint: req.ExpectedPrimaryDBFingerprint,
		LogDBFingerprint:     req.ExpectedLogDBFingerprint, ExpectedCounts: req.ExpectedCounts,
		PricingRevision: req.ExpectedPricingRevision, ActiveSnapshotID: req.ExpectedActiveSnapshotID,
		ModifierPolicyHash: req.ExpectedModifierPolicyHash, ModifierPolicyVersion: req.ExpectedModifierPolicyVersion,
		Evidence: evidence, EvidenceHash: fmt.Sprintf("%x", evidenceSum), Actions: actions,
		Aliases: aliases, Policies: policies, TaskCaptures: taskCaptures,
		Gates: []PricingCutoverDryRunGate{
			{Name: "request_and_manifest_schema", Passed: true},
			{Name: "canonical_manifest_hash", Passed: true},
			{Name: "backup_confirmation_actor_reason", Passed: true},
			{Name: "complete_candidate_selection", Passed: true},
			{Name: "alias_conflicts_resolved", Passed: true},
			{Name: "no_blockers_or_unknown_usage", Passed: true},
			{Name: "primary_state_exact_match", Passed: true},
			{Name: "log_evidence_exact_match", Passed: true},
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
	return PricingCutoverPlannedAlias{
		CandidateID: id, AliasModelName: candidate.ModelName, CanonicalModelName: candidate.CanonicalTarget,
		WinnerModelName: winner, Action: candidate.ProposedAction, CompleteConfig: winnerCandidate.CompleteConfig,
		ConfigHash: winnerCandidate.ConfigHash, ResolutionReason: reason,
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
	return model.PricingCutoverTaskCapture{
		TaskRowID: task.ID, TaskID: task.TaskID, ModelName: candidate.ModelName,
		CanonicalModelID: candidate.CanonicalTarget, ConfigHash: candidate.ConfigHash,
		PolicyHash: candidate.PolicyHash, PricingRevision: candidate.TargetPricingRevision,
	}, nil
}

func hashPricingCutoverDryRunPlan(plan *PricingCutoverDryRunPlan) (string, error) {
	clone := *plan
	clone.PlanHash = ""
	payload, err := json.Marshal(&clone)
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
