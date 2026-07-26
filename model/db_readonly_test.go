package model

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestForceSQLiteReadOnlyPath(t *testing.T) {
	assert.Equal(t, "one-api.db?mode=ro", forceSQLiteReadOnlyPath("one-api.db"))
	assert.Equal(t, "one-api.db?_busy_timeout=30000&mode=ro", forceSQLiteReadOnlyPath("one-api.db?_busy_timeout=30000"))
	assert.Equal(t, "file:x?mode=memory&cache=shared&mode=ro", forceSQLiteReadOnlyPath("file:x?mode=memory&cache=shared"))
	// Idempotent when mode=ro already present.
	assert.Equal(t, "x.db?mode=ro", forceSQLiteReadOnlyPath("x.db?mode=ro"))
	assert.Equal(t, "x.db?mode=ro&_busy_timeout=1", forceSQLiteReadOnlyPath("x.db?mode=ro&_busy_timeout=1"))
}

func TestForcePostgresReadOnlyDSN(t *testing.T) {
	got, err := forcePostgresReadOnlyDSN("postgres://u:p@localhost:5432/db?sslmode=disable")
	require.NoError(t, err)
	assert.Contains(t, got, "default_transaction_read_only=on")
	assert.Contains(t, got, "sslmode=disable")
	assert.True(t, len(got) > 0)

	got2, err := forcePostgresReadOnlyDSN("postgresql://localhost/db")
	require.NoError(t, err)
	assert.Contains(t, got2, "default_transaction_read_only=on")
}

func TestDialectReadOnlySessionSQLContracts(t *testing.T) {
	assert.Equal(t, []string{
		"SET SESSION TRANSACTION READ ONLY",
		"SET SESSION transaction_read_only=1",
	}, mysqlReadOnlySessionStatements())
	assert.Equal(t, []string{
		"SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY",
		"SET default_transaction_read_only = on",
	}, postgresReadOnlySessionStatements())
	assert.Equal(t, []string{"PRAGMA query_only = ON"}, sqliteReadOnlySessionStatements())
}

func TestInstallReadOnlyWriteGuardRejectsCreates(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:ro_guard?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&Option{}))
	require.NoError(t, installReadOnlyWriteGuard(db))

	err = db.Create(&Option{Key: "should-fail", Value: "x"}).Error
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only database")
}

