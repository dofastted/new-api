package model

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	PricingUsageFenceSingletonID int64 = 1

	PricingUsageFenceStatusInactive = "inactive"
	PricingUsageFenceStatusActive   = "active"

	PricingUsageFenceDefaultTTLSeconds int64 = 15 * 60
)

var (
	// ErrPricingUsageMaintenance is intentionally free of owner, token, DSN, and
	// SQL details so relay errors can be returned without exposing maintenance
	// credentials or topology.
	ErrPricingUsageMaintenance = errors.New("pricing usage maintenance in progress")
	ErrPricingUsageFenceHeld   = errors.New("pricing usage fence is active")
	ErrPricingUsageFenceToken  = errors.New("pricing usage fence token mismatch")
)

// PricingMaintenanceError is the typed, redacted writer rejection returned
// before a quota, settlement, or same-primary LOG mutation.
type PricingMaintenanceError struct {
	Operation string
}

func (e *PricingMaintenanceError) Error() string {
	if e == nil || strings.TrimSpace(e.Operation) == "" {
		return ErrPricingUsageMaintenance.Error()
	}
	return fmt.Sprintf("%s: %s", ErrPricingUsageMaintenance, strings.TrimSpace(e.Operation))
}

func (e *PricingMaintenanceError) Unwrap() error { return ErrPricingUsageMaintenance }

// PricingUsageFence is an apply-only singleton. Writers lock/check this row in
// the same primary transaction as their mutation. Apply commits Active first,
// samples usage after all earlier writers drain, and keeps the token until the
// primary commit and publication outcome are durable.
type PricingUsageFence struct {
	ID         int64  `json:"id" gorm:"primary_key"`
	Token      string `json:"-" gorm:"type:varchar(128);index"`
	Owner      string `json:"owner" gorm:"type:varchar(128);index"`
	Status     string `json:"status" gorm:"type:varchar(32);index"`
	AcquiredAt int64  `json:"acquired_at" gorm:"bigint;index"`
	ExpiresAt  int64  `json:"expires_at" gorm:"bigint;index"`
	Revision   int64  `json:"revision" gorm:"bigint;index"`
	CreatedAt  int64  `json:"created_at" gorm:"bigint;index"`
	UpdatedAt  int64  `json:"updated_at" gorm:"bigint;index"`
}

func (PricingUsageFence) TableName() string { return "pricing_usage_fences" }

