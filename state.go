package main

import (
	"strings"
	"sync"
	"time"
)

// SyncStats holds per-run change counts used by the dashboard and API.
type SyncStats struct {
	Added   int
	Updated int
	Deleted int
}

// RunChange pairs an action type with a human-readable message so the
// dashboard can render the correct icon and color per entry.
type RunChange struct {
	Action  string `json:"action"` // "added", "updated", "deleted"
	Message string `json:"message"`
}

// AppState is the live state of the scheduler, protected by stateMu.
type AppState struct {
	IsRunning      bool
	LastRun        *time.Time
	LastRunStatus  string
	LastRunChanges []RunChange
	LastRunStats   SyncStats
	NextRun        *time.Time
	SyncProgress   string // current activity shown while IsRunning == true
	operationID    int64
}

// CleanupState tracks the background cleanup worker, protected by cleanupMu.
type CleanupState struct {
	Running bool
	Done    bool
	Ok      *bool // nil = not finished, true = success, false = error
	Deleted int
	Scanned int
	Message string
}

// PreviewState tracks a dry-run sync, protected by previewMu.
type PreviewState struct {
	Running  bool
	Done     bool
	Result   *SyncResult
	Error    string
	Progress string
}

// OperationState tracks the one write/interrupt operation allowed at a time.
type OperationState struct {
	Active    bool
	ID        int64
	Kind      string
	Label     string
	StartedAt time.Time
}

var (
	appState AppState = AppState{LastRunStatus: "Never run"}
	stateMu  sync.RWMutex

	cleanupState CleanupState
	cleanupMu    sync.Mutex

	previewState PreviewState
	previewMu    sync.Mutex

	operationState  OperationState
	operationMu     sync.Mutex
	nextOperationID int64
)

// ---- App state helpers -------------------------------------------------------

func getAppState() AppState {
	stateMu.RLock()
	defer stateMu.RUnlock()
	s := appState
	return s
}

func setRunning(v bool) {
	stateMu.Lock()
	appState.IsRunning = v
	stateMu.Unlock()
}

func isRunning() bool {
	stateMu.RLock()
	defer stateMu.RUnlock()
	return appState.IsRunning
}

func getOperationState() OperationState {
	operationMu.Lock()
	defer operationMu.Unlock()
	return operationState
}

func tryBeginOperation(kind, label string) (OperationState, bool) {
	operationMu.Lock()
	defer operationMu.Unlock()
	// Every calendar write runs as a "sync" or "cleanup" operation.
	if syncHeld() && (kind == "sync" || kind == "cleanup") {
		return OperationState{Kind: "held"}, false
	}
	if operationState.Active {
		return operationState, false
	}
	nextOperationID++
	operationState = OperationState{
		Active:    true,
		ID:        nextOperationID,
		Kind:      kind,
		Label:     label,
		StartedAt: time.Now(),
	}
	return operationState, true
}

func finishOperation(id int64) {
	if id == 0 {
		return
	}
	operationMu.Lock()
	defer operationMu.Unlock()
	if operationState.Active && operationState.ID == id {
		operationState = OperationState{}
	}
}

func operationConflictMessage(op OperationState) string {
	if op.Kind == "held" {
		return syncHeldMessage
	}
	label := strings.TrimSpace(op.Label)
	if label == "" {
		label = "Another operation"
	}
	return label + " is already in progress. Try again once it finishes."
}

// tryStartRun atomically claims the running flag. Returns true if the caller
// successfully became the active sync; false if a sync was already in progress.
// Pairs with finishRun (which clears IsRunning) to prevent two syncs from
// starting from a check-then-set race.
func tryStartRun() bool {
	op, ok := tryBeginOperation("sync", "Sync")
	if !ok {
		return false
	}
	stateMu.Lock()
	defer stateMu.Unlock()
	if appState.IsRunning {
		finishOperation(op.ID)
		return false
	}
	appState.IsRunning = true
	appState.operationID = op.ID
	return true
}

func setNextRun(t time.Time) {
	stateMu.Lock()
	appState.NextRun = &t
	stateMu.Unlock()
}

func setSyncProgress(msg string) {
	stateMu.Lock()
	appState.SyncProgress = msg
	stateMu.Unlock()
}

func finishRun(runTime time.Time, status string, changes []RunChange, stats SyncStats) {
	stateMu.Lock()
	opID := appState.operationID
	appState.LastRun = &runTime
	appState.LastRunStatus = status
	appState.LastRunChanges = changes
	appState.LastRunStats = stats
	appState.IsRunning = false
	appState.SyncProgress = ""
	appState.operationID = 0
	stateMu.Unlock()
	finishOperation(opID)
}

// ---- Cleanup state helpers --------------------------------------------------

func getCleanupState() CleanupState {
	cleanupMu.Lock()
	defer cleanupMu.Unlock()
	return cleanupState
}

func setCleanupRunning() {
	cleanupMu.Lock()
	cleanupState = CleanupState{Running: true}
	cleanupMu.Unlock()
}

func updateCleanupProgress(scanned, deleted int) {
	cleanupMu.Lock()
	cleanupState.Scanned = scanned
	cleanupState.Deleted = deleted
	cleanupMu.Unlock()
}

// mergeCleanupIntoLastRun adds auto-cleanup deletions into the last sync run's
// dashboard stats and Last Run Changes list.
func mergeCleanupIntoLastRun(count int, messages []string) {
	stateMu.Lock()
	appState.LastRunStats.Deleted += count
	for _, m := range messages {
		appState.LastRunChanges = append(appState.LastRunChanges, RunChange{Action: "deleted", Message: m})
	}
	stateMu.Unlock()
}

// ---- Preview state helpers --------------------------------------------------

func getPreviewState() PreviewState {
	previewMu.Lock()
	defer previewMu.Unlock()
	return previewState
}

func setPreviewRunning() {
	previewMu.Lock()
	previewState = PreviewState{Running: true}
	previewMu.Unlock()
}

func setPreviewProgress(msg string) {
	previewMu.Lock()
	previewState.Progress = msg
	previewMu.Unlock()
}

func finishPreview(result *SyncResult, errMsg string) {
	previewMu.Lock()
	previewState.Running = false
	previewState.Done = true
	previewState.Result = result
	previewState.Error = errMsg
	previewMu.Unlock()
}

func finishCleanup(ok bool, scanned, deleted int, message string) {
	cleanupMu.Lock()
	cleanupState.Running = false
	cleanupState.Done = true
	cleanupState.Ok = &ok
	cleanupState.Scanned = scanned
	cleanupState.Deleted = deleted
	cleanupState.Message = message
	cleanupMu.Unlock()
}
