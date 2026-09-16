package pricingruntime

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
)

const ModifierPolicySchemaV1 = 1

var ErrInvalidModifierPolicy = errors.New("billing modifier policy is invalid")

// ModifierPolicyDocument is the neutral schema consumed by runtime billing.
// Pointer-free numeric maps preserve explicit zero values through the separate
// presence boolean returned by evaluator lookups.
type ModifierPolicyDocument struct {
	SchemaVersion int                           `json:"schema_version"`
	Origin        string                        `json:"origin,omitempty"`
	ToolPrices    map[string]float64            `json:"tool_prices,omitempty"`
	ImageQuality  map[string]map[string]float64 `json:"image_quality_size_prices,omitempty"`
	GeminiAudio   map[string]float64            `json:"gemini_audio_prices,omitempty"`
	TaskRatios    map[string]map[string]float64 `json:"task_ratios,omitempty"`
	TaskFormulas  []ModifierPolicyTaskFormula   `json:"task_formulas,omitempty"`
	Notes         []string                      `json:"notes,omitempty"`
}

// ModifierPolicyTaskFormula records the source and interpretation of migrated
// task ratios. Runtime settlement consumes TaskRatios; formulas remain audit
// metadata and are included in the captured content hash.
type ModifierPolicyTaskFormula struct {
	Adaptor     string             `json:"adaptor"`
	Source      string             `json:"source"`
	Description string             `json:"description"`
	Defaults    map[string]float64 `json:"defaults,omitempty"`
	Rules       []string           `json:"rules,omitempty"`
}

// ModifierPolicyEvaluator is an immutable evaluator bound to one captured
// policy identity and content hash.
type ModifierPolicyEvaluator struct {
	policyKey  string
	policyHash string
	document   ModifierPolicyDocument
}

// ParseModifierPolicy validates and parses the modifier policy frozen in a
// billing decision. Missing identity, malformed content, unsupported schema,
// invalid numeric values, and content/hash mismatches all fail closed.
func ParseModifierPolicy(decision BillingDecision) (ModifierPolicyEvaluator, error) {
	return ParseModifierPolicySnapshot(decision.PolicyKey, decision.PolicyJSON, decision.PolicyHash)
}

// ParseModifierPolicySnapshot is the field-oriented form used when a caller
// already has a detached policy snapshot rather than a complete decision.
func ParseModifierPolicySnapshot(policyKey, policyJSON, policyHash string) (ModifierPolicyEvaluator, error) {
	key := strings.TrimSpace(policyKey)
	if key == "" || key != policyKey {
		return ModifierPolicyEvaluator{}, invalidModifierPolicy("policy key is required and must be canonical")
	}
	if strings.TrimSpace(policyJSON) == "" {
		return ModifierPolicyEvaluator{}, invalidModifierPolicy("policy JSON is required")
	}
	hash := strings.TrimSpace(policyHash)
	decodedHash, err := hex.DecodeString(hash)
	if err != nil || len(decodedHash) != sha256.Size {
		return ModifierPolicyEvaluator{}, invalidModifierPolicy("policy hash must be a SHA-256 hex digest")
	}

	var document ModifierPolicyDocument
	if err := common.UnmarshalJsonStr(policyJSON, &document); err != nil {
		return ModifierPolicyEvaluator{}, invalidModifierPolicy("decode policy JSON: %v", err)
	}
	if err := validateModifierPolicyDocument(document); err != nil {
		return ModifierPolicyEvaluator{}, invalidModifierPolicy("%v", err)
	}

	payload, err := marshalNormalizedModifierPolicyDocument(document)
	if err != nil {
		return ModifierPolicyEvaluator{}, invalidModifierPolicy("normalize policy JSON: %v", err)
	}
	sum := sha256.Sum256(payload)
	if !strings.EqualFold(hash, hex.EncodeToString(sum[:])) {
		return ModifierPolicyEvaluator{}, invalidModifierPolicy("policy content hash does not match captured hash")
	}

	return ModifierPolicyEvaluator{
		policyKey:  key,
		policyHash: strings.ToLower(hash),
		document:   normalizeModifierPolicyDocument(document),
	}, nil
}

func invalidModifierPolicy(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidModifierPolicy, fmt.Sprintf(format, args...))
}

// PolicyKey returns the captured policy identity validated by the parser.
func (e ModifierPolicyEvaluator) PolicyKey() string { return e.policyKey }

// PolicyHash returns the canonical lowercase captured content hash.
func (e ModifierPolicyEvaluator) PolicyHash() string { return e.policyHash }

// ToolPrice returns a per-1K-call price. Lookup order is longest matching model
// prefix and then the exact tool default. The boolean distinguishes explicit
// zero from a missing price.
func (e ModifierPolicyEvaluator) ToolPrice(toolName, modelName string) (float64, bool) {
	return deterministicPrefixLookup(e.document.ToolPrices, toolName, modelName)
}

// ImageGenerationPrice returns the per-call quality/size price. The boolean
// distinguishes an explicit zero from an absent quality or size.
func (e ModifierPolicyEvaluator) ImageGenerationPrice(quality, size string) (float64, bool) {
	sizes, ok := e.document.ImageQuality[quality]
	if !ok {
		return 0, false
	}
	price, ok := sizes[size]
	return price, ok
}

