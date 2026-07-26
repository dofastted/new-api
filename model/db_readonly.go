package model

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/clickhouse"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var maintenanceDBLogger = logger.Default.LogMode(logger.Silent)

func maintenanceGormConfig(prepare bool) *gorm.Config {
	return &gorm.Config{PrepareStmt: prepare, Logger: maintenanceDBLogger}
}

func chooseDBMaintenanceWrite() (*gorm.DB, common.DatabaseType, error) {
	dsn := os.Getenv("SQL_DSN")
	if dsn == "" || strings.HasPrefix(dsn, "local") {
		common.SysLog("using SQLite as gated maintenance database")
		db, err := gorm.Open(sqlite.Open(common.SQLitePath), maintenanceGormConfig(true))
		return db, common.DatabaseTypeSQLite, err
	}
	if isClickHouseDSN(dsn) {
		return nil, "", fmt.Errorf("SQL_DSN does not support ClickHouse for the primary maintenance database")
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		common.SysLog("using PostgreSQL as gated maintenance database")
		db, err := gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}), maintenanceGormConfig(true))
		return db, common.DatabaseTypePostgreSQL, err
	}
	common.SysLog("using MySQL as gated maintenance database")
	if !strings.Contains(dsn, "parseTime") {
		if strings.Contains(dsn, "?") {
			dsn += "&parseTime=true"
		} else {
			dsn += "?parseTime=true"
		}
	}
	db, err := gorm.Open(mysql.Open(dsn), maintenanceGormConfig(true))
	return db, common.DatabaseTypeMySQL, err
}

const readOnlyWriteGuardName = "newapi:read_only_write_guard"

// InitDBReadOnly opens the primary database with dialect-enforced read-only
// session settings and never runs migrateDB, AutoMigrate, Ensure*, or seed.
// NODE_TYPE/IsMasterNode is intentionally ignored: maintenance inventory stays
// zero-write even when the process would otherwise be a master node.
func InitDBReadOnly() error {
	db, dbType, err := chooseDBReadOnly("SQL_DSN", false)
	if err != nil {
		return err
	}
	common.SetMainDatabaseType(dbType)
	if os.Getenv("LOG_SQL_DSN") == "" {
		common.SetLogDatabaseType(dbType)
	}
	initCol()
	if common.DebugEnabled {
		db = db.Debug()
	}
	if err := configureDBPool(db, dbType); err != nil {
		_ = closeDBQuietly(db)
		return err
	}
	if err := enforceReadOnlySession(db, dbType); err != nil {
		_ = closeDBQuietly(db)
		return fmt.Errorf("enforce primary read-only session: %w", err)
	}
	if err := installReadOnlyWriteGuard(db); err != nil {
		_ = closeDBQuietly(db)
		return err
	}
	DB = db
	common.SysLog("primary database opened read-only (no migrate/seed)")
	return nil
}

// InitDBMaintenanceWrite opens the primary database for an explicitly gated
// maintenance command. It configures the pool and publishes DB, but never runs
// migrateDB, AutoMigrate, Ensure*, schema creation, or startup seeding.
func InitDBMaintenanceWrite() error {
	db, dbType, err := chooseDBMaintenanceWrite()
	if err != nil {
		return err
	}
	common.SetMainDatabaseType(dbType)
	if os.Getenv("LOG_SQL_DSN") == "" {
		common.SetLogDatabaseType(dbType)
	}
	initCol()
	if common.DebugEnabled {
		db = db.Debug()
	}
	if err := configureDBPool(db, dbType); err != nil {
		_ = closeDBQuietly(db)
		return err
	}
	DB = db
	common.SysLog("primary database opened for gated maintenance (no migrate/seed)")
	return nil
}

