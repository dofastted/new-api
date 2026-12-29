package model

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// CheckSchemaCompatibility is a read-only preflight for blue-green startup.
// It deliberately checks the schema that the current binary expects instead
// of invoking AutoMigrate, so an incompatible release cannot alter a live
// database while the old color is serving traffic.
func CheckSchemaCompatibility() error {
	if DB == nil {
		return fmt.Errorf("primary database is not initialized")
	}
	if err := checkSchemaModels(DB, append(primaryMigrationModels(), CatalogFoundationModels()...)); err != nil {
		return fmt.Errorf("primary database schema is incompatible: %w", err)
	}
	if LOG_DB != nil && LOG_DB != DB {
		if err := checkSchemaModels(LOG_DB, []any{&Log{}}); err != nil {
			return fmt.Errorf("log database schema is incompatible: %w", err)
		}
	}
	return nil
}

func checkSchemaModels(db *gorm.DB, models []any) error {
	for _, model := range models {
		statement := &gorm.Statement{DB: db}
		if err := statement.Parse(model); err != nil {
			return fmt.Errorf("parse %T: %w", model, err)
		}
		if !db.Migrator().HasTable(model) {
			return fmt.Errorf("missing table %q for %T", statement.Schema.Table, model)
		}
		columns, err := db.Migrator().ColumnTypes(model)
		if err != nil {
			return fmt.Errorf("inspect table %q: %w", statement.Schema.Table, err)
		}
		columnByName := make(map[string]gorm.ColumnType, len(columns))
		for _, column := range columns {
			columnByName[strings.ToLower(column.Name())] = column
		}
		for _, field := range statement.Schema.Fields {
			if field.DBName == "" || field.IgnoreMigration {
				continue
			}
			column, ok := columnByName[strings.ToLower(field.DBName)]
			if !ok {
				return fmt.Errorf("table %q is missing column %q required by %T", statement.Schema.Table, field.DBName, model)
			}
			if !schemaColumnTypeCompatible(field, column.DatabaseTypeName()) {
				return fmt.Errorf("table %q column %q has incompatible type %q for expected %s", statement.Schema.Table, field.DBName, column.DatabaseTypeName(), field.DataType)
			}
			if nullable, known := column.Nullable(); known && nullable != !field.NotNull && !(field.PrimaryKey && !nullable) {
				return fmt.Errorf("table %q column %q has incompatible nullability", statement.Schema.Table, field.DBName)
			}
		}
		if statement.Schema.Table == "quota_data" && !db.Migrator().HasIndex(model, quotaDataBucketIndexName) {
			return fmt.Errorf("table %q is missing unique index %q required for concurrent dashboard writes", statement.Schema.Table, quotaDataBucketIndexName)
		}
	}
	return nil
}

func schemaColumnTypeCompatible(field *schema.Field, actual string) bool {
	actual = strings.ToLower(strings.TrimSpace(actual))
	if actual == "" {
		return false
	}
	if field.Schema.Table == "tokens" && field.DBName == "model_limits" && !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return strings.Contains(actual, "text")
	}
	if field.Schema.Table == "subscription_plans" && field.DBName == "price_amount" && !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return strings.Contains(actual, "decimal") || strings.Contains(actual, "numeric")
	}
	if expected, ok := field.TagSettings["TYPE"]; ok && strings.TrimSpace(expected) != "" {
		expected = strings.ToLower(expected)
		if strings.Contains(expected, "text") {
			return strings.Contains(actual, "char") || strings.Contains(actual, "text") || strings.Contains(actual, "clob") || strings.Contains(actual, "json") || strings.Contains(actual, "enum") || strings.Contains(actual, "uuid") || strings.Contains(actual, "user-defined")
		}
		if strings.Contains(expected, "json") {
			return strings.Contains(actual, "json") || strings.Contains(actual, "text") || strings.Contains(actual, "char") || strings.Contains(actual, "blob")
		}
	}

	switch string(field.DataType) {
	case "string":
		return strings.Contains(actual, "char") || strings.Contains(actual, "text") || strings.Contains(actual, "clob") || strings.Contains(actual, "json") || strings.Contains(actual, "enum") || strings.Contains(actual, "uuid") || strings.Contains(actual, "xml") || strings.Contains(actual, "user-defined")
	case "int", "uint":
		return strings.Contains(actual, "int") || strings.Contains(actual, "serial") || strings.Contains(actual, "decimal") || strings.Contains(actual, "numeric") || strings.Contains(actual, "number")
	case "float":
		return strings.Contains(actual, "real") || strings.Contains(actual, "float") || strings.Contains(actual, "double") || strings.Contains(actual, "decimal") || strings.Contains(actual, "numeric") || strings.Contains(actual, "number")
	case "bool":
		return strings.Contains(actual, "bool") || strings.Contains(actual, "tinyint") || strings.Contains(actual, "smallint") || strings.Contains(actual, "int")
	case "time":
		return strings.Contains(actual, "date") || strings.Contains(actual, "time") || strings.Contains(actual, "int") || strings.Contains(actual, "text")
	case "bytes":
		return strings.Contains(actual, "blob") || strings.Contains(actual, "binary") || strings.Contains(actual, "bytea") || strings.Contains(actual, "varbinary")
	default:
		return true
	}
}
