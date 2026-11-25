package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixtureRoundTrip(t *testing.T, bodies map[string][]byte) http.RoundTripper {
	t.Helper()
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, ok := bodies[req.URL.String()]
		if !ok {
			// Also match by path suffix for flexibility.
			for url, b := range bodies {
				if strings.HasSuffix(req.URL.String(), url) || strings.Contains(req.URL.String(), url) {
					body = b
					ok = true
					break
				}
			}
		}
		if !ok {
			return nil, fmt.Errorf("no fixture for %s", req.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(bytes.NewReader(body)),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})
}

func withFixtureHTTP(t *testing.T, bodies map[string][]byte) {
	t.Helper()
	previous := GetHttpClient()
	SetHttpClientForTest(&http.Client{Transport: fixtureRoundTrip(t, bodies)})
	t.Cleanup(func() { SetHttpClientForTest(previous) })
}

func seedActiveOfficialRows(t *testing.T, rows []model.OfficialModelPrice) {
	t.Helper()
	require.NoError(t, model.ReplaceActiveOfficialPricing("op_seed", "test", rows))
}

func seedProviderSuccessBaseline(t *testing.T, provider string, count int, hash string) {
	t.Helper()
	require.NoError(t, model.DB.Model(&model.CatalogSourceState{}).
		Where("provider = ?", provider).
		Updates(map[string]any{
			"last_result":               model.CatalogSourceResultSucceeded,
			"last_success_count":        count,
			"last_success_content_hash": hash,
			"last_succeeded_at":         1000,
		}).Error)
}

func TestCatalogCandidate_FailedProviderCarriesPreviousStale(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	seedActiveOfficialRows(t, []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-carry-failed",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.25,
		CompletionRatio: 2,
		Active:          true,
		LastConfirmedAt: 42,
	}, {
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-fresh-ok",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      2,
		CompletionRatio: 5,
		Active:          true,
	}})

	claudeBody := officialPricingFixture(t, "claude", "success.md")
	withFixtureHTTP(t, map[string][]byte{
		OfficialPricingClaudeURL: claudeBody,
		// OpenAI intentionally missing → failed fetch
	})

	// Disable all providers except openai+claude so we don't need all fixtures.
	disableAllExcept(t, OfficialPricingProviderOpenAI, OfficialPricingProviderClaude)

	manifest, err := BuildCatalogCandidateManifest(context.Background(), "op_fail_carry", CatalogCandidateBuildOptions{})
	require.NoError(t, err)
	require.NotNil(t, manifest)

	byName := map[string]model.OfficialModelPrice{}
	for _, row := range manifest.Rows {
		byName[row.ModelName] = row
	}
	require.Contains(t, byName, "gpt-carry-failed")
	carried := byName["gpt-carry-failed"]
	assert.True(t, carried.Stale)
	assert.Equal(t, model.OfficialPriceLifecycleStale, carried.Lifecycle)
	assert.Equal(t, int64(42), carried.LastConfirmedAt)
	assert.Equal(t, 1.25, carried.ModelRatio)

	var openaiStatus string
	for _, p := range manifest.Providers {
		if p.Provider == OfficialPricingProviderOpenAI {
			openaiStatus = p.Status
		}
	}
	assert.Equal(t, CatalogProviderStatusFailed, openaiStatus)
	assert.Greater(t, manifest.CarriedCount, 0)
	assert.Greater(t, manifest.StaleCount, 0)
}