// InitLogDBReadOnly opens LOG_DB read-only. When LOG_SQL_DSN is unset, LOG_DB
// reuses the already-opened primary DB. ClickHouse is query-only: no migrate
// path runs, and write/DDL callbacks fail closed.
func InitLogDBReadOnly() error {
	if os.Getenv("LOG_SQL_DSN") == "" {
		if DB == nil {
			return fmt.Errorf("primary database is not initialized")
		}
		LOG_DB = DB
		common.SetLogDatabaseType(common.MainDatabaseType())
		initCol()
		return nil
	}
	db, dbType, err := chooseDBReadOnly("LOG_SQL_DSN", true)
	if err != nil {
		return err
	}
	common.SetLogDatabaseType(dbType)
	initCol()
	if common.DebugEnabled {
		db = db.Debug()
	}
	if err := configureDBPool(db, dbType); err != nil {
		_ = closeDBQuietly(db)
		return err
	}
	if err := enforceReadOnlySession(db, dbType); err != nil {
		_ = closeDBQuietly(db)
		return fmt.Errorf("enforce log read-only session: %w", err)
	}
	if err := installReadOnlyWriteGuard(db); err != nil {
		_ = closeDBQuietly(db)
		return err
	}
	LOG_DB = db
	common.SysLog("log database opened read-only (no migrate/seed)")
	return nil
}

func chooseDBReadOnly(envName string, isLog bool) (*gorm.DB, common.DatabaseType, error) {
	dsn := os.Getenv(envName)
	if dsn != "" {
		if isClickHouseDSN(dsn) {
			if !isLog {
				return nil, "", fmt.Errorf("%s does not support ClickHouse; use SQLite, MySQL, or PostgreSQL for the primary database and LOG_SQL_DSN for ClickHouse logs", envName)
			}
			common.SysLog("using ClickHouse as log database (read-only maintenance)")
			db, err := gorm.Open(clickhouse.Open(normalizeClickHouseDSN(dsn)), maintenanceGormConfig(false))
			return db, common.DatabaseTypeClickHouse, err
		}
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			roDSN, err := forcePostgresReadOnlyDSN(dsn)
			if err != nil {
				return nil, "", err
			}
			common.SysLog("using PostgreSQL as database (read-only)")
			db, err := gorm.Open(postgres.New(postgres.Config{
				DSN:                  roDSN,
				PreferSimpleProtocol: true,
			}), maintenanceGormConfig(true))
			return db, common.DatabaseTypePostgreSQL, err
		}
		if strings.HasPrefix(dsn, "local") {
			common.SysLog("SQL_DSN is local, using SQLite as database (read-only)")
			db, err := gorm.Open(sqlite.Open(forceSQLiteReadOnlyPath(common.SQLitePath)), maintenanceGormConfig(true))
			return db, common.DatabaseTypeSQLite, err
		}
		// MySQL — session RO is applied after open; keep parseTime.
		common.SysLog("using MySQL as database (read-only)")
		mysqlDSN := dsn
		if !strings.Contains(mysqlDSN, "parseTime") {
			if strings.Contains(mysqlDSN, "?") {
				mysqlDSN += "&parseTime=true"
			} else {
				mysqlDSN += "?parseTime=true"
			}
		}
		db, err := gorm.Open(mysql.Open(mysqlDSN), maintenanceGormConfig(true))
		return db, common.DatabaseTypeMySQL, err
	}

	common.SysLog("SQL_DSN not set, using SQLite as database (read-only)")
	db, err := gorm.Open(sqlite.Open(forceSQLiteReadOnlyPath(common.SQLitePath)), maintenanceGormConfig(true))
	return db, common.DatabaseTypeSQLite, err
}

