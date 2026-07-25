package service

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/model"
)

// CatalogSyncTaskPayload is the system-task payload for catalog_sync.
// RunID + RequestHash make async retries idempotent.
type CatalogSyncTaskPayload struct {
	RunID       string `json:"run_id"`
	RequestHash string `json:"request_hash"`
	Mode        string `json:"mode"`
	Trigger     string `json:"trigger,omitempty"`
	RequestedBy string `json:"requested_by,omitempty"`
	Calibrate   bool   `json:"calibrate,omitempty"`
}

// CatalogSyncEnqueueResult is returned by EnqueueCatalogSync.
type CatalogSyncEnqueueResult struct {
	Task    *model.SystemTask  `json:"task"`
	Run     *model.CatalogSyncRun `json:"run"`
	Created bool               `json:"created"`
	Resumed bool               `json:"resumed"`
}

var (
	ErrCatalogSyncInvalidMode        = errors.New("unsupported catalog sync mode for write enqueue")
	ErrCatalogSyncRunRequestMismatch = errors.New("catalog sync run_id already exists with a different request")
	ErrCatalogSyncAsyncRequired      = errors.New("catalog sync writes must enqueue; async=false is not allowed")
)

// isCatalogSyncRunTerminal reports statuses that must never refetch or create a
// new snapshot. committed_publish_pending is included: only publish/reconcile
// resume is allowed, and that path is not implemented yet so we fail closed.
func isCatalogSyncRunTerminal(status string) bool {
	switch strings.TrimSpace(strings.ToLower(status)) {
	case model.CatalogSyncRunStatusSucceeded,
		model.CatalogSyncRunStatusFailed,
		model.CatalogSyncRunStatusSuperseded,
		model.CatalogSyncRunStatusCommittedPublishPending:
		return true
	default:
		return false
	}
}

// NormalizeCatalogWriteMode validates modes allowed for non-preview writes.
// Target write mode is full only; metadata-only/pricing-only are rejected before enqueue.
func NormalizeCatalogWriteMode(mode string) (string, error) {
	mode = strings.TrimSpace(strings.ToLower(mode))
	switch mode {
	case "", CatalogSyncModeFull:
		return CatalogSyncModeFull, nil
	case CatalogSyncModeMetadataOnly, CatalogSyncModePricingOnly, CatalogSyncModeDryRun:
		return "", fmt.Errorf("%w: %s", ErrCatalogSyncInvalidMode, mode)
	default:
		return "", fmt.Errorf("%w: %s", ErrCatalogSyncInvalidMode, mode)
	}
}

// CatalogSyncRequestHash is stable for identical write requests.
// Coalesce only reuses tasks with the same hash; mode differences never coalesce.
// Calibrate is ignored (collapsed into full activation).
func CatalogSyncRequestHash(mode string, _ bool) string {
	mode = strings.TrimSpace(strings.ToLower(mode))
	if mode == "" || mode == CatalogSyncModePricingOnly || mode == CatalogSyncModeMetadataOnly {
		mode = CatalogSyncModeFull
	}
	raw := fmt.Sprintf("mode=%s", mode)
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%x", sum)
}