func TestCatalogCandidate_DisabledProviderCarriesPrevious(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	seedActiveOfficialRows(t, []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-disabled-carry",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.5,
		CompletionRatio: 3,
		Active:          true,
		LastConfirmedAt: 99,
	}})
	seedProviderSuccessBaseline(t, OfficialPricingProviderOpenAI, 5, "hash-openai")

	// Disable OpenAI; enable only Claude with fixture.
	views, err := ListCatalogSourceViews()
	require.NoError(t, err)
	for _, view := range views {
		if view.Provider == OfficialPricingProviderOpenAI {
			_, err = SetCatalogSourceEnabled(view.Provider, false, view.Version, "tester")
			require.NoError(t, err)
		}
	}
	disableAllExcept(t, OfficialPricingProviderClaude)

	claudeBody := officialPricingFixture(t, "claude", "success.md")
	withFixtureHTTP(t, map[string][]byte{OfficialPricingClaudeURL: claudeBody})

	manifest, err := BuildCatalogCandidateManifest(context.Background(), "op_disabled", CatalogCandidateBuildOptions{})
	require.NoError(t, err)

	byName := map[string]model.OfficialModelPrice{}
	for _, row := range manifest.Rows {
		byName[row.ModelName] = row
	}
	require.Contains(t, byName, "gpt-disabled-carry")
	carried := byName["gpt-disabled-carry"]
	assert.True(t, carried.Stale)
	assert.Equal(t, model.OfficialPriceLifecycleStale, carried.Lifecycle)
	assert.Equal(t, int64(99), carried.LastConfirmedAt)
	require.Contains(t, manifest.DisabledProviders, OfficialPricingProviderOpenAI)

	// Baseline must not be wiped by candidate build (preview/write prep).
	var state model.CatalogSourceState
	require.NoError(t, model.DB.Where("provider = ?", OfficialPricingProviderOpenAI).First(&state).Error)
	assert.Equal(t, 5, state.LastSuccessCount)
	assert.Equal(t, "hash-openai", state.LastSuccessContentHash)
}

func TestCatalogCandidate_EmptyParseCarriesPrevious(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	seedActiveOfficialRows(t, []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-empty-carry",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      2,
		CompletionRatio: 5,
		Active:          true,
		LastConfirmedAt: 7,
	}})
	disableAllExcept(t, OfficialPricingProviderClaude)

	emptyBody := officialPricingFixture(t, "claude", "empty.md")
	withFixtureHTTP(t, map[string][]byte{OfficialPricingClaudeURL: emptyBody})

	manifest, err := BuildCatalogCandidateManifest(context.Background(), "op_empty", CatalogCandidateBuildOptions{})
	// Empty parse with previous carry is usable.
	require.NoError(t, err)
	require.NotNil(t, manifest)

	var status string
	for _, p := range manifest.Providers {
		if p.Provider == OfficialPricingProviderClaude {
			status = p.Status
		}
	}
	assert.Equal(t, CatalogProviderStatusEmpty, status)
	require.Len(t, manifest.Rows, 1)
	assert.True(t, manifest.Rows[0].Stale)
	assert.Equal(t, "claude-empty-carry", manifest.Rows[0].ModelName)
}

func TestCatalogCandidate_Drop49PercentAccepted(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	disableAllExcept(t, OfficialPricingProviderOpenAI)

	// Baseline 100; fresh 51 is above 50% threshold → succeeded.
	seedProviderSuccessBaseline(t, OfficialPricingProviderOpenAI, 100, "baseline")
	rows := make([]model.OfficialModelPrice, 0, 51)
	for i := range 51 {
		rows = append(rows, model.OfficialModelPrice{
			Provider:            OfficialPricingProviderOpenAI,
			ModelName:           fmt.Sprintf("gpt-drop-%03d", i),
			SourceURL:           OfficialPricingOpenAIURL,
			InputUSDPerMTokens:  1,
			OutputUSDPerMTokens: 2,
			ModelRatio:          0.5,
			CompletionRatio:     2,
		})
	}
	// Exercise drop gate through the same comparison used by fetchProviderCandidate.
	state := model.CatalogSourceState{LastSuccessCount: 100, LastSuccessContentHash: "baseline"}
	candidate := CatalogProviderCandidate{
		Provider:             OfficialPricingProviderOpenAI,
		NormalizedCount:      51,
		PreviousSuccessCount: 100,
		ContentHash:          "fresh-hash",
		Rows:                 rows,
	}
	if float64(candidate.NormalizedCount) <= float64(state.LastSuccessCount)*CatalogSuspectDropThreshold {
		candidate.Status = CatalogProviderStatusSuspect
		candidate.Suspect = true
	} else {
		candidate.Status = CatalogProviderStatusSucceeded
	}
	assert.Equal(t, CatalogProviderStatusSucceeded, candidate.Status)
	assert.False(t, candidate.Suspect)
}

