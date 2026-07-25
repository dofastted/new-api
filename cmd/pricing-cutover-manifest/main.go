// Command pricing-cutover-manifest is an explicit maintenance tool that
// inventorizes local pricing cutover candidates and writes deterministic
// JSON+CSV artifacts. It never applies migrations and never schedules itself.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	_ "github.com/joho/godotenv/autoload"
)

func main() {
	outputDir := flag.String("output", "", "directory for pricing-cutover-manifest.json and .csv (required)")
	skipLogDB := flag.Bool("skip-log-db", false, "force usage_unknown without querying LOG_DB")
	flag.Parse()
	if *outputDir == "" {
		fmt.Fprintln(os.Stderr, "usage: pricing-cutover-manifest -output <dir> [--skip-log-db]")
		os.Exit(2)
	}

	if err := model.InitDB(); err != nil {
		fmt.Fprintf(os.Stderr, "init db failed: %v\n", err)
		os.Exit(1)
	}
	if err := model.InitLogDB(); err != nil {
		fmt.Fprintf(os.Stderr, "init log db failed: %v\n", err)
		os.Exit(1)
	}
	if err := model.EnsureCatalogFoundation(); err != nil {
		fmt.Fprintf(os.Stderr, "ensure catalog foundation failed: %v\n", err)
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

	fmt.Printf("manifest_hash=%s\n", manifest.ManifestHash)
	fmt.Printf("candidates=%d blockers=%d routable=%d exact_unpriced=%d\n",
		manifest.Counts.Candidates, manifest.Counts.Blockers, manifest.Counts.Routable, manifest.Counts.ExactUnpriced)
	fmt.Printf("usage_unknown=%t blocks_destructive=%t\n", manifest.UsageUnknown, manifest.BlocksDestructive)
	fmt.Printf("json=%s\n", jsonPath)
	fmt.Printf("csv=%s\n", csvPath)
	if manifest.BlocksDestructive {
		// Non-zero exit signals operators that destructive Apply is blocked.
		os.Exit(3)
	}
}
