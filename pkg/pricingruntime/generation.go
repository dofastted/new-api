package pricingruntime

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Authority identifies which SSOT layer owns a resolved price.
type Authority string

const (
	AuthorityLocal    Authority = "local"
	AuthorityOfficial Authority = "official"
	AuthorityUnpriced Authority = "unpriced"
)

// MatchKind mirrors catalog alias match kinds without importing model.
type MatchKind string

const (
	MatchExact   MatchKind = "exact"
	MatchPattern MatchKind = "pattern"
)

// AliasBinding is one generation-bound alias mapping.
type AliasBinding struct {
	Expression       string    `json:"expression"`
	MatchKind        MatchKind `json:"match_kind"`
	CanonicalModelID string    `json:"canonical_model_id"`
	Provider         string    `json:"provider,omitempty"`
	Source           string    `json:"source,omitempty"`
	Evidence         string    `json:"evidence,omitempty"`
	Lifecycle        string    `json:"lifecycle,omitempty"`
	Precedence       int       `json:"precedence"`
}

// ResolvedPrice is one immutable canonical family price decision.
type ResolvedPrice struct {
	CanonicalModelID        string    `json:"canonical_model_id"`
	Authority               Authority `json:"authority"`
	Provider                string    `json:"provider,omitempty"`
	ConfigJSON              string    `json:"config_json,omitempty"`
	ConfigHash              string    `json:"config_hash,omitempty"`
	LocalOrigin             string    `json:"local_origin,omitempty"`
	ReviewedOfficialHash    string    `json:"reviewed_official_hash,omitempty"`
	OfficialConfigJSON      string    `json:"official_config_json,omitempty"`
	OfficialConfigHash      string    `json:"official_config_hash,omitempty"`
	OfficialStale           bool      `json:"official_stale,omitempty"`
	OfficialRetired         bool      `json:"official_retired,omitempty"`
	OfficialLifecycle       string    `json:"official_lifecycle,omitempty"`
	OfficialLastConfirmedAt int64     `json:"official_last_confirmed_at,omitempty"`
	OfficialContentHash     string    `json:"official_content_hash,omitempty"`
	SourceURL               string    `json:"source_url,omitempty"`
}

// ModifierPolicy is a versioned local billing-modifier snapshot entry.
type ModifierPolicy struct {
	PolicyKey     string `json:"policy_key"`
	SchemaVersion int    `json:"schema_version"`
	PolicyJSON    string `json:"policy_json"`
	PolicyHash    string `json:"policy_hash"`
}

// PricingGeneration is a complete immutable pricing generation.
// Readers must observe only complete old or complete new objects.
type PricingGeneration struct {
	Revision            int64                     `json:"revision"`
	OfficialSnapshotID  string                    `json:"official_snapshot_id,omitempty"`
	ExactAliases        map[string]string         `json:"exact_aliases"`
	PatternAliases      []AliasBinding            `json:"pattern_aliases"`
	Prices              map[string]ResolvedPrice  `json:"prices"`
	ModifierPolicies    map[string]ModifierPolicy `json:"modifier_policies"`
	BuiltFromInputsHash string                    `json:"built_from_inputs_hash,omitempty"`
	Shadow              bool                      `json:"shadow"`
}