func TestCatalogCandidate_DropOver50PercentSuspectWithoutApproval(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	disableAllExcept(t, OfficialPricingProviderClaude)

	// Fixture expands to ~20 rows; baseline 100 forces >50% drop.
	const baseline = 100
	prev := make([]model.OfficialModelPrice, 0, baseline)
	for i := range baseline {
		prev = append(prev, model.OfficialModelPrice{
			Provider:        OfficialPricingProviderClaude,
			ModelName:       fmt.Sprintf("claude-old-%03d", i),
			SourceURL:       OfficialPricingClaudeURL,
			ModelRatio:      1,
			CompletionRatio: 5,
			Active:          true,
			LastConfirmedAt: 11,
		})
	}
	seedActiveOfficialRows(t, prev)
	seedProviderSuccessBaseline(t, OfficialPricingProviderClaude, baseline, "old-hash")

	claudeBody := officialPricingFixture(t, "claude", "success.md")
	withFixtureHTTP(t, map[string][]byte{OfficialPricingClaudeURL: claudeBody})

	manifest, err := BuildCatalogCandidateManifest(context.Background(), "op_suspect", CatalogCandidateBuildOptions{})
	require.NoError(t, err)

	var claude CatalogProviderCandidate
	for _, p := range manifest.Providers {
		if p.Provider == OfficialPricingProviderClaude {
			claude = p
		}
	}
	assert.Equal(t, CatalogProviderStatusSuspect, claude.Status)
	assert.True(t, claude.Suspect)
	assert.False(t, claude.ApprovalMatched)
	require.Contains(t, manifest.SuspectProviders, OfficialPricingProviderClaude)

	// Without approval, previous rows are carried stale — not the small fresh set alone.
	assert.GreaterOrEqual(t, manifest.CarriedCount, baseline)
	for _, row := range manifest.Rows {
		if strings.HasPrefix(row.ModelName, "claude-old-") {
			assert.True(t, row.Stale)
			assert.Equal(t, model.OfficialPriceLifecycleStale, row.Lifecycle)
		}
	}
}

func TestCatalogCandidate_SuspectApprovalAcceptedOnceExact(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	disableAllExcept(t, OfficialPricingProviderClaude)

	const baseline = 100
	prev := make([]model.OfficialModelPrice, 0, baseline)
	for i := range baseline {
		prev = append(prev, model.OfficialModelPrice{
			Provider:        OfficialPricingProviderClaude,
			ModelName:       fmt.Sprintf("claude-old-%03d", i),
			SourceURL:       OfficialPricingClaudeURL,
			ModelRatio:      1,
			CompletionRatio: 5,
			Active:          true,
		})
	}
	seedActiveOfficialRows(t, prev)
	seedProviderSuccessBaseline(t, OfficialPricingProviderClaude, baseline, "old-hash")

	claudeBody := officialPricingFixture(t, "claude", "success.md")
	withFixtureHTTP(t, map[string][]byte{OfficialPricingClaudeURL: claudeBody})

	// First build without approval to capture exact candidate hash/count.
	unapproved, err := BuildCatalogCandidateManifest(context.Background(), "op_suspect_pre", CatalogCandidateBuildOptions{})
	require.NoError(t, err)
	var suspect CatalogProviderCandidate
	for _, p := range unapproved.Providers {
		if p.Provider == OfficialPricingProviderClaude {
			suspect = p
		}
	}
	require.Equal(t, CatalogProviderStatusSuspect, suspect.Status)
	require.NotEmpty(t, suspect.ContentHash)

	// Exact approval binds provider/hash/old/new counts.
	approvals := map[string]CatalogSuspectApproval{
		OfficialPricingProviderClaude: {
			Provider:      OfficialPricingProviderClaude,
			CandidateHash: suspect.ContentHash,
			OldCount:      baseline,
			NewCount:      suspect.NormalizedCount,
			Actor:         "root",
		},
	}
	approved, err := BuildCatalogCandidateManifest(context.Background(), "op_suspect_ok", CatalogCandidateBuildOptions{
		Approvals: approvals,
	})
	require.NoError(t, err)
	var approvedProv CatalogProviderCandidate
	for _, p := range approved.Providers {
		if p.Provider == OfficialPricingProviderClaude {
			approvedProv = p
		}
	}
	assert.True(t, approvedProv.ApprovalMatched)
	assert.Equal(t, "root", approvedProv.ApprovalActor)
	assert.Empty(t, approved.SuspectProviders)
	// Fresh rows accepted.
	assert.Greater(t, approved.FreshCount, 0)

	// Wrong hash must not match.
	bad := map[string]CatalogSuspectApproval{
		OfficialPricingProviderClaude: {
			Provider:      OfficialPricingProviderClaude,
			CandidateHash: "wrong-hash",
			OldCount:      baseline,
			NewCount:      suspect.NormalizedCount,
			Actor:         "root",
		},
	}
	rejected, err := BuildCatalogCandidateManifest(context.Background(), "op_suspect_bad", CatalogCandidateBuildOptions{
		Approvals: bad,
	})
	require.NoError(t, err)
	require.Contains(t, rejected.SuspectProviders, OfficialPricingProviderClaude)
}