func newInactivePricingUsageFence(now int64) PricingUsageFence {
	return PricingUsageFence{
		ID:        PricingUsageFenceSingletonID,
		Status:    PricingUsageFenceStatusInactive,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func ensurePricingUsageFenceRowTx(tx *gorm.DB) (*PricingUsageFence, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction is required")
	}
	var row PricingUsageFence
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, PricingUsageFenceSingletonID).Error
	if err == nil {
		return &row, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	row = newInactivePricingUsageFence(common.GetTimestamp())
	if err := tx.Create(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// PricingUsageFenceSchemaExists permits pre-E3 servers to keep running without
// the apply-only table. Once the table exists, all checks fail closed on SQL
// errors instead of silently treating them as an old deployment.
func PricingUsageFenceSchemaExists(db *gorm.DB) bool {
	return db != nil && db.Migrator().HasTable(&PricingUsageFence{})
}

// CheckPricingUsageFenceTx locks and checks the singleton. The caller must use
// the same tx for the subsequent mutation.
func CheckPricingUsageFenceTx(tx *gorm.DB, operation string) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	if !tx.Migrator().HasTable(&PricingUsageFence{}) {
		return nil
	}
	row, err := ensurePricingUsageFenceRowTx(tx)
	if err != nil {
		return err
	}
	now := common.GetTimestamp()
	if row.Status == PricingUsageFenceStatusActive && row.ExpiresAt >= now && strings.TrimSpace(row.Token) != "" {
		return &PricingMaintenanceError{Operation: operation}
	}
	return nil
}

// RunPricingUsageMutation is the central transaction entry used by quota,
// settlement, and same-primary LOG writers.
func RunPricingUsageMutation(db *gorm.DB, operation string, mutate func(*gorm.DB) error) error {
	if db == nil {
		return fmt.Errorf("database is not initialized")
	}
	if mutate == nil {
		return fmt.Errorf("pricing usage mutation is required")
	}
	// Pre-E3 compatibility: do not create schema or open a write transaction.
	if !PricingUsageFenceSchemaExists(db) {
		return mutate(db)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := CheckPricingUsageFenceTx(tx, operation); err != nil {
			return err
		}
		return mutate(tx)
	})
}

// AcquirePricingUsageFence waits for a writer already holding the singleton row,
// then commits Active. Expired rows are crash-recoverable and may be replaced.
func AcquirePricingUsageFence(owner string, revision, ttlSeconds int64) (*PricingUsageFence, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, fmt.Errorf("pricing usage fence owner is required")
	}
	if revision < 0 {
		return nil, fmt.Errorf("pricing usage fence revision must be non-negative")
	}
	if ttlSeconds <= 0 {
		ttlSeconds = PricingUsageFenceDefaultTTLSeconds
	}
	if DB == nil || !PricingUsageFenceSchemaExists(DB) {
		return nil, fmt.Errorf("pricing usage fence schema is unavailable")
	}
	token, err := common.GenerateRandomCharsKey(32)
	if err != nil {
		return nil, err
	}
	now := common.GetTimestamp()
	var out PricingUsageFence
	err = DB.Transaction(func(tx *gorm.DB) error {
		row, err := ensurePricingUsageFenceRowTx(tx)
		if err != nil {
			return err
		}
		if row.Status == PricingUsageFenceStatusActive && row.ExpiresAt >= now && strings.TrimSpace(row.Token) != "" {
			return ErrPricingUsageFenceHeld
		}
		row.Token = token
		row.Owner = owner
		row.Status = PricingUsageFenceStatusActive
		row.AcquiredAt = now
		row.ExpiresAt = now + ttlSeconds
		row.Revision = revision
		row.UpdatedAt = now
		if err := tx.Save(row).Error; err != nil {
			return err
		}
		out = *row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// RenewPricingUsageFence extends only the currently active matching token.
func RenewPricingUsageFence(owner, token string, ttlSeconds int64) (*PricingUsageFence, error) {
	owner = strings.TrimSpace(owner)
	token = strings.TrimSpace(token)
	if owner == "" || token == "" {
		return nil, ErrPricingUsageFenceToken
	}
	if ttlSeconds <= 0 {
		ttlSeconds = PricingUsageFenceDefaultTTLSeconds
	}
	now := common.GetTimestamp()
	var out PricingUsageFence
	err := DB.Transaction(func(tx *gorm.DB) error {
		row, err := ensurePricingUsageFenceRowTx(tx)
		if err != nil {
			return err
		}
		if row.Status != PricingUsageFenceStatusActive || row.Owner != owner || row.Token != token || row.ExpiresAt < now {
			return ErrPricingUsageFenceToken
		}
		row.ExpiresAt = now + ttlSeconds
		row.UpdatedAt = now
		if err := tx.Save(row).Error; err != nil {
			return err
		}
		out = *row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ValidatePricingUsageFenceTx locks the singleton and proves apply still owns
// an unexpired token before primary mutations begin.
func ValidatePricingUsageFenceTx(tx *gorm.DB, owner, token string, revision int64) error {
	if tx == nil {
		return fmt.Errorf("transaction is required")
	}
	row, err := ensurePricingUsageFenceRowTx(tx)
	if err != nil {
		return err
	}
	if row.Status != PricingUsageFenceStatusActive || row.Owner != strings.TrimSpace(owner) ||
		row.Token != strings.TrimSpace(token) || row.Revision != revision || row.ExpiresAt < common.GetTimestamp() {
		return ErrPricingUsageFenceToken
	}
	return nil
}

// ReleasePricingUsageFence is token-safe: an expired/taken-over operation can
// never clear a newer owner's active fence.
func ReleasePricingUsageFence(owner, token string) error {
	owner = strings.TrimSpace(owner)
	token = strings.TrimSpace(token)
	if owner == "" || token == "" {
		return ErrPricingUsageFenceToken
	}
	if DB == nil || !PricingUsageFenceSchemaExists(DB) {
		return ErrPricingUsageFenceToken
	}
	now := common.GetTimestamp()
	result := DB.Model(&PricingUsageFence{}).
		Where("id = ? AND owner = ? AND token = ? AND status = ?", PricingUsageFenceSingletonID, owner, token, PricingUsageFenceStatusActive).
		Updates(map[string]any{
			"token":       "",
			"owner":       "",
			"status":      PricingUsageFenceStatusInactive,
			"acquired_at": 0,
			"expires_at":  0,
			"updated_at":  now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrPricingUsageFenceToken
	}
	return nil
}

// ReadPricingUsageFenceTx reads fence identity inside a caller-owned consistent
// snapshot. It does not expose the raw token.
func ReadPricingUsageFenceTx(tx *gorm.DB) (*PricingUsageFence, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction is required")
	}
	if !tx.Migrator().HasTable(&PricingUsageFence{}) {
		return nil, nil
	}
	var row PricingUsageFence
	if err := tx.First(&row, PricingUsageFenceSingletonID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func PricingUsageFenceTokenHash(token string) string {
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return fmt.Sprintf("%x", sum[:])
}

// SamePrimaryLogDatabase reports an actual shared sql.DB pool. Equal dialects or
// similar DSNs are deliberately insufficient and are never described as one
// transaction boundary.
func SamePrimaryLogDatabase() bool {
	if DB == nil || LOG_DB == nil {
		return false
	}
	primary, err := DB.DB()
	if err != nil {
		return false
	}
	logs, err := LOG_DB.DB()
	if err != nil {
		return false
	}
	return primary == logs
}
