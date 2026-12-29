package model

import (
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestQuotaDataBucketsAllowSeparateNodeNames(t *testing.T) {
	dsn := fmt.Sprintf("file:quota_data_unique_%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&QuotaData{}))

	row := QuotaData{
		UserID:    1,
		Username:  "quota-user",
		ModelName: "quota-model",
		CreatedAt: 1700000000,
		UseGroup:  "default",
		TokenID:   2,
		ChannelID: 3,
		NodeName:  "node-a",
		Count:     1,
		Quota:     10,
	}
	require.NoError(t, db.Create(&row).Error)

	second := row
	second.Id = 0
	second.NodeName = "node-b"
	second.Count = 2
	second.Quota = 20
	require.NoError(t, db.Create(&second).Error)

	var rows []QuotaData
	require.NoError(t, db.Order("id ASC").Find(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, "node-a", rows[0].NodeName)
	require.Equal(t, "node-b", rows[1].NodeName)
}
