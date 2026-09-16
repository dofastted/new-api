package service

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
)

const authorityLevelUnpriced model.AuthorityLevel = "unpriced"

// PricingResolveOptions controls list projection behavior.
type PricingResolveOptions struct {
	// IncludeOrphans includes local prices that are not in catalog/registry/ability.
	// Default false: management lists hide historical noise.
	IncludeOrphans bool
	// IncludeRetired includes retired official rows that are not currently routable.
	// Default false: default projections hide retired non-routable models; audit
	// callers set true. Ability/routing is evaluated dynamically and is not frozen
	// into the pricing generation.
	IncludeRetired bool
}

// PricingResolver is an immutable management projection of one published
// pricing generation plus registry/ability visibility captured at build time.
type PricingResolver struct {
	generation       *pricingruntime.PricingGeneration
	viewsByName      map[string]ModelPricingView
	viewsByCanonical map[string]ModelPricingView
	visibleCanonical map[string]struct{}
	names            []string
}

// BuildPricingResolver projects the published generation. Pricing authority,
// aliases, configs, lifecycle, and hashes are never re-merged from DB here;
// only registry and enabled-ability visibility are queried dynamically.
func BuildPricingResolver(opts PricingResolveOptions) (*PricingResolver, error) {
	gen := pricingruntime.Global.Load()
	if gen == nil {
		return nil, fmt.Errorf("pricing generation is not published")
	}
	registryNames, err := model.ListModelNames()
	if err != nil {
		return nil, err
	}
	abilityNames, err := model.ListEnabledAbilityModelNames()
	if err != nil {
		return nil, err
	}

	registryCanonical := make(map[string]struct{}, len(registryNames))
	abilityCanonical := make(map[string]struct{}, len(abilityNames))
	for _, name := range registryNames {
		registryCanonical[gen.ResolveCanonicalModelID(name)] = struct{}{}
	}
	for _, name := range abilityNames {
		abilityCanonical[gen.ResolveCanonicalModelID(name)] = struct{}{}
	}

	visibleCanonical := make(map[string]struct{}, len(gen.Prices)+len(registryCanonical)+len(abilityCanonical))
	for canonical, price := range gen.Prices {
		_, inRegistry := registryCanonical[canonical]
		_, routable := abilityCanonical[canonical]
		if price.OfficialRetired && !opts.IncludeRetired && !routable {
			if price.Authority != pricingruntime.AuthorityLocal || (!opts.IncludeOrphans && !inRegistry) {
				continue
			}
		}
		switch price.Authority {
		case pricingruntime.AuthorityOfficial:
			visibleCanonical[canonical] = struct{}{}
		case pricingruntime.AuthorityLocal:
			if price.OfficialConfigJSON != "" || opts.IncludeOrphans || inRegistry || routable {
				visibleCanonical[canonical] = struct{}{}
			}
		}
	}
	for canonical := range registryCanonical {
		price := gen.Resolve(canonical)
		if price.OfficialRetired {
			_, routable := abilityCanonical[canonical]
			if !opts.IncludeRetired && !routable && price.Authority != pricingruntime.AuthorityLocal {
				continue
			}
		}
		visibleCanonical[canonical] = struct{}{}
	}
	for canonical := range abilityCanonical {
		visibleCanonical[canonical] = struct{}{}
	}

	namesSet := make(map[string]struct{}, len(visibleCanonical)+len(registryNames)+len(abilityNames)+len(gen.ExactAliases)+len(gen.PatternAliases))
	for canonical := range visibleCanonical {
		namesSet[canonical] = struct{}{}
	}
	for _, name := range registryNames {
		if _, visible := visibleCanonical[gen.ResolveCanonicalModelID(name)]; visible {
			namesSet[name] = struct{}{}
		}
	}
	for _, name := range abilityNames {
		if _, visible := visibleCanonical[gen.ResolveCanonicalModelID(name)]; visible {
			namesSet[name] = struct{}{}
		}
	}
	for expression, canonical := range gen.ExactAliases {
		if _, visible := visibleCanonical[canonical]; visible {
			namesSet[expression] = struct{}{}
		}
	}
	for _, alias := range gen.PatternAliases {
		if _, visible := visibleCanonical[alias.CanonicalModelID]; visible {
			namesSet[alias.Expression] = struct{}{}
		}
	}

	names := make([]string, 0, len(namesSet))
	for name := range namesSet {
		names = append(names, name)
	}
	sort.Strings(names)

	viewsByName := make(map[string]ModelPricingView, len(names))
	for _, name := range names {
		view, err := projectGenerationPrice(name, gen.Resolve(name))
		if err != nil {
			return nil, err
		}
		viewsByName[name] = view
	}
	viewsByCanonical := make(map[string]ModelPricingView, len(visibleCanonical))
	for canonical := range visibleCanonical {
		view, err := projectGenerationPrice(canonical, gen.Resolve(canonical))
		if err != nil {
			return nil, err
		}
		viewsByCanonical[canonical] = view
	}

	return &PricingResolver{
		generation:       gen,
		viewsByName:      viewsByName,
		viewsByCanonical: viewsByCanonical,
		visibleCanonical: visibleCanonical,
		names:            names,
	}, nil
}