// Validate ensures the generation is complete, canonical, and deterministic.
func (g *PricingGeneration) Validate() error {
	if g == nil {
		return fmt.Errorf("pricing generation is nil")
	}
	if g.Revision < 0 {
		return fmt.Errorf("pricing generation revision must be non-negative")
	}
	if g.ExactAliases == nil {
		return fmt.Errorf("exact aliases map is required")
	}
	if g.PatternAliases == nil {
		return fmt.Errorf("pattern aliases slice is required")
	}
	if g.Prices == nil {
		return fmt.Errorf("prices map is required")
	}
	if g.ModifierPolicies == nil {
		return fmt.Errorf("modifier policies map is required")
	}
	if strings.TrimSpace(g.BuiltFromInputsHash) == "" {
		return fmt.Errorf("pricing generation inputs hash is required")
	}
	for expression, canonical := range g.ExactAliases {
		if expression == "" || expression != normalizeModelID(expression) {
			return fmt.Errorf("exact alias %q is not normalized", expression)
		}
		if strings.TrimSpace(canonical) == "" {
			return fmt.Errorf("exact alias %q missing canonical id", expression)
		}
	}
	for i, alias := range g.PatternAliases {
		if alias.MatchKind != MatchPattern {
			return fmt.Errorf("pattern alias %d has invalid match kind %q", i, alias.MatchKind)
		}
		if alias.Expression == "" || alias.Expression != normalizeModelID(alias.Expression) {
			return fmt.Errorf("pattern alias %d expression %q is not normalized", i, alias.Expression)
		}
		if !strings.ContainsAny(alias.Expression, "*?") {
			return fmt.Errorf("pattern alias %q has no wildcard", alias.Expression)
		}
		if strings.TrimSpace(alias.CanonicalModelID) == "" {
			return fmt.Errorf("pattern alias %q missing canonical id", alias.Expression)
		}
	}
	if !sort.SliceIsSorted(g.PatternAliases, func(i, j int) bool {
		return PatternAliasLess(g.PatternAliases[i], g.PatternAliases[j])
	}) {
		return fmt.Errorf("pattern aliases are not in canonical resolution order")
	}
	if err := ValidatePatternAliasOverlaps(g.PatternAliases); err != nil {
		return err
	}
	for canonical, price := range g.Prices {
		if strings.TrimSpace(canonical) == "" || price.CanonicalModelID != canonical {
			return fmt.Errorf("price key %q does not match canonical id %q", canonical, price.CanonicalModelID)
		}
		switch price.Authority {
		case AuthorityLocal, AuthorityOfficial:
			if strings.TrimSpace(price.ConfigJSON) == "" || strings.TrimSpace(price.ConfigHash) == "" {
				return fmt.Errorf("priced record %s missing config or hash", canonical)
			}
		case AuthorityUnpriced:
			if price.ConfigJSON != "" || price.ConfigHash != "" {
				return fmt.Errorf("unpriced record %s contains pricing config", canonical)
			}
		default:
			return fmt.Errorf("price for %s has invalid authority %q", canonical, price.Authority)
		}
		if price.OfficialConfigJSON != "" && price.OfficialConfigHash == "" {
			return fmt.Errorf("price for %s has official config without hash", canonical)
		}
		if price.OfficialRetired && strings.TrimSpace(price.OfficialLifecycle) == "" {
			return fmt.Errorf("retired official price for %s missing lifecycle", canonical)
		}
	}
	for key, policy := range g.ModifierPolicies {
		if strings.TrimSpace(key) == "" || policy.PolicyKey != key {
			return fmt.Errorf("modifier policy key %q does not match record key %q", key, policy.PolicyKey)
		}
		if policy.SchemaVersion <= 0 || strings.TrimSpace(policy.PolicyJSON) == "" || strings.TrimSpace(policy.PolicyHash) == "" {
			return fmt.Errorf("modifier policy %s is incomplete", key)
		}
	}
	return nil
}

// Clone returns a full copy whose maps and slices can be mutated independently.
func (g *PricingGeneration) Clone() *PricingGeneration {
	if g == nil {
		return nil
	}
	out := *g
	out.ExactAliases = copyStringMap(g.ExactAliases)
	out.Prices = make(map[string]ResolvedPrice, len(g.Prices))
	for k, v := range g.Prices {
		out.Prices[k] = v
	}
	out.ModifierPolicies = make(map[string]ModifierPolicy, len(g.ModifierPolicies))
	for k, v := range g.ModifierPolicies {
		out.ModifierPolicies[k] = v
	}
	if len(g.PatternAliases) > 0 {
		out.PatternAliases = append([]AliasBinding(nil), g.PatternAliases...)
	}
	return &out
}

func copyStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// ResolveCanonicalModelID applies generation-bound exact aliases before
// deterministically ordered pattern aliases. Unknown names are self-canonical.
func (g *PricingGeneration) ResolveCanonicalModelID(modelName string) string {
	requested := strings.TrimSpace(modelName)
	if g == nil || requested == "" {
		return requested
	}
	normalized := normalizeModelID(requested)
	if canonical, ok := g.ExactAliases[normalized]; ok {
		return canonical
	}
	for _, alias := range g.PatternAliases {
		if MatchPatternAlias(alias.Expression, normalized) {
			return alias.CanonicalModelID
		}
	}
	return requested
}

// Resolve returns the canonical generation decision. Absence is represented by
// an explicit typed unpriced record, never by fallback or implicit pricing.
func (g *PricingGeneration) Resolve(modelName string) ResolvedPrice {
	canonical := g.ResolveCanonicalModelID(modelName)
	if g != nil {
		if price, ok := g.Prices[canonical]; ok {
			return price
		}
	}
	return ResolvedPrice{CanonicalModelID: canonical, Authority: AuthorityUnpriced}
}

func normalizeModelID(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// PatternAliasLess defines the canonical deterministic resolution order.
func PatternAliasLess(left, right AliasBinding) bool {
	if left.Precedence != right.Precedence {
		return left.Precedence > right.Precedence
	}
	leftSpecificity := PatternAliasSpecificity(left.Expression)
	rightSpecificity := PatternAliasSpecificity(right.Expression)
	if leftSpecificity != rightSpecificity {
		return leftSpecificity > rightSpecificity
	}
	if left.Expression != right.Expression {
		return left.Expression < right.Expression
	}
	if left.CanonicalModelID != right.CanonicalModelID {
		return left.CanonicalModelID < right.CanonicalModelID
	}
	if left.Provider != right.Provider {
		return left.Provider < right.Provider
	}
	if left.Source != right.Source {
		return left.Source < right.Source
	}
	if left.Evidence != right.Evidence {
		return left.Evidence < right.Evidence
	}
	return left.Lifecycle < right.Lifecycle
}

// SortPatternAliases orders aliases exactly as generation resolution consumes them.
func SortPatternAliases(aliases []AliasBinding) {
	sort.Slice(aliases, func(i, j int) bool {
		return PatternAliasLess(aliases[i], aliases[j])
	})
}

// PatternAliasSpecificity reports the number of non-wildcard bytes.
func PatternAliasSpecificity(expression string) int {
	return len(expression) - strings.Count(expression, "*") - strings.Count(expression, "?")
}

// MatchPatternAlias applies the generation wildcard grammar used by aliases.
func MatchPatternAlias(pattern, value string) bool {
	patternIndex, valueIndex := 0, 0
	starIndex, starValueIndex := -1, 0
	for valueIndex < len(value) {
		if patternIndex < len(pattern) && (pattern[patternIndex] == '?' || pattern[patternIndex] == value[valueIndex]) {
			patternIndex++
			valueIndex++
			continue
		}
		if patternIndex < len(pattern) && pattern[patternIndex] == '*' {
			starIndex = patternIndex
			patternIndex++
			starValueIndex = valueIndex
			continue
		}
		if starIndex >= 0 {
			patternIndex = starIndex + 1
			starValueIndex++
			valueIndex = starValueIndex
			continue
		}
		return false
	}
	for patternIndex < len(pattern) && pattern[patternIndex] == '*' {
		patternIndex++
	}
	return patternIndex == len(pattern)
}

// PatternAliasesOverlap reports whether at least one byte string matches both
// wildcard expressions. It walks the product of the two glob automata, including
// '*' epsilon and consuming transitions, so overlap checks do not depend on a
// guessed example string.
func PatternAliasesOverlap(left, right string) bool {
	type state struct{ left, right int }
	queue := []state{{}}
	seen := map[state]struct{}{}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if _, ok := seen[current]; ok {
			continue
		}
		seen[current] = struct{}{}
		if current.left == len(left) && current.right == len(right) {
			return true
		}
		if current.left < len(left) && left[current.left] == '*' {
			queue = append(queue, state{left: current.left + 1, right: current.right})
		}
		if current.right < len(right) && right[current.right] == '*' {
			queue = append(queue, state{left: current.left, right: current.right + 1})
		}
		leftToken, leftNext, leftOK := patternConsumingTransition(left, current.left)
		rightToken, rightNext, rightOK := patternConsumingTransition(right, current.right)
		if leftOK && rightOK && patternTokensIntersect(leftToken, rightToken) {
			queue = append(queue, state{left: leftNext, right: rightNext})
		}
	}
	return false
}