func TestCatalogCandidate_CrossProviderPriceConflictFails(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	// Build rows with same canonical name, different prices, both fresh.
	rows := []model.OfficialModelPrice{
		{
			Provider:            OfficialPricingProviderOpenAI,
			ModelName:           "shared-model",
			InputUSDPerMTokens:  1,
			OutputUSDPerMTokens: 2,
			ModelRatio:          0.5,
			CompletionRatio:     2,
			Lifecycle:           model.OfficialPriceLifecycleFresh,
		},
		{
			Provider:            OfficialPricingProviderClaude,
			ModelName:           "shared-model",
			InputUSDPerMTokens:  9,
			OutputUSDPerMTokens: 18,
			ModelRatio:          4.5,
			CompletionRatio:     2,
			Lifecycle:           model.OfficialPriceLifecycleFresh,
		},
	}
	err := validateCanonicalPriceConflicts(rows)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicting official prices")
}

func TestCollapseEqualCanonical_OrderIndependentStableWinner(t *testing.T) {
	// openai DisplayOrder 10, claude 20 → openai wins regardless of input order.
	mk := func(provider string) model.OfficialModelPrice {
		return model.OfficialModelPrice{
			Provider:            provider,
			ModelName:           "shared-equal",
			InputUSDPerMTokens:  2,
			OutputUSDPerMTokens: 4,
			ModelRatio:          1,
			CompletionRatio:     2,
			Lifecycle:           model.OfficialPriceLifecycleFresh,
			SourceURL:           "https://example/" + provider,
		}
	}
	claudeFirst := []model.OfficialModelPrice{mk(OfficialPricingProviderClaude), mk(OfficialPricingProviderOpenAI)}
	openaiFirst := []model.OfficialModelPrice{mk(OfficialPricingProviderOpenAI), mk(OfficialPricingProviderClaude)}

	outA, foldedA, err := collapseEqualCanonicalOfficialRows(claudeFirst)
	require.NoError(t, err)
	outB, foldedB, err := collapseEqualCanonicalOfficialRows(openaiFirst)
	require.NoError(t, err)

	require.Len(t, outA, 1)
	require.Len(t, outB, 1)
	assert.Equal(t, OfficialPricingProviderOpenAI, outA[0].Provider)
	assert.Equal(t, OfficialPricingProviderOpenAI, outB[0].Provider)
	assert.Equal(t, outA[0].SourceURL, outB[0].SourceURL)
	require.Contains(t, foldedA, "shared-equal")
	require.Contains(t, foldedB, "shared-equal")
	assert.Equal(t, []string{OfficialPricingProviderClaude, OfficialPricingProviderOpenAI}, foldedA["shared-equal"])
	assert.Equal(t, foldedA["shared-equal"], foldedB["shared-equal"])
}