// EnqueueCatalogSync creates or resumes an idempotent catalog_sync task+run.
func EnqueueCatalogSync(req CatalogSyncRequest) (*CatalogSyncEnqueueResult, error) {
	mode, err := NormalizeCatalogWriteMode(req.Mode)
	if err != nil {
		return nil, err
	}
	req.Mode = mode
	if strings.TrimSpace(req.Trigger) == "" {
		req.Trigger = "unspecified"
	}
	if strings.TrimSpace(req.RequestedBy) == "" {
		req.RequestedBy = "system"
	}
	if strings.TrimSpace(req.RunID) == "" {
		req.RunID = model.NewCatalogRunID()
	}
	reqHash := CatalogSyncRequestHash(req.Mode, req.Calibrate)

	// Same run_id: resume if request matches, reject on mismatch.
	existingRun, err := model.GetCatalogSyncRunByRunID(req.RunID)
	if err != nil {
		return nil, err
	}
	if existingRun != nil {
		if existingRun.RequestHash != reqHash {
			return nil, ErrCatalogSyncRunRequestMismatch
		}
		task, taskErr := findCatalogSyncTaskForRun(existingRun)
		if taskErr != nil {
			return nil, taskErr
		}
		// Terminal/committed runs never re-enqueue or refetch, even when the
		// system task row is missing. Publish/reconcile-only resume is not
		// implemented yet, so return the durable terminal state fail-closed.
		if isCatalogSyncRunTerminal(existingRun.Status) {
			return &CatalogSyncEnqueueResult{
				Task:    task,
				Run:     existingRun,
				Created: false,
				Resumed: false,
			}, nil
		}
		if task != nil {
			return &CatalogSyncEnqueueResult{Task: task, Run: existingRun, Created: false, Resumed: true}, nil
		}
		// Non-terminal run with missing task: recreate task bound to same run.
	}

	// Coalesce only identical request hashes among active catalog_sync tasks.
	activeTask, err := model.GetActiveSystemTask(model.SystemTaskTypeCatalogSync)
	if err != nil {
		return nil, err
	}
	if activeTask != nil {
		activePayload := CatalogSyncTaskPayload{}
		if decodeErr := activeTask.DecodePayload(&activePayload); decodeErr == nil && activePayload.RequestHash == reqHash {
			run, runErr := model.GetCatalogSyncRunByRunID(activePayload.RunID)
			if runErr != nil {
				return nil, runErr
			}
			if run == nil {
				run = existingRun
			}
			return &CatalogSyncEnqueueResult{Task: activeTask, Run: run, Created: false, Resumed: true}, nil
		}
		// Different request hash: cannot silently reuse active task.
		return nil, fmt.Errorf("catalog sync already running with a different request hash")
	}

	payload := CatalogSyncTaskPayload{
		RunID:       req.RunID,
		RequestHash: reqHash,
		Mode:        req.Mode,
		Trigger:     req.Trigger,
		RequestedBy: req.RequestedBy,
		Calibrate:   req.Calibrate,
	}
	run := &model.CatalogSyncRun{
		RunID:       req.RunID,
		RequestHash: reqHash,
		Mode:        req.Mode,
		Trigger:     req.Trigger,
		RequestedBy: req.RequestedBy,
		Status:      model.CatalogSyncRunStatusPending,
	}
	if err := model.UpsertCatalogSyncRun(run); err != nil {
		return nil, err
	}
	task, err := model.CreateSystemTask(model.SystemTaskTypeCatalogSync, payload, nil)
	if err != nil {
		// Race: another node created active task.
		activeTask, activeErr := model.GetActiveSystemTask(model.SystemTaskTypeCatalogSync)
		if activeErr == nil && activeTask != nil {
			activePayload := CatalogSyncTaskPayload{}
			if decodeErr := activeTask.DecodePayload(&activePayload); decodeErr == nil && activePayload.RequestHash == reqHash {
				return &CatalogSyncEnqueueResult{Task: activeTask, Run: run, Created: false, Resumed: true}, nil
			}
		}
		return nil, err
	}
	notifySystemTaskRunner()
	return &CatalogSyncEnqueueResult{Task: task, Run: run, Created: true, Resumed: false}, nil
}

func findCatalogSyncTaskForRun(run *model.CatalogSyncRun) (*model.SystemTask, error) {
	if run == nil {
		return nil, nil
	}
	// Prefer active task of catalog_sync type with matching run id.
	active, err := model.GetActiveSystemTask(model.SystemTaskTypeCatalogSync)
	if err != nil {
		return nil, err
	}
	if active != nil {
		payload := CatalogSyncTaskPayload{}
		if err := active.DecodePayload(&payload); err == nil && payload.RunID == run.RunID {
			return active, nil
		}
	}
	// Fall back to latest catalog_sync task with this run id in payload.
	latest, err := model.GetLatestSystemTask(model.SystemTaskTypeCatalogSync)
	if err != nil {
		return nil, err
	}
	if latest == nil {
		return nil, nil
	}
	payload := CatalogSyncTaskPayload{}
	if err := latest.DecodePayload(&payload); err == nil && payload.RunID == run.RunID {
		return latest, nil
	}
	return nil, nil
}

// DrainLegacyOfficialPricingSyncTasks fails any still-active legacy task rows so
// only catalog_sync remains writable. History stays readable.
func DrainLegacyOfficialPricingSyncTasks() error {
	active, err := model.GetActiveSystemTask(model.SystemTaskTypeOfficialPricingSync)
	if err != nil {
		return err
	}
	if active == nil {
		return nil
	}
	msg := "legacy official_pricing_sync drained; use catalog_sync"
	if active.Status == model.SystemTaskStatusRunning {
		// Best-effort finish; if lock lost, leave for next drain.
		_ = model.FinishSystemTask(active.TaskID, active.LockedBy, model.SystemTaskStatusFailed, nil, msg)
		return nil
	}
	// Pending active key: clear by finishing with empty runner if Claim not held.
	return model.ForceFailSystemTask(active.TaskID, msg)
}
