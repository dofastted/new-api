package controller

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func filterPricingByUsableGroups(pricing []model.Pricing, usableGroup map[string]string) []model.Pricing {
	if len(pricing) == 0 {
		return pricing
	}
	if len(usableGroup) == 0 {
		return []model.Pricing{}
	}

	filtered := make([]model.Pricing, 0, len(pricing))
	for _, item := range pricing {
		visibleGroups := make([]string, 0, len(item.EnableGroup))
		hasAll := false
		for _, group := range item.EnableGroup {
			if group == "all" {
				hasAll = true
				visibleGroups = append(visibleGroups, group)
				continue
			}
			if _, ok := usableGroup[group]; ok {
				visibleGroups = append(visibleGroups, group)
			}
		}
		if hasAll || len(visibleGroups) > 0 {
			copied := item
			copied.EnableGroup = visibleGroups
			filtered = append(filtered, copied)
		}
	}
	return filtered
}

func GetPricing(c *gin.Context) {
	pricing := model.GetPricing()
	providerGroups, err := model.ListOnlineProviderGroupOptionsForUser(c.GetInt("id"), c.GetString("user_group"))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	usableGroup := make(map[string]string, len(providerGroups))
	groupRatio := make(map[string]float64, len(providerGroups))
	for _, group := range providerGroups {
		usableGroup[group.Name] = group.Description
		groupRatio[group.Name] = group.UsageRatio
	}

	pricing = filterPricingByUsableGroups(pricing, usableGroup)

	c.JSON(200, gin.H{
		"success":            true,
		"data":               pricing,
		"vendors":            model.GetVendors(),
		"group_ratio":        groupRatio,
		"usable_group":       usableGroup,
		"supported_endpoint": model.GetSupportedEndpointMap(),
		"auto_groups":        service.GetUserAutoGroupForContext(c),
		"pricing_version":    "a42d372ccf0b5dd13ecf71203521f9d2",
	})
}

func ResetModelRatio(c *gin.Context) {
	CalibrateModelPricing(c)
}