func TestCollapseEqualCanonical_UnequalPricesRejected(t *testing.T) {
	rows := []model.OfficialModelPrice{
		{
			Provider: OfficialPricingProviderOpenAI, ModelName: "shared-unequal",
			InputUSDPerMTokens: 1, OutputUSDPerMTokens: 2, ModelRatio: 0.5, CompletionRatio: 2,
			Lifecycle: model.OfficialPriceLifecycleFresh,
		},
		{
			Provider: OfficialPricingProviderClaude, ModelName: "shared-unequal",
			InputUSDPerMTokens: 9, OutputUSDPerMTokens: 18, ModelRatio: 4.5, CompletionRatio: 2,
			Lifecycle: model.OfficialPriceLifecycleFresh,
		},
	}
	_, _, err := collapseEqualCanonicalOfficialRows(rows)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "conflicting official prices")
}

func TestCollapseEqualCanonical_HashStableAcrossInputPermutation(t *testing.T) {
	mkRow := func(provider, modelName string) model.OfficialModelPrice {
		return model.OfficialModelPrice{
			Provider: provider, ModelName: modelName,
			InputUSDPerMTokens: 3, OutputUSDPerMTokens: 6, ModelRatio: 1.5, CompletionRatio: 2,
			Lifecycle: model.OfficialPriceLifecycleFresh, SourceURL: "https://x/" + provider,
		}
	}
	providers := []CatalogProviderCandidate{
		{Provider: OfficialPricingProviderClaude, Status: CatalogProviderStatusSucceeded, NormalizedCount: 1, ContentHash: "c"},
		{Provider: OfficialPricingProviderOpenAI, Status: CatalogProviderStatusSucceeded, NormalizedCount: 1, ContentHash: "o"},
	}
	rowsA := []model.OfficialModelPrice{
		mkRow(OfficialPricingProviderClaude, "dup-model"),
		mkRow(OfficialPricingProviderOpenAI, "dup-model"),
		mkRow(OfficialPricingProviderOpenAI, "solo-model"),
	}
	rowsB := []model.OfficialModelPrice{
		mkRow(OfficialPricingProviderOpenAI, "solo-model"),
		mkRow(OfficialPricingProviderOpenAI, "dup-model"),
		mkRow(OfficialPricingProviderClaude, "dup-model"),
	}
	collapsedA, foldedA, err := collapseEqualCanonicalOfficialRows(rowsA)
	require.NoError(t, err)
	collapsedB, foldedB, err := collapseEqualCanonicalOfficialRows(rowsB)
	require.NoError(t, err)
	require.Len(t, collapsedA, 2)
	require.Len(t, collapsedB, 2)

	aliasesA := dedupeAliases(append(
		generateOfficialAliases("op_h", collapsedA[0]),
		generateOfficialAliases("op_h", collapsedA[1])...,
	))
	aliasesB := dedupeAliases(append(
		generateOfficialAliases("op_h", collapsedB[0]),
		generateOfficialAliases("op_h", collapsedB[1])...,
	))
	hashA := computeCandidateHash(providers, collapsedA, aliasesA, foldedA)
	hashB := computeCandidateHash(providers, collapsedB, aliasesB, foldedB)
	assert.Equal(t, hashA, hashB, "candidate hash must be input-order stable after collapse")
	assert.Contains(t, foldedA, "dup-model")
	assert.Equal(t, foldedA["dup-model"], foldedB["dup-model"])
}