// configureDBPool sizes the maintenance handle. MySQL SET SESSION READ ONLY is
// connection-scoped; with MaxOpenConns potentially 1000, only the first pooled
// connection would be protected. Pin MySQL maintenance pools to a single
// connection and disable recycle so every query reuses the RO session.
func configureDBPool(db *gorm.DB, dbType common.DatabaseType) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	if dbType == common.DatabaseTypeMySQL {
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		// 0 disables recycle; a replaced connection would lack session RO flags.
		sqlDB.SetConnMaxLifetime(0)
		sqlDB.SetConnMaxIdleTime(0)
		return nil
	}
	sqlDB.SetMaxIdleConns(common.GetEnvOrDefault("SQL_MAX_IDLE_CONNS", 100))
	sqlDB.SetMaxOpenConns(common.GetEnvOrDefault("SQL_MAX_OPEN_CONNS", 1000))
	sqlDB.SetConnMaxLifetime(time.Second * time.Duration(common.GetEnvOrDefault("SQL_MAX_LIFETIME", 60)))
	return nil
}

func closeDBQuietly(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// forceSQLiteReadOnlyPath appends mode=ro while preserving existing query args.
// Exported-behavior helper is package-local; covered by dialect contract tests.
func forceSQLiteReadOnlyPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		path = common.SQLitePath
	}
	lower := strings.ToLower(path)
	if strings.Contains(lower, "mode=ro") {
		return path
	}
	if strings.Contains(path, "?") {
		return path + "&mode=ro"
	}
	return path + "?mode=ro"
}

func forcePostgresReadOnlyDSN(dsn string) (string, error) {
	parsed, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse postgres dsn: %w", err)
	}
	q := parsed.Query()
	q.Set("default_transaction_read_only", "on")
	parsed.RawQuery = q.Encode()
	return parsed.String(), nil
}

func mysqlReadOnlySessionStatements() []string {
	// Both forms: TRANSACTION READ ONLY is SQL-standard; transaction_read_only
	// is the session variable equivalent used by MySQL 5.7+/8.
	return []string{
		"SET SESSION TRANSACTION READ ONLY",
		"SET SESSION transaction_read_only=1",
	}
}

func postgresReadOnlySessionStatements() []string {
	return []string{
		"SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY",
		"SET default_transaction_read_only = on",
	}
}

func sqliteReadOnlySessionStatements() []string {
	return []string{
		"PRAGMA query_only = ON",
	}
}

func enforceReadOnlySession(db *gorm.DB, dbType common.DatabaseType) error {
	var stmts []string
	switch dbType {
	case common.DatabaseTypeSQLite:
		stmts = sqliteReadOnlySessionStatements()
	case common.DatabaseTypePostgreSQL:
		stmts = postgresReadOnlySessionStatements()
	case common.DatabaseTypeMySQL:
		stmts = mysqlReadOnlySessionStatements()
	case common.DatabaseTypeClickHouse:
		// ClickHouse has no portable session RO equivalent here. Maintenance
		// paths never call migrateLOGDB / DDL; write guards fail closed.
		return nil
	default:
		return fmt.Errorf("unsupported database type for read-only open: %s", dbType)
	}
	for _, stmt := range stmts {
		if err := db.Exec(stmt).Error; err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

func installReadOnlyWriteGuard(db *gorm.DB) error {
	reject := func(tx *gorm.DB) {
		_ = tx.AddError(fmt.Errorf("read-only database: write rejected"))
	}
	// Create/Update/Delete before the core operation. Dialect session RO also
	// blocks raw SQL/DDL; this guard fails closed for GORM model writes even if
	// a dialect lacks session RO (e.g. ClickHouse query-only maintenance).
	register := func(err error) error {
		if err == nil {
			return nil
		}
		if strings.Contains(err.Error(), "already registered") {
			return nil
		}
		return err
	}
	if err := register(db.Callback().Create().Before("gorm:create").Register(readOnlyWriteGuardName+":create", reject)); err != nil {
		return err
	}
	if err := register(db.Callback().Update().Before("gorm:update").Register(readOnlyWriteGuardName+":update", reject)); err != nil {
		return err
	}
	if err := register(db.Callback().Delete().Before("gorm:delete").Register(readOnlyWriteGuardName+":delete", reject)); err != nil {
		return err
	}
	return nil
}
