package model

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProviderGroupIsAllowedForUserGroupSinglePredicate(t *testing.T) {
	tests := []struct {
		name      string
		allowed   JSONStringList
		userGroup string
		want      bool
	}{
		{name: "empty allows unauthenticated", allowed: nil, userGroup: "", want: true},
		{name: "empty allows default", allowed: JSONStringList{}, userGroup: "default", want: true},
		{name: "restricted denies unauthenticated", allowed: JSONStringList{"alpha"}, userGroup: "", want: false},
		{name: "restricted denies outsider", allowed: JSONStringList{"alpha", "beta"}, userGroup: "default", want: false},
		{name: "restricted allows first group", allowed: JSONStringList{"alpha", "beta"}, userGroup: "alpha", want: true},
		{name: "restricted allows second group with spaces", allowed: JSONStringList{" alpha ", "beta"}, userGroup: " beta ", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pg := ProviderGroup{AllowedUserGroups: tt.allowed}
			assert.Equal(t, tt.want, pg.IsAllowedForUserGroup(tt.userGroup))
			opt := ProviderGroupOption{AllowedUserGroups: tt.allowed}
			assert.Equal(t, tt.want, opt.IsAllowedForUserGroup(tt.userGroup))
		})
	}
}

func TestApplyProviderGroupConfigurationAllowedUserGroupsLifecycle(t *testing.T) {
	clearProviderGroupTestTables(t)

	require.NoError(t, DB.Create(&ProviderGroup{
		Id:          9701,
		Name:        "scoped-cfg",
		DisplayName: "scoped-cfg",
		Status:      ProviderGroupStatusEnabled,
		UsageRatio:  1,
	}).Error)

	// Setting allowed_user_groups trims, deduplicates, and drops empty entries.
	restricted := JSONStringList{" team-a ", "team-b", "team-a", ""}
	result, err := ApplyProviderGroupConfiguration(9701, ProviderGroupConfigurationUpdate{
		Metadata: &ProviderGroupMetadataUpdate{
			DisplayName:       "Scoped",
			Description:       "desc",
			Status:            ProviderGroupStatusEnabled,
			UsageRatio:        1.2,
			AllowedUserGroups: &restricted,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"team-a", "team-b"}, result.Group.AllowedUserGroups.Strings())

	// Omitting AllowedUserGroups (nil pointer) preserves the existing allowlist.
	result, err = ApplyProviderGroupConfiguration(9701, ProviderGroupConfigurationUpdate{
		Metadata: &ProviderGroupMetadataUpdate{
			DisplayName: "Scoped Updated",
			Description: "desc2",
			Status:      ProviderGroupStatusEnabled,
			UsageRatio:  1.2,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"team-a", "team-b"}, result.Group.AllowedUserGroups.Strings())

	// Rejecting oversized allowlist leaves existing row untouched.
	var oversized JSONStringList
	for i := 0; i < 200; i++ {
		oversized = append(oversized, fmt.Sprintf("very-long-user-group-name-%03d", i))
	}
	_, err = ApplyProviderGroupConfiguration(9701, ProviderGroupConfigurationUpdate{
		Metadata: &ProviderGroupMetadataUpdate{
			DisplayName:       "Should Fail",
			Status:            ProviderGroupStatusEnabled,
			UsageRatio:        1.2,
			AllowedUserGroups: &oversized,
		},
	})
	require.Error(t, err)
	var stored ProviderGroup
	require.NoError(t, DB.First(&stored, 9701).Error)
	assert.Equal(t, []string{"team-a", "team-b"}, stored.AllowedUserGroups.Strings())

	// Explicitly clearing AllowedUserGroups with empty slice restores public access.
	empty := JSONStringList{}
	result, err = ApplyProviderGroupConfiguration(9701, ProviderGroupConfigurationUpdate{
		Metadata: &ProviderGroupMetadataUpdate{
			DisplayName:       "Scoped Public Again",
			Status:            ProviderGroupStatusEnabled,
			UsageRatio:        1.2,
			AllowedUserGroups: &empty,
		},
	})
	require.NoError(t, err)
	assert.Empty(t, result.Group.AllowedUserGroups.Strings())
	assert.True(t, result.Group.IsAllowedForUserGroup(""))
	assert.True(t, result.Group.IsAllowedForUserGroup("default"))
}

func TestProviderGroupAllowedUserGroupsBlueGreenBackwardCompatibility(t *testing.T) {
	clearProviderGroupTestTables(t)

	// Verify the allowed_user_groups column metadata and cross-DB type compatibility
	// across SQLite, MySQL, and PostgreSQL dialect type names.
	statement := &gorm.Statement{DB: DB}
	require.NoError(t, statement.Parse(&ProviderGroup{}))
	field := statement.Schema.LookUpField("allowed_user_groups")
	require.NotNil(t, field)
	assert.True(t, field.NotNull)
	assert.True(t, field.HasDefaultValue)
	assert.Equal(t, "", field.DefaultValue)
	for _, dialectType := range []string{"varchar(2048)", "varchar", "character varying", "text"} {
		assert.True(t, schemaColumnTypeCompatible(field, dialectType), "expected dialect type %q to be compatible", dialectType)
	}

	type sqliteTableInfo struct {
		Name      string  `gorm:"column:name"`
		Type      string  `gorm:"column:type"`
		NotNull   int     `gorm:"column:notnull"`
		DfltValue *string `gorm:"column:dflt_value"`
	}
	var cols []sqliteTableInfo
	require.NoError(t, DB.Raw(`PRAGMA table_info(provider_groups)`).Scan(&cols).Error)
	var found *sqliteTableInfo
	for i := range cols {
		if cols[i].Name == "allowed_user_groups" {
			found = &cols[i]
			break
		}
	}
	require.NotNil(t, found, "allowed_user_groups column must exist in provider_groups")
	assert.Equal(t, 1, found.NotNull)
	require.NotNil(t, found.DfltValue)
	assert.Contains(t, []string{"''", `""`}, *found.DfltValue)

	// Simulate an older blue-green binary inserting into provider_groups without
	// mentioning allowed_user_groups: the DB column default must supply '' so
	// old-version writes succeed and read back as unrestricted.
	require.NoError(t, DB.Exec(`
		INSERT INTO provider_groups (name, display_name, description, status, usage_ratio, required_client_family, is_auto, sort_order, created_time, updated_time)
		VALUES ('legacy-insert-group', 'Legacy Insert', '', 1, 1, '', 0, 0, 1, 1)
	`).Error)

	var inserted ProviderGroup
	require.NoError(t, DB.Where("name = ?", "legacy-insert-group").First(&inserted).Error)
	assert.Empty(t, inserted.AllowedUserGroups.Strings())
	assert.True(t, inserted.IsAllowedForUserGroup(""))
	assert.True(t, inserted.IsAllowedForUserGroup("default"))

	var raw string
	require.NoError(t, DB.Raw(`SELECT allowed_user_groups FROM provider_groups WHERE name = 'legacy-insert-group'`).Scan(&raw).Error)
	assert.Equal(t, "", strings.TrimSpace(raw))
}

func TestListKnownUserGroupsIncludesReservedUsersAndAllowlists(t *testing.T) {
	clearProviderGroupTestTables(t)
	require.NoError(t, DB.AutoMigrate(&User{}))
	require.NoError(t, DB.Where("username = ?", "known-group-user").Unscoped().Delete(&User{}).Error)
	t.Cleanup(func() {
		DB.Where("username = ?", "known-group-user").Unscoped().Delete(&User{})
	})

	require.NoError(t, DB.Create(&User{
		Username: "known-group-user",
		Group:    "custom-user-tier",
		Status:   common.UserStatusEnabled,
		AffCode:  "kgu1",
	}).Error)
	require.NoError(t, DB.Create(&ProviderGroup{
		Name:              "allowlist-source",
		DisplayName:       "allowlist-source",
		Status:            ProviderGroupStatusEnabled,
		AllowedUserGroups: JSONStringList{"allowlist-only-tier"},
	}).Error)

	groups, err := ListKnownUserGroups()
	require.NoError(t, err)
	assert.Contains(t, groups, "default")
	assert.Contains(t, groups, "vip")
	assert.Contains(t, groups, "premium")
	assert.Contains(t, groups, "custom-user-tier")
	assert.Contains(t, groups, "allowlist-only-tier")
}

func TestCheckProviderGroupAccessAndApplyPolicyLegacyParity(t *testing.T) {
	clearProviderGroupTestTables(t)
	require.NoError(t, DB.AutoMigrate(&User{}))
	require.NoError(t, DB.Where("username IN ?", []string{"policy-insider", "policy-outsider"}).Unscoped().Delete(&User{}).Error)
	t.Cleanup(func() {
		DB.Where("username IN ?", []string{"policy-insider", "policy-outsider"}).Unscoped().Delete(&User{})
	})

	insider := User{Username: "policy-insider", Group: "vip-tier", Status: common.UserStatusEnabled, AffCode: "polin1"}
	outsider := User{Username: "policy-outsider", Group: "default", Status: common.UserStatusEnabled, AffCode: "polout1"}
	require.NoError(t, DB.Create(&insider).Error)
	require.NoError(t, DB.Create(&outsider).Error)

	require.NoError(t, DB.Create(&[]ProviderGroup{
		{Name: "open-listed", DisplayName: "Open Listed", Status: ProviderGroupStatusEnabled, UsageRatio: 1},
		{Name: "open-unlisted", DisplayName: "Open Unlisted", Status: ProviderGroupStatusEnabled, UsageRatio: 1},
		{Name: "scoped-unlisted", DisplayName: "Scoped Unlisted", Status: ProviderGroupStatusEnabled, UsageRatio: 1, AllowedUserGroups: JSONStringList{"vip-tier"}},
		{Name: "scoped-in-usable", DisplayName: "Scoped In Usable", Status: ProviderGroupStatusEnabled, UsageRatio: 1, AllowedUserGroups: JSONStringList{"vip-tier"}},
		{Name: "scoped-disabled", DisplayName: "Scoped Disabled", Status: ProviderGroupStatusEnabled, UsageRatio: 1, AllowedUserGroups: JSONStringList{"vip-tier"}},
	}).Error)
	require.NoError(t, DB.Model(&ProviderGroup{}).Where("name = ?", "scoped-disabled").Update("status", ProviderGroupStatusDisabled).Error)

	// CheckProviderGroupAccessForUser distinguishes missing, unrestricted, restricted, and disabled groups.
	missingRes, err := CheckProviderGroupAccessForUser("default", outsider.Id, "default")
	require.NoError(t, err)
	assert.Equal(t, ProviderGroupAccessResult{Exists: false, Online: false, Restricted: false, Allowed: false}, missingRes)

	openRes, err := CheckProviderGroupAccessForUser("open-unlisted", outsider.Id, "default")
	require.NoError(t, err)
	assert.Equal(t, ProviderGroupAccessResult{Exists: true, Online: true, Restricted: false, Allowed: true}, openRes)

	scopedInRes, err := CheckProviderGroupAccessForUser("scoped-unlisted", insider.Id, "default")
	require.NoError(t, err)
	assert.Equal(t, ProviderGroupAccessResult{Exists: true, Online: true, Restricted: true, Allowed: true}, scopedInRes)

	scopedOutRes, err := CheckProviderGroupAccessForUser("scoped-unlisted", outsider.Id, "vip-tier")
	require.NoError(t, err)
	assert.Equal(t, ProviderGroupAccessResult{Exists: true, Online: true, Restricted: true, Allowed: false}, scopedOutRes)

	disabledRes, err := CheckProviderGroupAccessForUser("scoped-disabled", insider.Id, "vip-tier")
	require.NoError(t, err)
	assert.Equal(t, ProviderGroupAccessResult{Exists: true, Online: false, Restricted: true, Allowed: false}, disabledRes)

	// ApplyProviderGroupAccessPolicy preserves legacy choices for unrestricted/non-provider groups
	// while making restricted groups follow AllowedUserGroups exclusively.
	legacy := []string{"default", "open-listed", "scoped-in-usable"}
	insiderGroups, err := ApplyProviderGroupAccessPolicy(legacy, insider.Id, "default")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"default", "open-listed", "scoped-in-usable", "scoped-unlisted"}, insiderGroups)

	outsiderGroups, err := ApplyProviderGroupAccessPolicy(legacy, outsider.Id, "vip-tier")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"default", "open-listed"}, outsiderGroups)
}
