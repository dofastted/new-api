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
