package gemini

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/pkg/pricingruntime"
)

// ParseVeoDurationSeconds extracts durationSeconds from metadata. The caller
// supplies the captured policy default; request parsing owns no billing value.
func ParseVeoDurationSeconds(metadata map[string]any, defaultSeconds int) int {
	if metadata == nil {
		return defaultSeconds
	}
	v, ok := metadata["durationSeconds"]
	if !ok {
		return defaultSeconds
	}
	switch n := v.(type) {
	case float64:
		if int(n) > 0 {
			return int(n)
		}
	case int:
		if n > 0 {
			return n
		}
	}
	return defaultSeconds
}

// ParseVeoResolution extracts resolution from metadata. An omitted/invalid
// value stays empty so billing can use the captured default_resolution ratio.
func ParseVeoResolution(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	v, ok := metadata["resolution"]
	if !ok {
		return ""
	}
	if s, ok := v.(string); ok && s != "" {
		return strings.ToLower(s)
	}
	return ""
}

// ResolveVeoDuration returns the effective duration in seconds.
// Priority: metadata["durationSeconds"] > stdDuration > stdSeconds > policy default.
func ResolveVeoDuration(metadata map[string]any, stdDuration int, stdSeconds string, defaultSeconds int) int {
	if metadata != nil {
		if _, exists := metadata["durationSeconds"]; exists {
			return ParseVeoDurationSeconds(metadata, defaultSeconds)
		}
	}
	if stdDuration > 0 {
		return stdDuration
	}
	if s, err := strconv.Atoi(stdSeconds); err == nil && s > 0 {
		return s
	}
	return defaultSeconds
}

// ResolveVeoResolution returns the effective request resolution in lowercase.
// Empty means the provider/request default; its multiplier is policy-owned.
func ResolveVeoResolution(metadata map[string]any, stdSize string) string {
	if metadata != nil {
		if _, exists := metadata["resolution"]; exists {
			return ParseVeoResolution(metadata)
		}
	}
	if stdSize != "" {
		return SizeToVeoResolution(stdSize)
	}
	return ""
}

// VeoBillingRatios resolves Veo duration and resolution billing exclusively
// from the immutable modifier policy captured with the base pricing decision.
func VeoBillingRatios(decision pricingruntime.BillingDecision, modelName string, metadata map[string]any, duration int, seconds, size string) (map[string]float64, error) {
	policy, err := pricingruntime.ParseModifierPolicy(decision)
	if err != nil {
		return nil, err
	}
	defaultSeconds, ok := policy.TaskRatio("veo", "default_seconds")
	if !ok || defaultSeconds <= 0 {
		return nil, fmt.Errorf("veo modifier policy missing positive default_seconds")
	}
	defaultResolution, ok := policy.TaskRatio("veo", "default_resolution")
	if !ok || defaultResolution <= 0 {
		return nil, fmt.Errorf("veo modifier policy missing positive default_resolution")
	}

	resolutionRatio := defaultResolution
	if ResolveVeoResolution(metadata, size) == "4k" {
		resolutionRatio, ok = policy.TaskRatio("veo", "4k:"+modelName)
		if !ok || resolutionRatio <= 0 {
			return nil, fmt.Errorf("veo modifier policy missing positive 4k ratio for model %q", modelName)
		}
	}
	return map[string]float64{
		"seconds":    float64(ResolveVeoDuration(metadata, duration, seconds, int(defaultSeconds))),
		"resolution": resolutionRatio,
	}, nil
}

// SizeToVeoResolution converts a "WxH" size string to a Veo resolution label.
func SizeToVeoResolution(size string) string {
	parts := strings.SplitN(strings.ToLower(size), "x", 2)
	if len(parts) != 2 {
		return ""
	}
	w, _ := strconv.Atoi(parts[0])
	h, _ := strconv.Atoi(parts[1])
	maxDim := w
	if h > maxDim {
		maxDim = h
	}
	if maxDim >= 3840 {
		return "4k"
	}
	if maxDim >= 1920 {
		return "1080p"
	}
	return "720p"
}

// SizeToVeoAspectRatio converts a "WxH" size string to a Veo aspect ratio.
func SizeToVeoAspectRatio(size string) string {
	parts := strings.SplitN(strings.ToLower(size), "x", 2)
	if len(parts) != 2 {
		return "16:9"
	}
	w, _ := strconv.Atoi(parts[0])
	h, _ := strconv.Atoi(parts[1])
	if w <= 0 || h <= 0 {
		return "16:9"
	}
	if h > w {
		return "9:16"
	}
	return "16:9"
}