func projectGenerationPrice(modelName string, price pricingruntime.ResolvedPrice) (ModelPricingView, error) {
	view := ModelPricingView{
		ModelName:               modelName,
		Authority:               authorityLevelUnpriced,
		AuthorityModelName:      price.CanonicalModelID,
		OfficialStale:           price.OfficialStale,
		OfficialRetired:         price.OfficialRetired,
		OfficialLifecycle:       price.OfficialLifecycle,
		OfficialLastConfirmedAt: price.OfficialLastConfirmedAt,
		OfficialConfigHash:      price.OfficialConfigHash,
	}
	if price.OfficialConfigJSON != "" {
		cfg, ok, err := model.ParseModelPricingConfig(price.OfficialConfigJSON)
		if err != nil {
			return ModelPricingView{}, fmt.Errorf("parse published official pricing for %s: %w", price.CanonicalModelID, err)
		}
		if !ok {
			return ModelPricingView{}, fmt.Errorf("published official pricing for %s is empty", price.CanonicalModelID)
		}
		view.OfficialConfig = &cfg
	}
	switch price.Authority {
	case pricingruntime.AuthorityLocal:
		cfg, ok, err := model.ParseModelPricingConfig(price.ConfigJSON)
		if err != nil {
			return ModelPricingView{}, fmt.Errorf("parse published local pricing for %s: %w", price.CanonicalModelID, err)
		}
		if !ok {
			return ModelPricingView{}, fmt.Errorf("published local pricing for %s is empty", price.CanonicalModelID)
		}
		view.Authority = model.AuthorityLevelManual
		view.EffectiveConfig = cfg
		view.ManualConfig = &cfg
		view.ManualOrigin = price.LocalOrigin
		view.PricingConflict = modelName == price.CanonicalModelID &&
			price.OfficialConfigHash != "" &&
			price.ConfigHash != price.OfficialConfigHash &&
			price.ReviewedOfficialHash != price.OfficialConfigHash
	case pricingruntime.AuthorityOfficial:
		if view.OfficialConfig == nil {
			return ModelPricingView{}, fmt.Errorf("published official pricing for %s is missing config evidence", price.CanonicalModelID)
		}
		view.Authority = model.AuthorityLevelOfficial
		view.EffectiveConfig = *view.OfficialConfig
	case pricingruntime.AuthorityUnpriced:
		// Explicit zero-value config: absence is typed as unpriced, never fallback.
	default:
		return ModelPricingView{}, fmt.Errorf("published pricing for %s has unsupported authority %q", price.CanonicalModelID, price.Authority)
	}
	return view, nil
}