// GeminiAudioPrice returns the per-million-token model-prefix price. The
// boolean distinguishes an explicit zero from no matching model policy.
func (e ModifierPolicyEvaluator) GeminiAudioPrice(modelName string) (float64, bool) {
	return deterministicPrefixLookup(e.document.GeminiAudio, "", modelName)
}

// TaskRatio returns one migrated task multiplier by scope and ratio key. Veo
// 4K keys are model-family prefixes and use deterministic longest-prefix
// matching against "4k:<fullModel>"; every other task-ratio key is exact.
func (e ModifierPolicyEvaluator) TaskRatio(scope, ratioKey string) (float64, bool) {
	ratios, ok := e.document.TaskRatios[scope]
	if !ok {
		return 0, false
	}
	if scope == "veo" && strings.HasPrefix(ratioKey, "4k:") {
		return deterministicPrefixLookup(ratios, "", ratioKey)
	}
	ratio, ok := ratios[ratioKey]
	return ratio, ok
}

// deterministicPrefixLookup makes map iteration irrelevant. Equal-length
// matches are resolved by lexical key order, matching the migration inventory's
// deterministic ordering.
func deterministicPrefixLookup(values map[string]float64, namespace, value string) (float64, bool) {
	if len(values) == 0 {
		return 0, false
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	bestLength := -1
	var best float64
	found := false
	for _, key := range keys {
		var prefix string
		if namespace == "" {
			prefix = strings.TrimSuffix(key, "*")
		} else {
			marker := namespace + ":"
			if !strings.HasPrefix(key, marker) {
				continue
			}
			prefix = strings.TrimSuffix(strings.TrimPrefix(key, marker), "*")
		}
		if strings.HasPrefix(value, prefix) && len(prefix) > bestLength {
			bestLength = len(prefix)
			best = values[key]
			found = true
		}
	}
	if found {
		return best, true
	}
	if namespace != "" {
		best, found = values[namespace]
		return best, found
	}
	return 0, false
}

func validateModifierPolicyDocument(document ModifierPolicyDocument) error {
	if document.SchemaVersion != ModifierPolicySchemaV1 {
		return fmt.Errorf("unsupported schema_version %d", document.SchemaVersion)
	}
	if err := validateModifierFloatMap("tool_prices", document.ToolPrices); err != nil {
		return err
	}
	for quality, sizes := range document.ImageQuality {
		if strings.TrimSpace(quality) == "" {
			return fmt.Errorf("image_quality_size_prices contains an empty quality")
		}
		if err := validateModifierFloatMap("image_quality_size_prices."+quality, sizes); err != nil {
			return err
		}
	}
	if err := validateModifierFloatMap("gemini_audio_prices", document.GeminiAudio); err != nil {
		return err
	}
	for adaptor, ratios := range document.TaskRatios {
		if strings.TrimSpace(adaptor) == "" {
			return fmt.Errorf("task_ratios contains an empty adaptor")
		}
		if err := validateModifierFloatMap("task_ratios."+adaptor, ratios); err != nil {
			return err
		}
	}
	for i, formula := range document.TaskFormulas {
		if strings.TrimSpace(formula.Adaptor) == "" || strings.TrimSpace(formula.Source) == "" {
			return fmt.Errorf("task_formulas[%d] requires adaptor and source", i)
		}
		if err := validateModifierFloatMap(fmt.Sprintf("task_formulas[%d].defaults", i), formula.Defaults); err != nil {
			return err
		}
	}
	return nil
}

func validateModifierFloatMap(name string, values map[string]float64) error {
	for key, value := range values {
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("%s contains an empty key", name)
		}
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return fmt.Errorf("%s.%s must be finite and non-negative", name, key)
		}
	}
	return nil
}

func marshalNormalizedModifierPolicyDocument(document ModifierPolicyDocument) ([]byte, error) {
	return common.Marshal(normalizeModifierPolicyDocument(document))
}

func normalizeModifierPolicyDocument(document ModifierPolicyDocument) ModifierPolicyDocument {
	document.Origin = strings.TrimSpace(document.Origin)
	if len(document.TaskFormulas) > 1 {
		sort.SliceStable(document.TaskFormulas, func(i, j int) bool {
			if document.TaskFormulas[i].Adaptor == document.TaskFormulas[j].Adaptor {
				return document.TaskFormulas[i].Source < document.TaskFormulas[j].Source
			}
			return document.TaskFormulas[i].Adaptor < document.TaskFormulas[j].Adaptor
		})
	}
	for i := range document.TaskFormulas {
		if len(document.TaskFormulas[i].Rules) > 1 {
			rules := append([]string(nil), document.TaskFormulas[i].Rules...)
			sort.Strings(rules)
			document.TaskFormulas[i].Rules = rules
		}
	}
	if len(document.Notes) > 1 {
		notes := append([]string(nil), document.Notes...)
		sort.Strings(notes)
		document.Notes = notes
	}
	return document
}
