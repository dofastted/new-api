package model

import (
	"fmt"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestQuotaDataBucketRejectsDuplicateRows(t *testing.T) {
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

	duplicate := row
	duplicate.Id = 0
	duplicate.Count = 2
	require.Error(t, db.Create(&duplicate).Error)
}

func TestDeduplicateQuotaDataBucketsMergesHistoricalRowsBeforeIndexCreation(t *testing.T) {
	dsn := fmt.Sprintf("file:quota_data_deduplicate_%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&QuotaData{}))
	require.NoError(t, db.Migrator().DropIndex(&QuotaData{}, quotaDataBucketIndexName))

	first := QuotaData{
		UserID:    2,
		Username:  "historical-user",
		ModelName: "historical-model",
		CreatedAt: 1700003600,
		UseGroup:  "default",
		TokenID:   4,
		ChannelID: 5,
		NodeName:  "old-master",
		TokenUsed: 3,
		Count:     1,
		Quota:     10,
	}
	second := first
	second.TokenUsed = 7
	second.Count = 2
	second.Quota = 20
	require.NoError(t, db.Create(&first).Error)
	require.NoError(t, db.Create(&second).Error)

	previousDB := DB
	DB = db
	t.Cleanup(func() { DB = previousDB })

	require.NoError(t, deduplicateQuotaDataBuckets())

	var rows []QuotaData
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1)
	require.Equal(t, 3, rows[0].Count)
	require.Equal(t, 30, rows[0].Quota)
	require.Equal(t, 10, rows[0].TokenUsed)
	require.NoError(t, db.Migrator().CreateIndex(&QuotaData{}, quotaDataBucketIndexName))
}
