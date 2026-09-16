package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModelResolveAuthorityLevel(t *testing.T) {
	require.Equal(t, AuthorityLevelFallback, (*Model)(nil).ResolveAuthorityLevel())
	require.Equal(t, AuthorityLevelLocal, (&Model{SyncOfficial: 0}).ResolveAuthorityLevel())
	require.Equal(t, AuthorityLevelLocal, (&Model{SyncOfficial: 1}).ResolveAuthorityLevel())
	require.Equal(t, AuthorityLevelFallback, (&Model{SyncOfficial: 1, AuthorityLevel: AuthorityLevelFallback}).ResolveAuthorityLevel())
}

func TestModelMetadataContentHashStableAcrossPricingAndSyncOfficial(t *testing.T) {
	base := &Model{
		ModelName:   "hash-meta-model",
		Description: "local description",
		Icon:        "icon-a",
		Tags:        "chat,text",
		VendorID:    3,
		Endpoints:   `["/v1/chat/completions"]`,
		Status:      1,
		NameRule:    NameRuleExact,
	}
	hash, err := base.MetadataContentHash()
	require.NoError(t, err)
	require.NotEmpty(t, hash)
	require.Equal(t, MetadataSourceLocal, base.MetadataSource())

	priced := *base
	priced.PricingConfig = `{"mode":"per-token","ratio":9,"completion_ratio":11}`
	priced.SyncOfficial = 1
	priced.PricingAuthority = AuthorityLevelManual
	priced.PricingOfficialStale = true
	priced.PricingOfficialLastConfirmedAt = 123
	priced.BoundChannels = []BoundChannel{{Name: "ch", Type: 1}}
	priced.EnableGroups = []string{"default"}
	priced.QuotaTypes = []int{1}
	priced.MatchedModels = []string{"hash-meta-model-x"}
	priced.MatchedCount = 1
	priced.CreatedTime = 111
	priced.UpdatedTime = 222
	pricedHash, err := priced.MetadataContentHash()
	require.NoError(t, err)
	require.Equal(t, hash, pricedHash, "pricing/operational/sync_official must not affect metadata content_hash")

	changed := *base
	changed.Description = "metadata changed"
	changedHash, err := changed.MetadataContentHash()
	require.NoError(t, err)
	require.NotEqual(t, hash, changedHash)

	statusChanged := *base
	statusChanged.Status = 0
	statusHash, err := statusChanged.MetadataContentHash()
	require.NoError(t, err)
	require.NotEqual(t, hash, statusHash)
}