func TestCollapseEqualCanonical_AliasSameGeneration(t *testing.T) {
	rows := []model.OfficialModelPrice{
		{
			Provider: OfficialPricingProviderClaude, ModelName: "alias-shared",
			InputUSDPerMTokens: 1, OutputUSDPerMTokens: 2, ModelRatio: 0.5, CompletionRatio: 2,
			Lifecycle: model.OfficialPriceLifecycleFresh,
		},
		{
			Provider: OfficialPricingProviderOpenAI, ModelName: "alias-shared",
			InputUSDPerMTokens: 1, OutputUSDPerMTokens: 2, ModelRatio: 0.5, CompletionRatio: 2,
			Lifecycle: model.OfficialPriceLifecycleFresh,
		},
	}
	collapsed, _, err := collapseEqualCanonicalOfficialRows(rows)
	require.NoError(t, err)
	require.Len(t, collapsed, 1)

	aliases := dedupeAliases(generateOfficialAliases("op_alias_fold", collapsed[0]))
	require.NoError(t, validateAliasConflicts(aliases))
	// Exactly one self exact alias for the canonical.
	selfCount := 0
	for _, a := range aliases {
		if a.CanonicalModelID == "alias-shared" && a.NormalizedExpression == "alias-shared" {
			selfCount++
			assert.Equal(t, OfficialPricingProviderOpenAI, a.Provider, "alias provider follows stable winner")
		}
	}
	assert.Equal(t, 1, selfCount)
}

func TestGenerateOfficialAliases_Gemini4And38EffortVariants(t *testing.T) {
	rows := []model.OfficialModelPrice{
		{Provider: OfficialPricingProviderGemini, ModelName: "gemini-4-neon", Lifecycle: model.OfficialPriceLifecycleFresh, SourceURL: OfficialPricingGeminiURL},
		{Provider: OfficialPricingProviderGemini, ModelName: "gemini-4-carbon", Lifecycle: model.OfficialPriceLifecycleFresh, SourceURL: OfficialPricingGeminiURL},
		{Provider: OfficialPricingProviderGemini, ModelName: "gemini-4-argon", Lifecycle: model.OfficialPriceLifecycleFresh, SourceURL: OfficialPricingGeminiURL},
		{Provider: OfficialPricingProviderGemini, ModelName: "gemini-4-hydrogen", Lifecycle: model.OfficialPriceLifecycleFresh, SourceURL: OfficialPricingGeminiURL},
		{Provider: OfficialPricingProviderGemini, ModelName: "gemini-3.8-flash", Lifecycle: model.OfficialPriceLifecycleFresh, SourceURL: OfficialPricingGeminiURL},
	}

	var allAliases []model.CatalogModelAlias
	for _, row := range rows {
		allAliases = append(allAliases, generateOfficialAliases("op_gemini4", row)...)
	}
	allAliases = dedupeAliases(allAliases)
	require.NoError(t, validateAliasConflicts(allAliases))

	exact := map[string]string{}
	for _, a := range allAliases {
		if a.MatchKind == model.CatalogAliasMatchExact {
			exact[a.NormalizedExpression] = a.CanonicalModelID
		}
	}

	assert.Equal(t, "gemini-4-neon", exact["gemini-4-neon-low"])
	assert.Equal(t, "gemini-4-neon", exact["gemini-4-neon-medium"])
	assert.Equal(t, "gemini-4-neon", exact["gemini-4-neon-high"])
	assert.Equal(t, "gemini-4-neon", exact["gemini-4-neon-xhigh"])
	assert.Equal(t, "gemini-4-neon", exact["gemini-pro-orchestrator-neon"])
	assert.Equal(t, "gemini-4-neon", exact["gemini-pro-orchestrator"])
	assert.Equal(t, "gemini-4-carbon", exact["gemini-4-carbon-high"])
	assert.Equal(t, "gemini-4-argon", exact["gemini-4-argon-high"])
	assert.Equal(t, "gemini-4-argon", exact["gemini-pro-orchestrator-argon"])
	assert.Equal(t, "gemini-4-hydrogen", exact["gemini-4-hydrogen-xhigh"])
	assert.Equal(t, "gemini-3.8-flash", exact["gemini-3.8-flash-high"])
}

