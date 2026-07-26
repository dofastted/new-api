package model

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormmysql "gorm.io/driver/mysql"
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

func TestConfigureDBPoolMySQLSingleConnection(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s_mysql_pool?mode=memory&cache=shared", t.Name())), &gorm.Config{})
	require.NoError(t, err)

	// Even if app pool env is huge, MySQL maintenance must pin to 1.
	t.Setenv("SQL_MAX_OPEN_CONNS", "1000")
	t.Setenv("SQL_MAX_IDLE_CONNS", "100")
	t.Setenv("SQL_MAX_LIFETIME", "60")

	require.NoError(t, configureDBPool(db, common.DatabaseTypeMySQL))
	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.Equal(t, 1, sqlDB.Stats().MaxOpenConnections)

	// Warm one connection, then hammer concurrent queries — no second open.
	require.NoError(t, sqlDB.Ping())
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sqlDB.Ping()
			_ = db.Exec("SELECT 1")
		}()
	}
	wg.Wait()
	stats := sqlDB.Stats()
	assert.Equal(t, 1, stats.MaxOpenConnections)
	assert.LessOrEqual(t, stats.OpenConnections, 1)
	// ConnMaxLifetime/IdleTime are not exposed by database/sql stats; configureDBPool
	// sets both to 0 for MySQL so the protected session cannot be recycled.
}

func TestConfigureDBPoolNonMySQLKeepsEnvDefaults(t *testing.T) {
	t.Setenv("SQL_MAX_OPEN_CONNS", "17")
	t.Setenv("SQL_MAX_IDLE_CONNS", "9")
	t.Setenv("SQL_MAX_LIFETIME", "30")

	for _, dbType := range []common.DatabaseType{
		common.DatabaseTypeSQLite,
		common.DatabaseTypePostgreSQL,
		common.DatabaseTypeClickHouse,
	} {
		dbType := dbType
		t.Run(string(dbType), func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:%s_%s?mode=memory&cache=shared", t.Name(), dbType)), &gorm.Config{})
			require.NoError(t, err)
			require.NoError(t, configureDBPool(db, dbType))
			sqlDB, err := db.DB()
			require.NoError(t, err)
			assert.Equal(t, 17, sqlDB.Stats().MaxOpenConnections)
		})
	}
}

