package pricingruntime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

const (
	// CompletePricingConfigSchemaV1 is the only pricing config schema accepted by billing capture.
	CompletePricingConfigSchemaV1 = 1

	PricingModePerToken   = "per-token"
	PricingModePerRequest = "per-request"
	PricingModeTieredExpr = "tiered_expr"
)

// CompletePricingConfig is the neutral, generation-bound schema v1 pricing
// document consumed by billing. Pointer-valued numbers preserve the distinction
// between a missing field and an explicitly configured zero.
type CompletePricingConfig struct {
	SchemaVersion        int      `json:"schema_version"`
	Mode                 string   `json:"mode"`
	Price                *float64 `json:"price,omitempty"`
	Ratio                *float64 `json:"ratio,omitempty"`
	CompletionRatio      *float64 `json:"completion_ratio,omitempty"`
	CacheRatio           *float64 `json:"cache_ratio,omitempty"`
	CreateCacheRatio     *float64 `json:"create_cache_ratio,omitempty"`
	CreateCache5mRatio   *float64 `json:"create_cache_5m_ratio,omitempty"`
	CreateCache1hRatio   *float64 `json:"create_cache_1h_ratio,omitempty"`
	ImageRatio           *float64 `json:"image_ratio,omitempty"`
	AudioRatio           *float64 `json:"audio_ratio,omitempty"`
	AudioCompletionRatio *float64 `json:"audio_completion_ratio,omitempty"`
	BillingExpr          string   `json:"billing_expr,omitempty"`
}

// Validate checks schema version, mode-specific completeness, and every
// numeric value. It does not normalize or fill defaults.
func (c CompletePricingConfig) Validate() error {
	if c.SchemaVersion != CompletePricingConfigSchemaV1 {
		return fmt.Errorf("unsupported pricing config schema version %d", c.SchemaVersion)
	}

	numbers := []struct {
		name  string
		value *float64
	}{
		{name: "price", value: c.Price},
		{name: "ratio", value: c.Ratio},
		{name: "completion_ratio", value: c.CompletionRatio},
		{name: "cache_ratio", value: c.CacheRatio},
		{name: "create_cache_ratio", value: c.CreateCacheRatio},
		{name: "create_cache_5m_ratio", value: c.CreateCache5mRatio},
		{name: "create_cache_1h_ratio", value: c.CreateCache1hRatio},
		{name: "image_ratio", value: c.ImageRatio},
		{name: "audio_ratio", value: c.AudioRatio},
		{name: "audio_completion_ratio", value: c.AudioCompletionRatio},
	}
	for _, number := range numbers {
		if number.value != nil && (math.IsNaN(*number.value) || math.IsInf(*number.value, 0) || *number.value < 0) {
			return fmt.Errorf("%s must be finite and non-negative", number.name)
		}
	}

	switch c.Mode {
	case PricingModePerRequest:
		if c.Price == nil {
			return fmt.Errorf("per-request pricing requires price (use explicit 0 when free)")
		}
		if c.Ratio != nil || c.CompletionRatio != nil || c.CacheRatio != nil ||
			c.CreateCacheRatio != nil || c.CreateCache5mRatio != nil || c.CreateCache1hRatio != nil ||
			c.ImageRatio != nil || c.AudioRatio != nil || c.AudioCompletionRatio != nil ||
			strings.TrimSpace(c.BillingExpr) != "" {
			return fmt.Errorf("per-request pricing only allows price")
		}
	case PricingModeTieredExpr:
		if strings.TrimSpace(c.BillingExpr) == "" {
			return fmt.Errorf("tiered_expr pricing requires billing_expr")
		}
		if c.Price != nil {
			return fmt.Errorf("tiered_expr pricing does not allow price")
		}
	case PricingModePerToken:
		required := []struct {
			name  string
			value *float64
		}{
			{name: "ratio", value: c.Ratio},
			{name: "completion_ratio", value: c.CompletionRatio},
			{name: "cache_ratio", value: c.CacheRatio},
			{name: "create_cache_5m_ratio", value: c.CreateCache5mRatio},
			{name: "create_cache_1h_ratio", value: c.CreateCache1hRatio},
			{name: "image_ratio", value: c.ImageRatio},
			{name: "audio_ratio", value: c.AudioRatio},
			{name: "audio_completion_ratio", value: c.AudioCompletionRatio},
		}
		for _, field := range required {
			if field.value == nil {
				return fmt.Errorf("per-token pricing requires %s (use explicit 0)", field.name)
			}
		}
		if c.Price != nil {
			return fmt.Errorf("per-token pricing does not allow price")
		}
		if strings.TrimSpace(c.BillingExpr) != "" {
			return fmt.Errorf("per-token pricing does not allow billing_expr")
		}
	default:
		return fmt.Errorf("unsupported pricing mode %q", c.Mode)
	}
	return nil
}

