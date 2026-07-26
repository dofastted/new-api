package model

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

// LoadOptionAuthorityReadOnly loads primary `options` rows required by pricing
// cutover inventory into OptionMap and applies them to live ratio_setting maps
// via updateOptionMap.
//
// Scope is the explicit allowlist ratio_setting.CutoverPricingOptionKeys
// (ModelPrice/ModelRatio/Cache*/Image/Audio* …). Unrelated options such as
// GroupGroupRatio are never parsed and never mutate globals—even when malformed.
//
// Relevant keys that fail JSON/ratio parsing fail closed. Error text names the
// option key and error class only; raw option values (possible secrets) are never
// embedded.
//
// It never calls UpdateOption, FirstOrCreate, seed writers, or default
// persistence. Callers should typically run ratio_setting.InitRatioSettings()
// first so compile-time defaults exist, then this loader overlays operator
// options from the already-opened (preferably read-only) DB.
func LoadOptionAuthorityReadOnly() error {
	if DB == nil {
		return fmt.Errorf("database is not initialized")
	}

	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	common.OptionMapRWMutex.Unlock()

	// Read all raw rows first so fingerprint/callers can still inspect the full
	// table; application into authority globals is allowlist-scoped below.
	options, err := AllOption()
	if err != nil {
		return fmt.Errorf("load option authority read-only: %w", err)
	}

	for _, option := range options {
		if option == nil || !ratio_setting.IsCutoverPricingOptionKey(option.Key) {
			continue
		}
		if err := updateOptionMap(option.Key, option.Value); err != nil {
			return fmt.Errorf("apply cutover pricing option authority %q: %s", option.Key, optionAuthorityErrorClass(err))
		}
	}
	return nil
}

// optionAuthorityErrorClass returns a short parse/apply class without embedding
// option payloads (which may contain operator secrets or large maps).
func optionAuthorityErrorClass(err error) string {
	if err == nil {
		return "unknown error"
	}
	msg := strings.TrimSpace(err.Error())
	if msg == "" {
		return "malformed option value"
	}
	// Defense in depth: drop anything that looks like a JSON object/array payload
	// if a lower layer ever interpolates the raw value into the error string.
	if i := strings.IndexAny(msg, "{["); i >= 0 {
		trimmed := strings.TrimSpace(msg[:i])
		if trimmed != "" {
			return trimmed
		}
		return "malformed option value"
	}
	return msg
}