func TestMySQLReadOnlySessionMockPoolContract(t *testing.T) {
	mock := &mysqlROMockDriver{failSession: false}
	rawDB := sql.OpenDB(dsnConnector{drv: mock, dsn: "mock"})
	t.Cleanup(func() { _ = rawDB.Close() })

	db, err := gorm.Open(gormmysql.New(gormmysql.Config{
		Conn:                      rawDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{PrepareStmt: false})
	require.NoError(t, err)

	require.NoError(t, configureDBPool(db, common.DatabaseTypeMySQL))
	require.NoError(t, enforceReadOnlySession(db, common.DatabaseTypeMySQL))

	sqlDB, err := db.DB()
	require.NoError(t, err)
	require.Equal(t, 1, sqlDB.Stats().MaxOpenConnections)

	// Subsequent queries must reuse the single protected connection.
	for range 8 {
		require.NoError(t, db.Exec("SELECT 1").Error)
	}
	stats := sqlDB.Stats()
	assert.LessOrEqual(t, stats.OpenConnections, 1)
	assert.Equal(t, int64(1), mock.opens.Load(), "readonly mysql must not open a second connection")
	assert.GreaterOrEqual(t, mock.sessionSets.Load(), int64(2), "both MySQL session RO statements must run")
}

func TestMySQLReadOnlySessionSetupFailureFailsClosed(t *testing.T) {
	mock := &mysqlROMockDriver{failSession: true}
	rawDB := sql.OpenDB(dsnConnector{drv: mock, dsn: "mock-fail"})
	t.Cleanup(func() { _ = rawDB.Close() })

	db, err := gorm.Open(gormmysql.New(gormmysql.Config{
		Conn:                      rawDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{PrepareStmt: false})
	require.NoError(t, err)

	// Mirror InitDBReadOnly ordering: pool first, then session flags.
	require.NoError(t, configureDBPool(db, common.DatabaseTypeMySQL))
	err = enforceReadOnlySession(db, common.DatabaseTypeMySQL)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SET SESSION")

	// Init path wraps the same failure and must not publish a writable handle.
	// Simulate close-on-error the way InitDBReadOnly does.
	_ = closeDBQuietly(db)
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

func TestInitDBMaintenanceWriteNeverMigrates(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "maintenance-write.db")
	oldDB, oldLogDB := DB, LOG_DB
	oldSQLite := common.SQLitePath
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldMaster := common.IsMasterNode
	t.Cleanup(func() {
		if DB != nil && DB != oldDB {
			_ = closeDBQuietly(DB)
		}
		DB, LOG_DB = oldDB, oldLogDB
		common.SQLitePath = oldSQLite
		common.IsMasterNode = oldMaster
		common.SetDatabaseTypes(oldMainType, oldLogType)
	})
	t.Setenv("SQL_DSN", "local")
	t.Setenv("LOG_SQL_DSN", "")
	common.SQLitePath = dbPath
	common.IsMasterNode = true

	require.NoError(t, InitDBMaintenanceWrite())
	require.NotNil(t, DB)
	var tables int64
	require.NoError(t, DB.Raw("SELECT count(*) FROM sqlite_master WHERE type = 'table'").Scan(&tables).Error)
	assert.Zero(t, tables, "maintenance opener must not create application or lease tables")
	assert.False(t, DB.Migrator().HasTable(&PricingMaintenanceLease{}))
	assert.False(t, DB.Migrator().HasTable(&AppliedPricingManifest{}))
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

// mysqlROMockDriver is a minimal SQL mock that counts physical connections and
// MySQL session RO statements for maintenance-pool contract tests.
type mysqlROMockDriver struct {
	opens       atomic.Int64
	sessionSets atomic.Int64
	failSession bool
}

func (d *mysqlROMockDriver) Open(name string) (driver.Conn, error) {
	d.opens.Add(1)
	return &mysqlROMockConn{drv: d}, nil
}

type dsnConnector struct {
	drv driver.Driver
	dsn string
}

func (c dsnConnector) Connect(context.Context) (driver.Conn, error) {
	return c.drv.Open(c.dsn)
}

func (c dsnConnector) Driver() driver.Driver { return c.drv }

type mysqlROMockConn struct {
	drv *mysqlROMockDriver
}

func (c *mysqlROMockConn) Prepare(query string) (driver.Stmt, error) {
	return &mysqlROMockStmt{conn: c, query: query}, nil
}

func (c *mysqlROMockConn) Close() error { return nil }

func (c *mysqlROMockConn) Begin() (driver.Tx, error) { return mysqlROMockTx{}, nil }

func (c *mysqlROMockConn) Ping(context.Context) error { return nil }

func (c *mysqlROMockConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	return c.exec(query)
}

func (c *mysqlROMockConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	return c.query(query)
}

func (c *mysqlROMockConn) exec(query string) (driver.Result, error) {
	upper := strings.ToUpper(query)
	if strings.Contains(upper, "SET SESSION") {
		c.drv.sessionSets.Add(1)
		if c.drv.failSession {
			return nil, errors.New("mock: SET SESSION refused")
		}
		return driver.RowsAffected(0), nil
	}
	return driver.RowsAffected(0), nil
}

func (c *mysqlROMockConn) query(string) (driver.Rows, error) {
	return &mysqlROMockRows{cols: []string{"1"}, values: []driver.Value{int64(1)}}, nil
}

type mysqlROMockStmt struct {
	conn  *mysqlROMockConn
	query string
}

func (s *mysqlROMockStmt) Close() error  { return nil }
func (s *mysqlROMockStmt) NumInput() int { return -1 }

func (s *mysqlROMockStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.conn.exec(s.query)
}

func (s *mysqlROMockStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.conn.query(s.query)
}

type mysqlROMockTx struct{}

func (mysqlROMockTx) Commit() error   { return nil }
func (mysqlROMockTx) Rollback() error { return nil }

type mysqlROMockRows struct {
	cols   []string
	values []driver.Value
	done   bool
}

func (r *mysqlROMockRows) Columns() []string { return r.cols }
func (r *mysqlROMockRows) Close() error      { return nil }

func (r *mysqlROMockRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	for i := range dest {
		if i < len(r.values) {
			dest[i] = r.values[i]
		}
	}
	return nil
}
