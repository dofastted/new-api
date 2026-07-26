package common

import (
	"os"
	"strings"

	"github.com/QuantumNous/new-api/constant"
)

// ParseTaskPricePatches parses a comma-separated TASK_PRICE_PATCH value into a
// stable, de-blanked model-name list. Pure: no env IO, no side effects.
func ParseTaskPricePatches(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// LoadTaskPricePatchesFromEnv parses TASK_PRICE_PATCH from the process
// environment into constant.TaskPricePatches. It does not run InitEnv or any
// other env side effects (log dir creation, flag parsing, secrets, etc.).
func LoadTaskPricePatchesFromEnv() {
	constant.TaskPricePatches = ParseTaskPricePatches(os.Getenv("TASK_PRICE_PATCH"))
}

// LoadSQLitePathFromEnv applies SQLITE_PATH when set. Safe for maintenance CLIs
// that must not call InitEnv.
func LoadSQLitePathFromEnv() {
	if v := os.Getenv("SQLITE_PATH"); v != "" {
		SQLitePath = v
	}
}

// LoadMaintenanceReadOnlyEnv loads the minimal env-derived values needed by
// read-only maintenance tools (pricing cutover inventory). It never creates
// directories, never parses flags, and never claims master/slave role for
// migration purposes.
func LoadMaintenanceReadOnlyEnv() {
	LoadSQLitePathFromEnv()
	LoadTaskPricePatchesFromEnv()
	DebugEnabled = os.Getenv("DEBUG") == "true"
}
