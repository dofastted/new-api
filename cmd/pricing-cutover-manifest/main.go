// Command pricing-cutover-manifest is an explicit maintenance tool that
// inventorizes local pricing cutover candidates and writes deterministic
// JSON+CSV artifacts. It never applies migrations, never seeds foundation
// or policy rows, and never schedules itself.
//
// Database access uses an explicit read-only opener that ignores NODE_TYPE /
// IsMasterNode and never calls migrateDB/migrateLOGDB/Ensure*/AutoMigrate.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	_ "github.com/joho/godotenv/autoload"
)

func main() {
	outputDir := flag.String("output", "", "directory for pricing-cutover-manifest.json and .csv (required)")
	skipLogDB := flag.Bool("skip-log-db", false, "force usage_unknown without querying LOG_DB (also blocks destructive apply)")
	flag.Parse()
	if *outputDir == "" {
		fmt.Fprintln(os.Stderr, "usage: pricing-cutover-manifest -output <dir> [--skip-log-db]")
		os.Exit(2)
	}

	// Minimal env: SQLITE_PATH + TASK_PRICE_PATCH only. Never common.InitEnv
	// (flag re-parse, log-dir creation, master-node migration side effects).
	common.LoadMaintenanceReadOnlyEnv()

	if err := model.InitDBReadOnly(); err != nil {
		fmt.Fprintf(os.Stderr, "init db read-only failed: %v\n", err)
		os.Exit(1)
	}
	if err := model.InitLogDBReadOnly(); err != nil {
		fmt.Fprintf(os.Stderr, "init log db read-only failed: %v\n", err)
		os.Exit(1)
	}

	// Live ratio defaults, then overlay operator options from primary DB.
	ratio_setting.InitRatioSettings()
	if err := model.LoadOptionAuthorityReadOnly(); err != nil {
		fmt.Fprintf(os.Stderr, "load option authority read-only failed: %v\n", err)
		os.Exit(1)
	}

	// Read-only schema preflight. Never AutoMigrate / Ensure / seed from this CLI.
	if err := model.RequireCatalogFoundationSchema(); err != nil {
		fmt.Fprintf(os.Stderr, "schema preflight failed (zero writes performed): %v\n", err)
		os.Exit(1)
	}

	manifest, err := service.GeneratePricingCutoverManifest(service.PricingCutoverInventoryOptions{
		SkipLogDB: *skipLogDB,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "generate manifest failed: %v\n", err)
		os.Exit(1)
	}
	jsonPath, csvPath, err := service.WritePricingCutoverManifestArtifacts(manifest, *outputDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "write artifacts failed: %v\n", err)
		os.Exit(1)
	}

	// Claim read-only only after the zero-write open + authority path succeeded.
	fmt.Printf("db_mode=read-only\n")
	fmt.Printf("manifest_hash=%s\n", manifest.ManifestHash)
	fmt.Printf("candidates=%d blockers=%d routable=%d classified=%d unclassified=%d exact_unpriced=%d\n",
		manifest.Counts.Candidates, manifest.Counts.Blockers, manifest.Counts.Routable,
		manifest.Counts.RoutableClassified, manifest.Counts.UnclassifiedRoutable, manifest.Counts.ExactUnpriced)
	fmt.Printf("usage_unknown=%t blocks_destructive=%t\n", manifest.UsageUnknown, manifest.BlocksDestructive)
	fmt.Printf("source_db_fingerprint=%s\n", manifest.SourceDBFingerprint)
	fmt.Printf("log_db_fingerprint=%s\n", manifest.LogDBFingerprint)
	fmt.Printf("json=%s\n", jsonPath)
	fmt.Printf("csv=%s\n", csvPath)
	if manifest.BlocksDestructive || manifest.Counts.UnclassifiedRoutable > 0 {
		// Non-zero exit signals operators that destructive Apply is blocked.
		os.Exit(3)
	}
}