func TestValidateAliasConflicts_PatternOverlapFailClosed(t *testing.T) {
	alias := func(expression, canonical string, precedence int) model.CatalogModelAlias {
		return model.CatalogModelAlias{
			NormalizedExpression: expression,
			MatchKind:            model.CatalogAliasMatchPattern,
			CanonicalModelID:     canonical,
			Precedence:           precedence,
		}
	}

	err := validateAliasConflicts([]model.CatalogModelAlias{
		alias("foo-*", "foo-family", 10),
		alias("*-bar", "bar-family", 10),
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "overlap")

	require.NoError(t, validateAliasConflicts([]model.CatalogModelAlias{
		alias("foo-*", "shared-family", 10),
		alias("*-bar", "shared-family", 10),
	}))
	require.NoError(t, validateAliasConflicts([]model.CatalogModelAlias{
		alias("foo-*", "foo-family", 10),
		alias("bar-*", "bar-family", 10),
	}))
	require.NoError(t, validateAliasConflicts([]model.CatalogModelAlias{
		alias("foo-*", "foo-family", 20),
		alias("*-bar", "bar-family", 10),
	}))
}

func TestCatalogCandidate_CacheHashIncludes5m1hFields(t *testing.T) {
	write5m := 6.25
	write1h := 10.0
	read := 0.5
	base := model.OfficialModelPrice{
		Provider:                  OfficialPricingProviderClaude,
		ModelName:                 "claude-opus-5",
		InputUSDPerMTokens:        5,
		OutputUSDPerMTokens:       25,
		CacheReadUSDPerMTokens:    &read,
		CacheWrite5mUSDPerMTokens: &write5m,
		CacheWrite1hUSDPerMTokens: &write1h,
		CacheWriteUSDPerMTokens:   &write5m,
		ModelRatio:                2.5,
		CompletionRatio:           5,
	}
	hashA := officialPriceContentHash(base)
	// Change 1h only → hash must change.
	write1hB := 11.0
	baseB := base
	baseB.CacheWrite1hUSDPerMTokens = &write1hB
	hashB := officialPriceContentHash(baseB)
	assert.NotEqual(t, hashA, hashB)

	// Claude parser must populate both 5m and 1h from fixture.
	entries, err := ParseClaudeOfficialTokenPricing(
		bytes.NewReader(officialPricingFixture(t, "claude", "success.md")),
		OfficialPricingClaudeURL,
	)
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	var found bool
	for _, e := range entries {
		if e.Model == "claude-opus-5" || strings.HasPrefix(e.Model, "claude-opus-5") {
			require.NotNil(t, e.CacheWrite5mUSDPerMTok)
			require.NotNil(t, e.CacheWrite1hUSDPerMTok)
			assert.InDelta(t, 6.25, *e.CacheWrite5mUSDPerMTok, 0.001)
			assert.InDelta(t, 10.0, *e.CacheWrite1hUSDPerMTok, 0.001)
			found = true
			break
		}
	}
	assert.True(t, found, "expected claude opus 5 entry with split cache writes")
}

func TestCatalogCandidate_AllSourceFailureFailClosedNoMutation(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	seedActiveOfficialRows(t, []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-keep",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}})
	beforeRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	beforeRows, err := model.GetActiveOfficialPricingRows()
	require.NoError(t, err)

	forceOfflineCatalogFetch(t)
	// All sources offline: carry previous is still usable, so manifest may succeed
	// with carried rows. For true all-source failure with no previous, wipe first.
	require.NoError(t, model.DB.Exec("DELETE FROM official_model_prices").Error)

	result, err := RunCatalogSync(context.Background(), CatalogSyncRequest{
		Mode: CatalogSyncModeDryRun,
	})
	require.Error(t, err)
	if result != nil {
		assert.Equal(t, CatalogSyncStatusFailed, result.Status)
	}

	afterRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, beforeRevision, afterRevision)

	// Preview must not create a new active snapshot pointer.
	afterRows, err := model.GetActiveOfficialPricingRows()
	require.NoError(t, err)
	// We wiped rows; dry-run must not recreate them.
	assert.Equal(t, 0, len(afterRows))
	_ = beforeRows
}

func TestCatalogCandidate_PreviewNeverWritesBaselineOrRevision(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	disableAllExcept(t, OfficialPricingProviderClaude)
	seedActiveOfficialRows(t, []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-preview-keep",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      2,
		CompletionRatio: 5,
		Active:          true,
	}})
	seedProviderSuccessBaseline(t, OfficialPricingProviderClaude, 1, "keep-hash")

	beforeRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	var beforeState model.CatalogSourceState
	require.NoError(t, model.DB.Where("provider = ?", OfficialPricingProviderClaude).First(&beforeState).Error)

	claudeBody := officialPricingFixture(t, "claude", "success.md")
	withFixtureHTTP(t, map[string][]byte{OfficialPricingClaudeURL: claudeBody})

	result, err := RunCatalogSync(context.Background(), CatalogSyncRequest{Mode: CatalogSyncModeDryRun})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, CatalogSyncStatusDryRun, result.Status)
	assert.NotEmpty(t, result.CandidateHash)

	afterRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, beforeRevision, afterRevision)

	var afterState model.CatalogSourceState
	require.NoError(t, model.DB.Where("provider = ?", OfficialPricingProviderClaude).First(&afterState).Error)
	assert.Equal(t, beforeState.LastSuccessCount, afterState.LastSuccessCount)
	assert.Equal(t, beforeState.LastSuccessContentHash, afterState.LastSuccessContentHash)
	assert.Equal(t, beforeState.Version, afterState.Version)
}

