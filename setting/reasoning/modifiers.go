package reasoning

import (
	"strings"
)

type ModelModifier struct {
	Key   string
	Value string
}

type ModelModifierSpec struct {
	Raw       string
	Base      string
	Modifiers []ModelModifier
}

func (s ModelModifierSpec) HasModifiers() bool {
	return len(s.Modifiers) > 0
}

// ParseModelModifiers removes only a contiguous trailing chain of @key:value
func ParseModelModifiers(modelName string) ModelModifierSpec {
	spec := ModelModifierSpec{Raw: modelName, Base: modelName}
	parts := strings.Split(modelName, "@")
	if len(parts) < 2 {
		return spec
	}
	end := len(parts) - 1
	var modifiers []ModelModifier
	for end >= 1 {
		key, value, ok := parseModelModifierSegment(parts[end])
		if !ok {
			break
		}
		modifiers = append([]ModelModifier{{Key: key, Value: value}}, modifiers...)
		end--
	}
	if len(modifiers) == 0 {
		return spec
	}
	spec.Base = strings.Join(parts[:end+1], "@")
	spec.Modifiers = modifiers
	return spec
}

func parseModelModifierSegment(segment string) (string, string, bool) {
	key, value, ok := strings.Cut(segment, ":")
	if !ok {
		return "", "", false
	}
	key = strings.ToLower(strings.TrimSpace(key))
	if key == "" || strings.TrimSpace(value) == "" {
		return "", "", false
	}
	switch key {
	case "thinking", "effort", "temperature", "topp":
		return key, strings.TrimSpace(value), true
	default:
		return "", "", false
	}
}

// CanonicalBillingModelNames returns specificity-descending billing name
// candidates derived from explicit @thinking/@effort modifiers. Temperature
// and topp never appear. The raw request name and bare base are omitted.
func CanonicalBillingModelNames(modelName string) []string {
	spec := ParseModelModifiers(modelName)
	if !spec.HasModifiers() {
		return nil
	}
	last := make(map[string]int, len(spec.Modifiers))
	for index, modifier := range spec.Modifiers {
		last[modifier.Key] = index
	}
	thinking := ""
	effort := ""
	for index, modifier := range spec.Modifiers {
		if last[modifier.Key] != index {
			continue
		}
		switch modifier.Key {
		case "thinking":
			switch strings.ToLower(modifier.Value) {
			case "off", "false", "none", "disable", "disabled":
				thinking = "off"
			default:
				thinking = "on"
			}
		case "effort":
			effort = strings.ToLower(modifier.Value)
			if effort == "none" {
				thinking = "off"
			} else if thinking == "" {
				thinking = "on"
			}
		}
	}
	if thinking == "" {
		return nil
	}
	var names []string
	if effort != "" && effort != "none" {
		names = append(names, spec.Base+"@effort:"+effort+"@thinking:"+thinking)
	}
	names = append(names, spec.Base+"@thinking:"+thinking)
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" || name == spec.Base {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func billingNameCandidates(modelName string) []string {
	candidates := []string{modelName}
	candidates = append(candidates, CanonicalBillingModelNames(modelName)...)
	spec := ParseModelModifiers(modelName)
	if spec.Base != "" && spec.Base != modelName {
		candidates = append(candidates, spec.Base)
	}
	seen := make(map[string]struct{}, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, name := range candidates {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

// BillingNameCandidates is the exported lookup ladder for pricingruntime.
func BillingNameCandidates(modelName string) []string {
	return billingNameCandidates(modelName)
}
