package model

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// BillingModifierPolicyKeyDefault is the single local policy document key used
	// until operators split policies by scope.
	BillingModifierPolicyKeyDefault = "default"

	// BillingModifierPolicyTemplateOrigin marks hard-coded migration seeds.
	BillingModifierPolicyTemplateOrigin = "migration_template_v1"
)

// BillingModifierPolicyDocument is the schema-versioned complete local policy for
// tool/task/quality/size modifiers that are not provider official base prices.
// Runtime still reads legacy maps until Phase F; this document is the migration
// template + shadow parity authority.
type BillingModifierPolicyDocument struct {
	SchemaVersion int                           `json:"schema_version"`
	Origin        string                        `json:"origin,omitempty"`
	ToolPrices    map[string]float64            `json:"tool_prices,omitempty"`
	ImageQuality  map[string]map[string]float64 `json:"image_quality_size_prices,omitempty"`
	GeminiAudio   map[string]float64            `json:"gemini_audio_prices,omitempty"`
	TaskFormulas  []BillingModifierTaskFormula  `json:"task_formulas,omitempty"`
	Notes         []string                      `json:"notes,omitempty"`
}

// BillingModifierTaskFormula captures one adapter-local multiplier/formula source
// that must be materialised into Local Model Authority before cutover.
type BillingModifierTaskFormula struct {
	Adaptor     string             `json:"adaptor"`
	Source      string             `json:"source"`
	Description string             `json:"description"`
	Defaults    map[string]float64 `json:"defaults,omitempty"`
	Rules       []string           `json:"rules,omitempty"`
}

// BuildBillingModifierMigrationTemplate encodes current hard-coded tool/image/
// audio/task formula values as a complete schema-versioned policy document.
// Numeric formulas are unchanged; they become explicit, hashable migration input.
func BuildBillingModifierMigrationTemplate() BillingModifierPolicyDocument {
	toolPrices := map[string]float64{
		"web_search":                       10.0,
		"web_search_preview":               10.0,
		"file_search":                      2.5,
		"google_search":                    14.0,
		"web_search_preview:gpt-4o*":       25.0,
		"web_search_preview:gpt-4.1*":      25.0,
		"web_search_preview:gpt-4o-mini*":  25.0,
		"web_search_preview:gpt-4.1-mini*": 25.0,
	}
	// Overlay live tool_price_setting when present so inventory matches runtime.
	for k, v := range operation_setting.GetToolPriceSettingPricesCopy() {
		toolPrices[k] = v
	}

	return BillingModifierPolicyDocument{
		SchemaVersion: BillingModifierPolicySchemaV1,
		Origin:        BillingModifierPolicyTemplateOrigin,
		ToolPrices:    toolPrices,
		ImageQuality: map[string]map[string]float64{
			"low": {
				"1024x1024": operation_setting.GPTImage1Low1024x1024,
				"1024x1536": operation_setting.GPTImage1Low1024x1536,
				"1536x1024": operation_setting.GPTImage1Low1536x1024,
			},
			"medium": {
				"1024x1024": operation_setting.GPTImage1Medium1024x1024,
				"1024x1536": operation_setting.GPTImage1Medium1024x1536,
				"1536x1024": operation_setting.GPTImage1Medium1536x1024,
			},
			"high": {
				"1024x1024": operation_setting.GPTImage1High1024x1024,
				"1024x1536": operation_setting.GPTImage1High1024x1536,
				"1536x1024": operation_setting.GPTImage1High1536x1024,
			},
		},
		GeminiAudio: map[string]float64{
			"gemini-2.5-flash-preview-native-audio*": operation_setting.Gemini25FlashNativeAudioInputAudioPrice,
			"gemini-2.5-flash-preview-lite*":         operation_setting.Gemini25FlashLitePreviewInputAudioPrice,
			"gemini-2.5-flash-preview*":              operation_setting.Gemini25FlashPreviewInputAudioPrice,
			"gemini-2.5-flash*":                      operation_setting.Gemini25FlashProductionInputAudioPrice,
			"gemini-2.0-flash*":                      operation_setting.Gemini20FlashInputAudioPrice,
			"gemini-robotics-er-1.5*":                operation_setting.GeminiRoboticsER15InputAudioPrice,
		},
		TaskFormulas: []BillingModifierTaskFormula{
			{
				Adaptor:     "sora",
				Source:      "relay/channel/task/sora.EstimateBilling",
				Description: "seconds * size multiplier; landscape 1792x1024/1024x1792 => 1.666667",
				Defaults:    map[string]float64{"seconds": 4, "size": 1, "size_landscape": 1.666667},
				Rules:       []string{"default_seconds=4", "default_size=720x1280", "landscape_sizes=1792x1024|1024x1792"},
			},
			{
				Adaptor:     "gemini_veo",
				Source:      "relay/channel/task/gemini.EstimateBilling",
				Description: "durationSeconds and resolution multipliers including 4K",
				Rules:       []string{"OtherRatios.seconds", "OtherRatios.resolution"},
			},
			{
				Adaptor:     "vertex_veo",
				Source:      "relay/channel/task/vertex.EstimateBilling",
				Description: "durationSeconds and resolution multipliers including 4K (shares gemini helpers)",
				Rules:       []string{"OtherRatios.seconds", "OtherRatios.resolution"},
			},
			{
				Adaptor:     "doubao_video",
				Source:      "relay/channel/task/doubao.EstimateBilling",
				Description: "video-input discount OtherRatio when metadata contains video",
				Rules:       []string{"OtherRatios.video_input"},
			},
			{
				Adaptor:     "ali_video",
				Source:      "relay/channel/task/ali.ProcessAliOtherRatios",
				Description: "model-specific duration/resolution ratio tables",
				Rules:       []string{"OtherRatios from ali model tables"},
			},
			{
				Adaptor:     "task_submit",
				Source:      "relay.RelayTaskSubmit.AdjustBillingOnSubmit",
				Description: "post-submit OtherRatios adjustment from upstream actual parameters",
				Rules:       []string{"AdjustBillingOnSubmit may replace EstimateBilling ratios"},
			},
		},
		Notes: []string{
			"Provider-documented model tiers belong in Official Catalog normalized price configs.",
			"Group/provider-group UsageRatio remains a post-price access multiplier, not part of this policy.",
			"Runtime readers remain on legacy maps until Phase F cutover; this document enables shadow parity.",
		},
	}
}

