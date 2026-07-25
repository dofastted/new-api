package pricingruntime

import (
	"errors"
	"fmt"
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
	Precedence       int       `json:"precedence"`
}

// ResolvedPrice is one immutable canonical family price decision.
type ResolvedPrice struct {
	CanonicalModelID string    `json:"canonical_model_id"`
	Authority        Authority `json:"authority"`
	Provider         string    `json:"provider,omitempty"`
	ConfigJSON       string    `json:"config_json,omitempty"`
	ConfigHash       string    `json:"config_hash,omitempty"`
	OfficialStale    bool      `json:"official_stale,omitempty"`
	OfficialRetired  bool      `json:"official_retired,omitempty"`
	SourceURL        string    `json:"source_url,omitempty"`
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
	Revision             int64                     `json:"revision"`
	OfficialSnapshotID   string                    `json:"official_snapshot_id,omitempty"`
	ExactAliases         map[string]string         `json:"exact_aliases"`
	PatternAliases       []AliasBinding            `json:"pattern_aliases"`
	Prices               map[string]ResolvedPrice  `json:"prices"`
	ModifierPolicies     map[string]ModifierPolicy  `json:"modifier_policies"`
	BuiltFromInputsHash  string                    `json:"built_from_inputs_hash,omitempty"`
	Shadow               bool                      `json:"shadow"`
}

// Validate ensures the generation is complete enough to publish.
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
	if g.Prices == nil {
		return fmt.Errorf("prices map is required")
	}
	if g.ModifierPolicies == nil {
		return fmt.Errorf("modifier policies map is required")
	}
	for canonical, price := range g.Prices {
		if price.CanonicalModelID == "" {
			return fmt.Errorf("price for %s missing canonical id", canonical)
		}
		if price.Authority == "" {
			return fmt.Errorf("price for %s missing authority", canonical)
		}
	}
	return nil
}

// Clone returns a deep-ish copy suitable for tests; maps are copied shallowly
// enough that mutation of the clone does not affect the published generation.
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

// Store publishes complete PricingGeneration values via atomic.Pointer.
// loadedRevision advances only after a successful Publish.
// Publish is fail-closed for revision downgrades and same-revision identity
// mismatches so concurrent recovery cannot overwrite a newer memory generation.
type Store struct {
	mu             sync.Mutex
	current        atomic.Pointer[PricingGeneration]
	loadedRevision atomic.Int64
}

// Global is the process-wide shadow store. Billing readers do not use it yet.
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

// Load returns the currently published generation, or nil.
func (s *Store) Load() *PricingGeneration {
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

	current := s.current.Load()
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
