package model

import (
	"fmt"

	"github.com/QuantumNous/new-api/common"
)

// LoadOptionAuthorityReadOnly loads primary `options` rows into OptionMap and
// applies them to live ratio_setting / related in-memory maps via updateOptionMap.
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

	options, err := AllOption()
	if err != nil {
		return fmt.Errorf("load option authority read-only: %w", err)
	}
	for _, option := range options {
		if err := updateOptionMap(option.Key, option.Value); err != nil {
			return fmt.Errorf("apply option authority %q: %w", option.Key, err)
		}
	}
	return nil
}