// BillingModifierPolicyHash returns a deterministic content hash for a policy document.
func BillingModifierPolicyHash(doc BillingModifierPolicyDocument) (string, error) {
	normalized := normalizeBillingModifierPolicyDocument(doc)
	payload, err := common.Marshal(normalized)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum), nil
}

// MarshalBillingModifierPolicyDocument serializes a normalized policy document.
func MarshalBillingModifierPolicyDocument(doc BillingModifierPolicyDocument) (string, string, error) {
	normalized := normalizeBillingModifierPolicyDocument(doc)
	payload, err := common.Marshal(normalized)
	if err != nil {
		return "", "", err
	}
	hash, err := BillingModifierPolicyHash(normalized)
	if err != nil {
		return "", "", err
	}
	return string(payload), hash, nil
}

// EnsureDefaultBillingModifierPolicyTemplate seeds the default policy row from the
// migration template when absent. It does not overwrite operator-edited policies
// and does not cut runtime readers over. Concurrent/repeated calls are idempotent.
func EnsureDefaultBillingModifierPolicyTemplate() error {
	return DB.Transaction(func(tx *gorm.DB) error {
		return EnsureDefaultBillingModifierPolicyTemplateTx(tx)
	})
}

// EnsureDefaultBillingModifierPolicyTemplateTx is the transactional form of the seed.
// It upserts with DoNothing on the unique policy_key, then re-reads so concurrent
// seeders and fresh/upgrade re-runs never unique-conflict or clobber operator edits.
func EnsureDefaultBillingModifierPolicyTemplateTx(tx *gorm.DB) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	if err := lockModelRegistryAuthorityTx(tx, "billing_modifier_policy_seed"); err != nil {
		return err
	}
	if err := CheckPricingMaintenanceAvailabilityTx(tx, PricingMaintenancePurposeLocalPricing, "", ""); err != nil {
		return err
	}
	var existing BillingModifierPolicy
	err := tx.Where("policy_key = ?", BillingModifierPolicyKeyDefault).First(&existing).Error
	if err == nil {
		// Operator-edited or previously seeded row: never overwrite.
		return nil
	}
	if err != gorm.ErrRecordNotFound {
		return err
	}
	doc := BuildBillingModifierMigrationTemplate()
	payload, hash, err := MarshalBillingModifierPolicyDocument(doc)
	if err != nil {
		return err
	}
	now := common.GetTimestamp()
	item := BillingModifierPolicy{
		PolicyKey:     BillingModifierPolicyKeyDefault,
		SchemaVersion: BillingModifierPolicySchemaV1,
		PolicyJSON:    payload,
		PolicyHash:    hash,
		Version:       1,
		Actor:         "system_migration_template",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "policy_key"}},
		DoNothing: true,
	}).Create(&item).Error; err != nil {
		return err
	}
	// Reload after potential concurrent create; if we did not win the insert, stop.
	if err := tx.Where("policy_key = ?", BillingModifierPolicyKeyDefault).First(&existing).Error; err != nil {
		return err
	}
	if existing.Actor != "system_migration_template" || existing.PolicyHash != hash {
		// Another writer inserted first (or operator beat us); do not add a duplicate audit.
		return nil
	}
	// Only the winner writes the seed audit. Use DoNothing-safe check by hash.
	var auditCount int64
	if err := tx.Model(&BillingModifierPolicyRevision{}).
		Where("policy_key = ? AND new_policy_hash = ? AND reason = ?", BillingModifierPolicyKeyDefault, hash, "seed_migration_template").
		Count(&auditCount).Error; err != nil {
		return err
	}
	if auditCount > 0 {
		return nil
	}
	audit := BillingModifierPolicyRevision{
		PolicyKey:       BillingModifierPolicyKeyDefault,
		SchemaVersion:   BillingModifierPolicySchemaV1,
		OldPolicyJSON:   "",
		NewPolicyJSON:   payload,
		OldPolicyHash:   "",
		NewPolicyHash:   hash,
		PricingRevision: 0,
		Actor:           "system_migration_template",
		Reason:          "seed_migration_template",
		CreatedAt:       now,
	}
	return tx.Create(&audit).Error
}