// Resolve returns the generation decision for a visible model or alias.
func (r *PricingResolver) Resolve(modelName string) (ModelPricingView, bool) {
	if r == nil || r.generation == nil {
		return ModelPricingView{}, false
	}
	modelName = strings.TrimSpace(modelName)
	if view, ok := r.viewsByName[modelName]; ok {
		return cloneModelPricingView(view), true
	}
	canonical := r.generation.ResolveCanonicalModelID(modelName)
	if _, visible := r.visibleCanonical[canonical]; !visible {
		return ModelPricingView{}, false
	}
	view, ok := r.viewsByCanonical[canonical]
	if !ok {
		return ModelPricingView{}, false
	}
	view.ModelName = modelName
	view.PricingConflict = false
	return cloneModelPricingView(view), true
}

// Revision identifies the exact published generation projected by the resolver.
func (r *PricingResolver) Revision() int64 {
	if r == nil || r.generation == nil {
		return 0
	}
	return r.generation.Revision
}

// InputsHash identifies the exact published generation projected by the resolver.
func (r *PricingResolver) InputsHash() string {
	if r == nil || r.generation == nil {
		return ""
	}
	return r.generation.BuiltFromInputsHash
}

// OfficialSnapshotID identifies the official snapshot bound to this resolver.
func (r *PricingResolver) OfficialSnapshotID() string {
	if r == nil || r.generation == nil {
		return ""
	}
	return r.generation.OfficialSnapshotID
}

// List returns cloned projected views in stable order.
func (r *PricingResolver) List() []ModelPricingView {
	if r == nil {
		return nil
	}
	out := make([]ModelPricingView, 0, len(r.names))
	for _, name := range r.names {
		out = append(out, cloneModelPricingView(r.viewsByName[name]))
	}
	return out
}

func cloneModelPricingView(view ModelPricingView) ModelPricingView {
	view.EffectiveConfig = cloneModelPricingConfig(view.EffectiveConfig)
	if view.ManualConfig != nil {
		cfg := cloneModelPricingConfig(*view.ManualConfig)
		view.ManualConfig = &cfg
	}
	if view.OfficialConfig != nil {
		cfg := cloneModelPricingConfig(*view.OfficialConfig)
		view.OfficialConfig = &cfg
	}
	return view
}

func cloneModelPricingConfig(cfg model.ModelPricingConfig) model.ModelPricingConfig {
	cfg.Price = clonePricingFloat(cfg.Price)
	cfg.Ratio = clonePricingFloat(cfg.Ratio)
	cfg.CompletionRatio = clonePricingFloat(cfg.CompletionRatio)
	cfg.CacheRatio = clonePricingFloat(cfg.CacheRatio)
	cfg.CreateCacheRatio = clonePricingFloat(cfg.CreateCacheRatio)
	cfg.CreateCache5mRatio = clonePricingFloat(cfg.CreateCache5mRatio)
	cfg.CreateCache1hRatio = clonePricingFloat(cfg.CreateCache1hRatio)
	cfg.ImageRatio = clonePricingFloat(cfg.ImageRatio)
	cfg.AudioRatio = clonePricingFloat(cfg.AudioRatio)
	cfg.AudioCompletionRatio = clonePricingFloat(cfg.AudioCompletionRatio)
	return cfg
}

func clonePricingFloat(value *float64) *float64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// ListModelPricing builds the default management projection.
func ListModelPricing(ctx context.Context) ([]ModelPricingView, error) {
	return ListModelPricingWithOptions(ctx, PricingResolveOptions{IncludeOrphans: false})
}

// ListModelPricingWithOptions projects one published generation with current
// registry/ability visibility; visibility changes do not bump pricing revision.
func ListModelPricingWithOptions(_ context.Context, opts PricingResolveOptions) ([]ModelPricingView, error) {
	resolver, err := BuildPricingResolver(opts)
	if err != nil {
		return nil, err
	}
	return resolver.List(), nil
}
