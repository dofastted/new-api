package model

import (
	"os"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupUserDeletion(t *testing.T) (*User, *Token) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	oldDB, oldRedis, oldKey := DB, common.RedisEnabled, commonKeyCol
	t.Cleanup(func() {
		DB, common.RedisEnabled, commonKeyCol = oldDB, oldRedis, oldKey
		_ = sqlDB.Close()
	})
	DB, common.RedisEnabled, commonKeyCol = db, false, "`key`"
	require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &UserOAuthBinding{}))
	user := &User{Username: "owner", AffCode: "owner"}
	user.SetAccessToken("test-access")
	require.NoError(t, db.Create(user).Error)
	key := &Token{UserId: user.Id, Key: "testkey", UnlimitedQuota: true}
	require.NoError(t, key.Insert())
	return user, key
}

func TestDeleteUserCredentials(t *testing.T) {
	for _, hard := range []bool{false, true} {
		t.Run(map[bool]string{false: "soft", true: "hard"}[hard], func(t *testing.T) {
			user, key := setupUserDeletion(t)
			other := User{Username: "other", AffCode: "other"}
			require.NoError(t, DB.Create(&other).Error)
			require.NoError(t, (&Token{UserId: other.Id, Key: "otherkey", UnlimitedQuota: true}).Insert())
			previous := Token{UserId: user.Id, Key: "previous"}
			require.NoError(t, previous.Insert())
			require.NoError(t, previous.Delete())
			require.NoError(t, DB.Create(&UserOAuthBinding{UserId: user.Id, ProviderId: 1, ProviderUserId: "external"}).Error)
			_, err := ValidateUserToken(key.Key)
			require.NoError(t, err)
			if hard {
				require.NoError(t, HardDeleteUserById(user.Id))
			} else {
				require.NoError(t, DeleteUserById(user.Id))
			}
			var stored User
			err = DB.Unscoped().First(&stored, user.Id).Error
			if hard {
				assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
				var bindings int64
				require.NoError(t, DB.Model(&UserOAuthBinding{}).Where("user_id = ?", user.Id).Count(&bindings).Error)
				assert.Zero(t, bindings)
			} else {
				require.NoError(t, err)
				assert.True(t, stored.DeletedAt.Valid)
				assert.Nil(t, stored.AccessToken)
			}
			var count int64
			require.NoError(t, DB.Unscoped().Model(&Token{}).Where("user_id = ?", user.Id).Count(&count).Error)
			assert.Zero(t, count)
			owner, err := ValidateAccessToken("Bearer test-access")
			require.NoError(t, err)
			assert.Nil(t, owner)
			_, err = ValidateUserToken(key.Key)
			assert.ErrorIs(t, err, ErrTokenInvalid)
			assert.ErrorIs(t, (&Token{UserId: user.Id, Key: "latekey"}).Insert(), gorm.ErrRecordNotFound)
			valid, err := ValidateUserToken("otherkey")
			require.NoError(t, err)
			assert.Equal(t, other.Id, valid.UserId)
		})
	}
}

func TestDeleteUserRollback(t *testing.T) {
	user, key := setupUserDeletion(t)
	require.NoError(t, DB.Exec(`CREATE TRIGGER reject_delete BEFORE UPDATE OF deleted_at ON users
		BEGIN SELECT RAISE(ABORT, 'cannot delete'); END`).Error)
	require.ErrorContains(t, user.Delete(), "cannot delete")
	owner, err := ValidateAccessToken("Bearer test-access")
	require.NoError(t, err)
	require.NotNil(t, owner)
	assert.Equal(t, user.Id, owner.Id)
	_, err = ValidateUserToken(key.Key)
	require.NoError(t, err)
}

func TestDeleteUserRedisRevocation(t *testing.T) {
	socket := os.Getenv("TEST_REDIS_SOCKET")
	if socket == "" {
		t.Skip("requires an isolated Redis test socket")
	}
	user, key := setupUserDeletion(t)
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
	old := common.RDB
	common.RDB, common.RedisEnabled = client, true
	t.Cleanup(func() {
		common.RDB = old
		_ = client.Close()
	})
	require.NoError(t, updateUserCache(*user))
	require.NoError(t, cacheSetToken(*key))
	_, err := ValidateUserToken(key.Key)
	require.NoError(t, err)
	require.NoError(t, user.HardDelete())
	_, err = cacheGetUserBase(user.Id)
	assert.Error(t, err)
	_, err = cacheGetTokenByKey(key.Key)
	assert.Error(t, err)

	// Simulate cache writes that were queued before deletion and finish afterwards.
	require.NoError(t, updateUserCache(*user))
	require.NoError(t, cacheSetToken(*key))
	_, err = ValidateUserToken(key.Key)
	assert.ErrorIs(t, err, ErrTokenInvalid)
}