func normalizeBillingModifierPolicyDocument(doc BillingModifierPolicyDocument) BillingModifierPolicyDocument {
	if doc.SchemaVersion == 0 {
		doc.SchemaVersion = BillingModifierPolicySchemaV1
	}
	doc.Origin = strings.TrimSpace(doc.Origin)
	doc.ToolPrices = sortedFloatMap(doc.ToolPrices)
	if doc.ImageQuality != nil {
		qualities := make([]string, 0, len(doc.ImageQuality))
		for q := range doc.ImageQuality {
			qualities = append(qualities, q)
		}
		sort.Strings(qualities)
		normalized := make(map[string]map[string]float64, len(qualities))
		for _, q := range qualities {
			normalized[q] = sortedFloatMap(doc.ImageQuality[q])
		}
		doc.ImageQuality = normalized
	}
	doc.GeminiAudio = sortedFloatMap(doc.GeminiAudio)
	if len(doc.TaskFormulas) > 1 {
		sort.SliceStable(doc.TaskFormulas, func(i, j int) bool {
			if doc.TaskFormulas[i].Adaptor == doc.TaskFormulas[j].Adaptor {
				return doc.TaskFormulas[i].Source < doc.TaskFormulas[j].Source
			}
			return doc.TaskFormulas[i].Adaptor < doc.TaskFormulas[j].Adaptor
		})
	}
	for i := range doc.TaskFormulas {
		doc.TaskFormulas[i].Defaults = sortedFloatMap(doc.TaskFormulas[i].Defaults)
		if len(doc.TaskFormulas[i].Rules) > 1 {
			rules := append([]string(nil), doc.TaskFormulas[i].Rules...)
			sort.Strings(rules)
			doc.TaskFormulas[i].Rules = rules
		}
	}
	if len(doc.Notes) > 1 {
		notes := append([]string(nil), doc.Notes...)
		sort.Strings(notes)
		doc.Notes = notes
	}
	return doc
}

func sortedFloatMap(in map[string]float64) map[string]float64 {
	if len(in) == 0 {
		return in
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]float64, len(keys))
	for _, k := range keys {
		out[k] = in[k]
	}
	return out
}