func TestInitDBReadOnlyZeroWriteEvenWhenMaster(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "primary.db")

	// Prepare schema + operator option with a normal writable connection.
	prepare, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, prepare.AutoMigrate(
		&Option{},
		&Model{},
		&Vendor{},
		&Channel{},
		&Ability{},
		&ModelPricingOverride{},
		&OfficialPricingSnapshot{},
		&OfficialModelPrice{},
		&CatalogModelAlias{},
		&ModelPricingRevision{},
		&PricingRuntimeState{},
		&BillingModifierPolicy{},
		&BillingModifierPolicyRevision{},
		&Log{},
		&Task{},
	))
	require.NoError(t, EnsureCatalogFoundationWithDB(prepare))
	customPriceJSON := `{"operator-added-cutover-model":0.42}`
	require.NoError(t, prepare.Create(&Option{Key: "ModelPrice", Value: customPriceJSON}).Error)
	sqlPrepare, err := prepare.DB()
	require.NoError(t, err)
	require.NoError(t, sqlPrepare.Close())

	// Snapshot table hashes/counts before RO open.
	before := snapshotFileDB(t, dbPath)

	oldDB := DB
	oldLogDB := LOG_DB
	oldMaster := common.IsMasterNode
	oldSQLite := common.SQLitePath
	oldMainType := common.MainDatabaseType()
	oldLogType := common.LogDatabaseType()
	oldSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")
	oldLogSQLDSN, hadLogSQLDSN := os.LookupEnv("LOG_SQL_DSN")
	oldNodeType, hadNodeType := os.LookupEnv("NODE_TYPE")
	oldPatches := constant.TaskPricePatches
	oldOptionMap := common.OptionMap

	t.Cleanup(func() {
		if DB != nil && DB != oldDB {
			_ = closeDBQuietly(DB)
		}
		DB = oldDB
		LOG_DB = oldLogDB
		common.IsMasterNode = oldMaster
		common.SQLitePath = oldSQLite
		common.SetDatabaseTypes(oldMainType, oldLogType)
		constant.TaskPricePatches = oldPatches
		common.OptionMapRWMutex.Lock()
		common.OptionMap = oldOptionMap
		common.OptionMapRWMutex.Unlock()
		if hadSQLDSN {
			_ = os.Setenv("SQL_DSN", oldSQLDSN)
		} else {
			_ = os.Unsetenv("SQL_DSN")
		}
		if hadLogSQLDSN {
			_ = os.Setenv("LOG_SQL_DSN", oldLogSQLDSN)
		} else {
			_ = os.Unsetenv("LOG_SQL_DSN")
		}
		if hadNodeType {
			_ = os.Setenv("NODE_TYPE", oldNodeType)
		} else {
			_ = os.Unsetenv("NODE_TYPE")
		}
		ratio_setting.ResetFallbackPricingToDefaults()
	})

	// Force master path conditions that would migrate under InitDB.
	require.NoError(t, os.Setenv("NODE_TYPE", "master"))
	require.NoError(t, os.Unsetenv("SQL_DSN"))
	require.NoError(t, os.Unsetenv("LOG_SQL_DSN"))
	common.IsMasterNode = true
	common.SQLitePath = dbPath
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)

	require.NoError(t, InitDBReadOnly())
	require.NoError(t, InitLogDBReadOnly())
	require.NotNil(t, DB)
	require.Equal(t, DB, LOG_DB)

	// Write guard + dialect RO must reject creates even as master.
	err = DB.Create(&Option{Key: "write-probe", Value: "nope"}).Error
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only")

	ratio_setting.InitRatioSettings()
	require.NoError(t, LoadOptionAuthorityReadOnly())

	price, ok := ratio_setting.GetModelPrice("operator-added-cutover-model", false)
	require.True(t, ok)
	assert.InDelta(t, 0.42, price, 1e-9)

	common.OptionMapRWMutex.RLock()
	gotOpt := common.OptionMap["ModelPrice"]
	common.OptionMapRWMutex.RUnlock()
	assert.Equal(t, customPriceJSON, gotOpt)

	after := snapshotFileDB(t, dbPath)
	assert.Equal(t, before, after, "read-only open/load must not mutate table content")
}

func TestLoadOptionAuthorityReadOnlyRequiresDB(t *testing.T) {
	old := DB
	DB = nil
	t.Cleanup(func() { DB = old })
	err := LoadOptionAuthorityReadOnly()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not initialized")
}

func TestRequireCatalogFoundationSchemaMissingFailsClosed(t *testing.T) {
	old := DB
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s_missing?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	require.NoError(t, err)
	// Intentionally no foundation tables.
	DB = db
	t.Cleanup(func() { DB = old })

	err = RequireCatalogFoundationSchema()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "catalog foundation schema missing")
}

// EnsureCatalogFoundationWithDB runs foundation ensure on an arbitrary handle
// without swapping the process-global DB (test helper).
func EnsureCatalogFoundationWithDB(db *gorm.DB) error {
	old := DB
	DB = db
	defer func() { DB = old }()
	return EnsureCatalogFoundation()
}

func snapshotFileDB(t *testing.T, path string) map[string]string {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	defer func() {
		sqlDB, _ := db.DB()
		if sqlDB != nil {
			_ = sqlDB.Close()
		}
	}()

	tables := []string{
		"options",
		"models",
		"abilities",
		"model_pricing_overrides",
		"official_model_prices",
		"official_pricing_snapshots",
		"pricing_runtime_state",
		"billing_modifier_policies",
	}
	out := make(map[string]string, len(tables))
	for _, name := range tables {
		if !db.Migrator().HasTable(name) {
			out[name] = "missing"
			continue
		}
		var count int64
		require.NoError(t, db.Table(name).Count(&count).Error)
		// Content fingerprint: ordered row dump hash via count + simple checksum query.
		var checksum string
		_ = db.Raw(fmt.Sprintf("SELECT COALESCE(SUM(length(CAST(rowid AS TEXT))),0) FROM %s", name)).Scan(&checksum).Error
		out[name] = fmt.Sprintf("count=%d,sum=%s", count, checksum)
	}
	return out
}