func patternConsumingTransition(pattern string, index int) (byte, int, bool) {
	if index >= len(pattern) {
		return 0, index, false
	}
	token := pattern[index]
	if token == '*' {
		return token, index, true
	}
	return token, index + 1, true
}

func patternTokensIntersect(left, right byte) bool {
	return left == '*' || right == '*' || left == '?' || right == '?' || left == right
}

// ValidatePatternAliasOverlaps rejects ambiguous equal-precedence patterns.
// Overlap is safe when both aliases target the same canonical family.
func ValidatePatternAliasOverlaps(aliases []AliasBinding) error {
	for i := range aliases {
		for j := i + 1; j < len(aliases); j++ {
			if aliases[i].Precedence != aliases[j].Precedence || aliases[i].CanonicalModelID == aliases[j].CanonicalModelID {
				continue
			}
			if PatternAliasesOverlap(aliases[i].Expression, aliases[j].Expression) {
				return fmt.Errorf(
					"equal-precedence pattern aliases %q and %q overlap but target different canonicals %q and %q",
					aliases[i].Expression,
					aliases[j].Expression,
					aliases[i].CanonicalModelID,
					aliases[j].CanonicalModelID,
				)
			}
		}
	}
	return nil
}

// Store publishes complete PricingGeneration values via atomic.Pointer.
// loadedRevision advances only after a successful Publish.
// Publish is fail-closed for revision downgrades and same-revision identity
// mismatches so concurrent recovery cannot overwrite a newer memory generation.
type Store struct {
	mu             sync.Mutex
	current        atomic.Pointer[PricingGeneration]
	loadedRevision atomic.Int64
}

// Global is the process-wide authoritative runtime/admin generation store.
// Legacy billing readers remain an F2 compatibility boundary.
var Global = NewStore()

var (
	// ErrGenerationRevisionDowngrade is returned when Publish would lower loaded revision.
	ErrGenerationRevisionDowngrade = errors.New("pricing generation revision would downgrade loaded memory")
	// ErrGenerationSameRevisionMismatch is returned when the same revision is republished
	// with a different snapshot or inputs hash.
	ErrGenerationSameRevisionMismatch = errors.New("pricing generation same revision with different identity")
)

// NewStore creates an empty generation store.
func NewStore() *Store {
	return &Store{}
}

// Load returns a defensive clone of the currently published generation, or nil.
// Callers may freely mutate the result without changing authoritative memory.
func (s *Store) Load() *PricingGeneration {
	return s.loadPublished().Clone()
}

// loadPublished captures the immutable atomic pointer without cloning. It is
// deliberately package-private so future F2 hot-path readers implemented in
// pricingruntime can capture once without exposing mutable maps to callers.
func (s *Store) loadPublished() *PricingGeneration {
	if s == nil {
		return nil
	}
	return s.current.Load()
}

// LoadedRevision is the last successfully published revision.
func (s *Store) LoadedRevision() int64 {
	if s == nil {
		return 0
	}
	return s.loadedRevision.Load()
}

