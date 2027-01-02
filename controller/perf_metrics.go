package controller

import (
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
)

func GetPerfMetricsSummary(c *gin.Context) {
	hours := 24
	if rawHours := c.Query("hours"); rawHours != "" {
		if parsed, err := strconv.Atoi(rawHours); err == nil {
			hours = parsed
		}
	}

	activeGroups := append(lo.Keys(ratio_setting.GetGroupRatioCopy()), "auto")
	visibleGroups, err := model.FilterVisibleProviderGroupsForUser(activeGroups, c.GetInt("id"), c.GetString("user_group"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	result, err := perfmetrics.QuerySummaryAll(hours, visibleGroups)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    result,
	})
}

func GetPerfMetrics(c *gin.Context) {
	modelName := c.Query("model")
	if modelName == "" {
		c.JSON(http.StatusBadRequest, gin.H{
			"success": false,
			"message": "model is required",
		})
		return
	}

	hours := 24
	if rawHours := c.Query("hours"); rawHours != "" {
		if parsed, err := strconv.Atoi(rawHours); err == nil {
			hours = parsed
		}
	}

	result, err := perfmetrics.Query(perfmetrics.QueryParams{
		Model: modelName,
		Group: c.Query("group"),
		Hours: hours,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	filtered, err := filterActiveGroupsForUser(c, result.Groups)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	result.Groups = filtered

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    result,
	})
}

func filterActiveGroupsForUser(c *gin.Context, groups []perfmetrics.GroupResult) ([]perfmetrics.GroupResult, error) {
	activeRatios := ratio_setting.GetGroupRatioCopy()
	active := lo.Filter(groups, func(g perfmetrics.GroupResult, _ int) bool {
		_, ok := activeRatios[g.Group]
		return ok || g.Group == "auto"
	})
	names := make([]string, 0, len(active))
	for _, g := range active {
		names = append(names, g.Group)
	}
	visibleNames, err := model.FilterVisibleProviderGroupsForUser(names, c.GetInt("id"), c.GetString("user_group"))
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(visibleNames))
	for _, name := range visibleNames {
		allowed[name] = struct{}{}
	}
	return lo.Filter(active, func(g perfmetrics.GroupResult, _ int) bool {
		_, ok := allowed[g.Group]
		return ok
	}), nil
}
