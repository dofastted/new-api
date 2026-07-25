package service

import (
	"context"
	"fmt"
	"sort"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

// PricingResolveOptions controls list projection behavior.
type PricingResolveOptions struct {
	// IncludeOrphans includes manual overrides that are not in catalog/registry/ability.
	// Default false: management lists hide historical noise.
	IncludeOrphans bool
}

// PricingResolver is an immutable in-memory authority merge for model pricing.
// Build once from DB SSOT, then Resolve/List without further DB/HTTP.
type PricingResolver struct {
	viewsByName map[string]ModelPricingView
	names       []string
}

// BuildPricingResolver loads SSOT tables and builds an immutable resolver snapshot.
func BuildPricingResolver(opts PricingResolveOptions) (*PricingResolver, error) {
	overrides, err := model.GetAllModelPricingOverrides()
	if err != nil {
		return nil, err
	}
	officialRows, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		return nil, err
	}
	fallbackConfigs, err := model.GetLegacyModelPricingConfigs()
	if err != nil {
		return nil, err
	}
	registryNames, err := model.ListModelNames()
	if err != nil {
		return nil, err
	}
	abilityNames, err := model.ListEnabledAbilityModelNames()
	if err != nil {
		return nil, err
	}

	overrideByName := make(map[string]model.ModelPricingOverride, len(overrides))
	for _, item := range overrides {
		overrideByName[item.ModelName] = item
	}
	officialByName := make(map[string]model.OfficialModelPrice, len(officialRows))
	for _, row := range officialRows {
		officialByName[row.ModelName] = row
	}

	// Core name set: catalog ∪ registry ∪ enabled ability.
	coreNames := make(map[string]struct{}, len(officialRows)+len(registryNames)+len(abilityNames))
	for _, row := range officialRows {
		coreNames[row.ModelName] = struct{}{}
	}
	for _, name := range registryNames {
		coreNames[name] = struct{}{}
	}
	for _, name := range abilityNames {
		coreNames[name] = struct{}{}
	}
	// Expand aliases for core names using official/override maps.
	expandPricingAliases(officialByName, coreNames)
	expandPricingAliases(overrideByName, coreNames)

	names := make(map[string]struct{}, len(coreNames)+len(fallbackConfigs)+len(overrides))
	for name := range coreNames {
		names[name] = struct{}{}
	}
	// Fallback defaults only for names already in core set (or when orphans enabled).
	for modelName := range fallbackConfigs {
		if _, ok := coreNames[modelName]; ok || opts.IncludeOrphans {
			names[modelName] = struct{}{}
		}
	}
	if opts.IncludeOrphans {
		for modelName := range overrideByName {
			names[modelName] = struct{}{}
		}
		for modelName := range fallbackConfigs {
			names[modelName] = struct{}{}
		}
		expandPricingAliases(overrideByName, names)
		expandPricingAliases(officialByName, names)
	} else {
		// Keep only overrides that hit core/alias names.
		// aliases already expanded into coreNames via expandPricingAliases above.
	}

	modelNames := make([]string, 0, len(names))
	for modelName := range names {
		modelNames = append(modelNames, modelName)
	}
	sort.Strings(modelNames)

	viewsByName := make(map[string]ModelPricingView, len(modelNames))
	for _, modelName := range modelNames {
		view := ModelPricingView{ModelName: modelName, Authority: model.AuthorityLevelFallback, AuthorityModelName: modelName}
		if row, ok := lookupPricingValue(modelName, officialByName); ok {
			cfg := model.ModelPricingConfigFromOfficialPrice(row)
			officialHash, err := model.ModelPricingConfigHash(cfg)
			if err != nil {
				return nil, fmt.Errorf("hash official pricing for %s: %w", row.ModelName, err)
			}
			view.Authority = model.AuthorityLevelOfficial
			view.AuthorityModelName = row.ModelName
			view.EffectiveConfig = cfg
			view.OfficialConfig = &cfg
			view.OfficialConfigHash = officialHash
			view.OfficialStale = row.Stale
			view.OfficialLastConfirmedAt = row.LastConfirmedAt
		} else if cfg, ok := lookupPricingValue(modelName, fallbackConfigs); ok {
			view.EffectiveConfig = cfg
		}
		if item, ok := lookupPricingValue(modelName, overrideByName); ok {
			cfg, valid, err := model.ParseModelPricingConfig(item.PricingConfig)
			if err != nil {
				return nil, fmt.Errorf("parse manual pricing override for %s: %w", modelName, err)
			}
			if valid {
				view.Authority = model.AuthorityLevelManual
				view.EffectiveConfig = cfg
				view.AuthorityModelName = item.ModelName
				view.ManualConfig = &cfg
				view.ManualOrigin = item.Origin
				view.PricingConflict = item.ModelName == modelName &&
					view.OfficialConfig != nil &&
					!model.ModelPricingConfigsEqual(cfg, *view.OfficialConfig) &&
					item.ReviewedOfficialHash != view.OfficialConfigHash
			}
		}
		// Drop pure-fallback rows that have empty effective config and no core membership when not orphan mode.
		if !opts.IncludeOrphans {
			if _, inCore := coreNames[modelName]; !inCore && view.ManualConfig == nil && view.OfficialConfig == nil {
				continue
			}
		}
		viewsByName[modelName] = view
	}

	ordered := make([]string, 0, len(viewsByName))
	for name := range viewsByName {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	return &PricingResolver{viewsByName: viewsByName, names: ordered}, nil
}

// Resolve returns pricing authority for one model name.
func (r *PricingResolver) Resolve(modelName string) (ModelPricingView, bool) {
	if r == nil {
		return ModelPricingView{}, false
	}
	for _, candidate := range ratio_setting.PricingLookupNames(modelName) {
		if view, ok := r.viewsByName[candidate]; ok {
			return view, true
		}
	}
	return ModelPricingView{}, false
}

// List returns all projected views in stable order.
func (r *PricingResolver) List() []ModelPricingView {
	if r == nil {
		return nil
	}
	out := make([]ModelPricingView, 0, len(r.names))
	for _, name := range r.names {
		out = append(out, r.viewsByName[name])
	}
	return out
}

// ListModelPricing builds the management pricing list via PricingResolver.
// IncludeOrphans defaults to true for compatibility with existing admin views and
// fallback-only rows; call ListModelPricingWithOptions to hide orphan noise.
func ListModelPricing(ctx context.Context) ([]ModelPricingView, error) {
	return ListModelPricingWithOptions(ctx, PricingResolveOptions{IncludeOrphans: true})
}

// ListModelPricingWithOptions allows audit callers to include or hide orphan overrides.
func ListModelPricingWithOptions(_ context.Context, opts PricingResolveOptions) ([]ModelPricingView, error) {
	resolver, err := BuildPricingResolver(opts)
	if err != nil {
		return nil, err
	}
	return resolver.List(), nil
}