// Publish validates and atomically swaps a complete generation.
// On validation failure the previous pointer and loaded revision are preserved.
// Monotonic rules (fail closed):
//   - gen.Revision < loaded → rejected (no downgrade)
//   - gen.Revision == loaded → only allowed when OfficialSnapshotID and
//     BuiltFromInputsHash match the loaded generation (idempotent republish)
//   - gen.Revision > loaded → accepted
func (s *Store) Publish(gen *PricingGeneration) error {
	if s == nil {
		return fmt.Errorf("pricingruntime store is nil")
	}
	if err := gen.Validate(); err != nil {
		return err
	}
	// Publish a clone so callers cannot mutate the live generation.
	published := gen.Clone()

	s.mu.Lock()
	defer s.mu.Unlock()

	current := s.loadPublished()
	if current != nil {
		if published.Revision < current.Revision {
			return fmt.Errorf("%w: candidate=%d loaded=%d", ErrGenerationRevisionDowngrade, published.Revision, current.Revision)
		}
		if published.Revision == current.Revision {
			if strings.TrimSpace(published.OfficialSnapshotID) != strings.TrimSpace(current.OfficialSnapshotID) ||
				strings.TrimSpace(published.BuiltFromInputsHash) != strings.TrimSpace(current.BuiltFromInputsHash) {
				return fmt.Errorf("%w: revision=%d candidate_snapshot=%q loaded_snapshot=%q",
					ErrGenerationSameRevisionMismatch,
					published.Revision,
					published.OfficialSnapshotID,
					current.OfficialSnapshotID,
				)
			}
			// Idempotent same-identity republish: keep existing pointer.
			return nil
		}
	}

	s.current.Store(published)
	s.loadedRevision.Store(published.Revision)
	return nil
}

// PublishOnly recovers a previously built generation without rebuilding inputs.
// Used by C2 after DB commit leaves memory on the old generation.
func (s *Store) PublishOnly(gen *PricingGeneration) error {
	return s.Publish(gen)
}

// ClearForTest resets the store; tests only.
// Prefer SnapshotForTest + RestoreForTest (or SwapForTest) so concurrent/sequential
// tests can save and restore prior state without relaxing production monotonicity.
func (s *Store) ClearForTest() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current.Store(nil)
	s.loadedRevision.Store(0)
}

// StoreSnapshotForTest captures generation pointer + loaded revision for tests.
// Production runtime never constructs or restores these snapshots.
type StoreSnapshotForTest struct {
	generation *PricingGeneration
	revision   int64
}

// SnapshotForTest captures the current store state. Tests only.
func (s *Store) SnapshotForTest() StoreSnapshotForTest {
	if s == nil {
		return StoreSnapshotForTest{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return StoreSnapshotForTest{
		generation: s.current.Load(),
		revision:   s.loadedRevision.Load(),
	}
}

// RestoreForTest restores a snapshot from SnapshotForTest/SwapForTest. Tests only.
// This intentionally bypasses Publish monotonic checks so tests can reinstall a
// prior complete generation after isolation; production never calls it.
func (s *Store) RestoreForTest(snap StoreSnapshotForTest) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current.Store(snap.generation)
	s.loadedRevision.Store(snap.revision)
}

// SwapForTest replaces store contents with gen (or empty when gen is nil) and
// returns the previous snapshot for later RestoreForTest. Tests only.
// Does not run Publish validation/monotonic checks; callers that need those
// must use Publish. Production runtime never calls this.
func (s *Store) SwapForTest(gen *PricingGeneration) StoreSnapshotForTest {
	if s == nil {
		return StoreSnapshotForTest{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := StoreSnapshotForTest{
		generation: s.current.Load(),
		revision:   s.loadedRevision.Load(),
	}
	if gen == nil {
		s.current.Store(nil)
		s.loadedRevision.Store(0)
		return prev
	}
	published := gen.Clone()
	s.current.Store(published)
	s.loadedRevision.Store(published.Revision)
	return prev
}