func parseCompletePricingConfig(raw string) (CompletePricingConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return CompletePricingConfig{}, fmt.Errorf("pricing config JSON is required")
	}
	var config CompletePricingConfig
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return CompletePricingConfig{}, fmt.Errorf("decode pricing config JSON: %w", err)
	}
	if err := requireJSONEnd(decoder); err != nil {
		return CompletePricingConfig{}, fmt.Errorf("decode pricing config JSON: %w", err)
	}
	if err := config.Validate(); err != nil {
		return CompletePricingConfig{}, err
	}
	return config, nil
}

func requireJSONEnd(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("multiple JSON values are not allowed")
		}
		return err
	}
	return nil
}

// BillingDecision is a detached billing snapshot captured from exactly one
// published PricingGeneration.
type BillingDecision struct {
	RequestedModelID     string
	CanonicalModelID     string
	Authority            Authority
	Config               CompletePricingConfig
	ConfigJSON           string
	ConfigHash           string
	PolicyKey            string
	PolicyJSON           string
	PolicyHash           string
	Revision             int64
	OfficialSnapshotID   string
	GenerationInputsHash string
}

var (
	ErrPricingGenerationUnavailable = errors.New("pricing generation is unavailable")
	ErrRequestedModelIDRequired     = errors.New("requested model id is required")
	ErrModelUnpriced                = errors.New("model is unpriced")
	ErrInvalidPricingConfig         = errors.New("pricing config is invalid")
	ErrPolicyNotFound               = errors.New("billing modifier policy not found")
	ErrInvalidPolicy                = errors.New("billing modifier policy is invalid")
)

// ModelUnpricedError identifies a fail-closed unpriced model resolution.
type ModelUnpricedError struct {
	RequestedModelID string
	CanonicalModelID string
}

func (e *ModelUnpricedError) Error() string {
	if e == nil {
		return ErrModelUnpriced.Error()
	}
	return fmt.Sprintf("%s: requested=%q canonical=%q", ErrModelUnpriced, e.RequestedModelID, e.CanonicalModelID)
}

// Is makes every ModelUnpricedError match ErrModelUnpriced with errors.Is.
func (e *ModelUnpricedError) Is(target error) bool {
	return target == ErrModelUnpriced
}

// InvalidPricingConfigError reports a malformed or incomplete captured config.
type InvalidPricingConfigError struct {
	RequestedModelID string
	CanonicalModelID string
	Err              error
}

func (e *InvalidPricingConfigError) Error() string {
	if e == nil {
		return ErrInvalidPricingConfig.Error()
	}
	return fmt.Sprintf("%s: requested=%q canonical=%q: %v", ErrInvalidPricingConfig, e.RequestedModelID, e.CanonicalModelID, e.Err)
}

func (e *InvalidPricingConfigError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *InvalidPricingConfigError) Is(target error) bool {
	return target == ErrInvalidPricingConfig
}

// MissingPolicyError reports a requested policy absent from the captured generation.
type MissingPolicyError struct {
	PolicyKey string
}

func (e *MissingPolicyError) Error() string {
	if e == nil {
		return ErrPolicyNotFound.Error()
	}
	return fmt.Sprintf("%s: policy_key=%q", ErrPolicyNotFound, e.PolicyKey)
}

func (e *MissingPolicyError) Is(target error) bool {
	return target == ErrPolicyNotFound
}

// InvalidPolicyError reports an incomplete or malformed policy snapshot.
type InvalidPolicyError struct {
	PolicyKey string
	Err       error
}