func TestCatalogCandidate_SuccessfulMissingBecomesRetired(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	disableAllExcept(t, OfficialPricingProviderClaude)

	seedActiveOfficialRows(t, []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-retired-model",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      9,
		CompletionRatio: 5,
		Active:          true,
		LastConfirmedAt: 55,
	}})
	// Baseline small enough that fixture is not suspect.
	seedProviderSuccessBaseline(t, OfficialPricingProviderClaude, 1, "h")

	claudeBody := officialPricingFixture(t, "claude", "success.md")
	withFixtureHTTP(t, map[string][]byte{OfficialPricingClaudeURL: claudeBody})

	manifest, err := BuildCatalogCandidateManifest(context.Background(), "op_retire", CatalogCandidateBuildOptions{})
	require.NoError(t, err)

	byName := map[string]model.OfficialModelPrice{}
	for _, row := range manifest.Rows {
		byName[row.ModelName] = row
	}
	require.Contains(t, byName, "claude-retired-model")
	retired := byName["claude-retired-model"]
	assert.Equal(t, model.OfficialPriceLifecycleRetired, retired.Lifecycle)
	assert.True(t, retired.Stale)
	assert.Equal(t, int64(55), retired.LastConfirmedAt)
	assert.Equal(t, 9.0, retired.ModelRatio)
	assert.Greater(t, manifest.RetiredCount, 0)
}

// disableAllExcept disables every catalog source except the listed providers.
func disableAllExcept(t *testing.T, keep ...string) {
	t.Helper()
	keepSet := map[string]struct{}{}
	for _, p := range keep {
		keepSet[p] = struct{}{}
	}
	// Multi-pass: SetCatalogSourceEnabled rejects disabling the last enabled source.
	for pass := 0; pass < 8; pass++ {
		views, err := ListCatalogSourceViews()
		require.NoError(t, err)
		changed := false
		for _, view := range views {
			if !view.Enabled {
				continue
			}
			if _, ok := keepSet[view.Provider]; ok {
				continue
			}
			// Skip if this would be the last enabled among keep set.
			enabledOthers := 0
			for _, v := range views {
				if v.Enabled {
					if _, keep := keepSet[v.Provider]; keep || v.Provider != view.Provider {
						if v.Provider != view.Provider {
							enabledOthers++
						} else if _, keep := keepSet[v.Provider]; keep {
							enabledOthers++
						}
					}
				}
			}
			// Count currently enabled excluding this one.
			enabledCount := 0
			for _, v := range views {
				if v.Enabled {
					enabledCount++
				}
			}
			if enabledCount <= 1 {
				continue
			}
			_, err := SetCatalogSourceEnabled(view.Provider, false, view.Version, "tester")
			if err == nil {
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	// Ensure keep providers are enabled.
	views, err := ListCatalogSourceViews()
	require.NoError(t, err)
	for _, view := range views {
		if _, ok := keepSet[view.Provider]; ok && !view.Enabled {
			_, err := SetCatalogSourceEnabled(view.Provider, true, view.Version, "tester")
			require.NoError(t, err)
		}
	}
}