func (e *InvalidPolicyError) Error() string {
	if e == nil {
		return ErrInvalidPolicy.Error()
	}
	return fmt.Sprintf("%s: policy_key=%q: %v", ErrInvalidPolicy, e.PolicyKey, e.Err)
}

func (e *InvalidPolicyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (e *InvalidPolicyError) Is(target error) bool {
	return target == ErrInvalidPolicy
}

// CaptureBilling captures a billing decision from the process-wide store.
func CaptureBilling(requestedModelID, policyKey string) (BillingDecision, error) {
	return Global.CaptureBilling(requestedModelID, policyKey)
}

// CaptureBilling loads the published pointer exactly once and resolves every
// decision field only from that immutable generation. It never calls Load or
// clones the generation.
func (s *Store) CaptureBilling(requestedModelID, policyKey string) (BillingDecision, error) {
	requested := strings.TrimSpace(requestedModelID)
	if requested == "" {
		return BillingDecision{}, ErrRequestedModelIDRequired
	}
	if s == nil {
		return BillingDecision{}, ErrPricingGenerationUnavailable
	}

	generation := s.current.Load()
	if generation == nil {
		return BillingDecision{}, ErrPricingGenerationUnavailable
	}

	canonical := generation.ResolveCanonicalModelID(requested)
	price, found := generation.Prices[canonical]
	if !found || price.Authority == AuthorityUnpriced {
		return BillingDecision{}, &ModelUnpricedError{
			RequestedModelID: requested,
			CanonicalModelID: canonical,
		}
	}
	if price.Authority != AuthorityLocal && price.Authority != AuthorityOfficial {
		return BillingDecision{}, &InvalidPricingConfigError{
			RequestedModelID: requested,
			CanonicalModelID: canonical,
			Err:              fmt.Errorf("invalid pricing authority %q", price.Authority),
		}
	}
	if price.CanonicalModelID != canonical {
		return BillingDecision{}, &InvalidPricingConfigError{
			RequestedModelID: requested,
			CanonicalModelID: canonical,
			Err:              fmt.Errorf("price canonical id %q does not match generation key", price.CanonicalModelID),
		}
	}
	if strings.TrimSpace(price.ConfigHash) == "" {
		return BillingDecision{}, &InvalidPricingConfigError{
			RequestedModelID: requested,
			CanonicalModelID: canonical,
			Err:              fmt.Errorf("config hash is required"),
		}
	}
	config, err := parseCompletePricingConfig(price.ConfigJSON)
	if err != nil {
		return BillingDecision{}, &InvalidPricingConfigError{
			RequestedModelID: requested,
			CanonicalModelID: canonical,
			Err:              err,
		}
	}

	decision := BillingDecision{
		RequestedModelID:     requested,
		CanonicalModelID:     canonical,
		Authority:            price.Authority,
		Config:               config,
		ConfigJSON:           price.ConfigJSON,
		ConfigHash:           price.ConfigHash,
		Revision:             generation.Revision,
		OfficialSnapshotID:   generation.OfficialSnapshotID,
		GenerationInputsHash: generation.BuiltFromInputsHash,
	}

	capturedPolicyKey := strings.TrimSpace(policyKey)
	if capturedPolicyKey == "" {
		return decision, nil
	}
	policy, found := generation.ModifierPolicies[capturedPolicyKey]
	if !found {
		return BillingDecision{}, &MissingPolicyError{PolicyKey: capturedPolicyKey}
	}
	if err := validateCapturedPolicy(capturedPolicyKey, policy); err != nil {
		return BillingDecision{}, &InvalidPolicyError{PolicyKey: capturedPolicyKey, Err: err}
	}
	decision.PolicyKey = capturedPolicyKey
	decision.PolicyJSON = policy.PolicyJSON
	decision.PolicyHash = policy.PolicyHash
	return decision, nil
}

func validateCapturedPolicy(key string, policy ModifierPolicy) error {
	if policy.PolicyKey != key {
		return fmt.Errorf("record policy key %q does not match generation key", policy.PolicyKey)
	}
	if policy.SchemaVersion != ModifierPolicySchemaV1 {
		return fmt.Errorf("unsupported policy schema version %d", policy.SchemaVersion)
	}
	_, err := ParseModifierPolicySnapshot(key, policy.PolicyJSON, policy.PolicyHash)
	return err
}
