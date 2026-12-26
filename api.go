package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/api/calendar/v3"
)

// jsonOK writes a JSON response with Content-Type set.
func jsonOK(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func jsonStatus(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	jsonStatus(w, status, map[string]interface{}{"ok": false, "message": msg})
}

// ---- /health ----------------------------------------------------------------

func apiHealth(w http.ResponseWriter, r *http.Request) {
	cfg, err := loadConfig()
	if err != nil || !cfg.PublicHealthFeed {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		jsonError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	body := map[string]interface{}{
		"ok":      true,
		"version": appVersion,
	}
	if envEnabled(healthStatusEnv) {
		o := loadSyncOutcome()
		body["sync_held"] = syncHeld()
		body["last_sync_failed"] = o.Failed
		body["last_sync_ok"] = nil
		if o.LastOK != nil {
			body["last_sync_ok"] = o.LastOK.Format(time.RFC3339)
		}
	}
	jsonOK(w, body)
}

func apiHealthFeed(w http.ResponseWriter, r *http.Request) {
	cfg, err := loadConfig()
	if err != nil || !cfg.DetailedHealthFeed || !validHealthFeedToken(r, cfg.HealthFeedToken) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		jsonError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	jsonOK(w, map[string]interface{}{
		"ok":      true,
		"version": appVersion,
		"history": detailedHealthHistory(loadHistory()),
	})
}

func validHealthFeedToken(r *http.Request, expected string) bool {
	token := r.Header.Get("X-Calendarr-Feed-Token")
	if token == "" {
		token = r.URL.Query().Get("token")
	}
	return expected != "" && subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

func detailedHealthHistory(entries []HistoryEntry) []HistoryEntry {
	const limit = 10
	filtered := make([]HistoryEntry, 0, limit)
	for i := len(entries) - 1; i >= 0 && len(filtered) < limit; i-- {
		switch entries[i].Action {
		case "added", "updated", "deleted":
			filtered = append(filtered, entries[i])
		}
	}
	return filtered
}

// ---- /api/status ------------------------------------------------------------

// instanceID changes at every start, so a page can tell that a restart is done.
var instanceID = strconv.FormatInt(time.Now().UnixNano(), 36)

func apiStatus(w http.ResponseWriter, r *http.Request) {
	s := getAppState()
	var lastRun, nextRun interface{}
	if s.LastRun != nil {
		lastRun = s.LastRun.Format(time.RFC3339)
	}
	if s.NextRun != nil {
		nextRun = s.NextRun.Format(time.RFC3339)
	}
	changes := s.LastRunChanges
	if changes == nil {
		changes = []RunChange{}
	}
	jsonOK(w, map[string]interface{}{
		"is_running":         s.IsRunning,
		"last_run":           lastRun,
		"last_run_status":    s.LastRunStatus,
		"last_run_dot_class": statusDotClass(s.LastRunStatus),
		"last_run_stats":     map[string]int{"added": s.LastRunStats.Added, "updated": s.LastRunStats.Updated, "deleted": s.LastRunStats.Deleted},
		"last_run_changes":   changes,
		"next_run":           nextRun,
		"sync_progress":      s.SyncProgress,
		"instance":           instanceID,
	})
}

type sourceHealthItem struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Enabled bool   `json:"enabled"`
}

func apiSourceHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		jsonError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cfg, _ := loadConfig()
	jsonOK(w, map[string]interface{}{"sources": sourceHealthItems(cfg)})
}

func sourceHealthItems(cfg Config) []sourceHealthItem {
	targets := calendarTargets(cfg)
	return []sourceHealthItem{
		configSourceHealth("Radarr", cfg.UseRadarr, cfg.RadarrURL != "" && cfg.RadarrAPIKey != "", "Configured", "Missing URL or API key."),
		configSourceHealth("Sonarr", cfg.UseSonarr, cfg.SonarrURL != "" && cfg.SonarrAPIKey != "", "Configured", "Missing URL or API key."),
		configSourceHealth("Steam", cfg.UseSteam, strings.TrimSpace(cfg.SteamID) != "", "Configured", "Missing Steam ID."),
		configSourceHealth("Google Calendar", true, cfg.GoogleRefreshToken != "" && len(targets) > 0, fmt.Sprintf("Connected to %d calendar target(s).", len(targets)), "Not connected."),
		configSourceHealth("Pushover", cfg.UsePushover, cfg.PushoverToken != "" && cfg.PushoverUser != "", "Configured", "Missing app token or user key."),
	}
}

func configSourceHealth(name string, enabled, configured bool, okMessage, warningMessage string) sourceHealthItem {
	if !enabled {
		return sourceHealthItem{Name: name, Status: "disabled", Message: "Disabled", Enabled: false}
	}
	if !configured {
		return sourceHealthItem{Name: name, Status: "warning", Message: warningMessage, Enabled: true}
	}
	return sourceHealthItem{Name: name, Status: "ok", Message: okMessage, Enabled: true}
}

// ---- /api/preview -----------------------------------------------------------

func apiPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	s := getPreviewState()
	if s.Running {
		jsonError(w, http.StatusConflict, "Preview already in progress.")
		return
	}
	if op := getOperationState(); op.Active {
		jsonError(w, http.StatusConflict, operationConflictMessage(op))
		return
	}
	cfg, _ := loadConfig()
	setPreviewRunning()
	safeGo(func() {
		defer finishPreviewOnPanic()
		var buf strings.Builder
		result, err := runSync(cfg, &buf, true)
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
		}
		if cfg.AutoCleanupPast && errMsg == "" {
			// A past event of an ignored show is on both lists.
			listed := make(map[string]bool, len(result.Deleted))
			for _, msg := range result.Deleted {
				listed[msg] = true
			}
			for _, msg := range simulateCleanup(cfg) {
				if !listed[msg] {
					result.Deleted = append(result.Deleted, msg)
				}
			}
		}
		finishPreview(&result, errMsg)
	})
	jsonOK(w, map[string]interface{}{"ok": true, "started": true})
}

func apiPreviewStatus(w http.ResponseWriter, r *http.Request) {
	s := getPreviewState()
	resp := map[string]interface{}{
		"running":  s.Running,
		"done":     s.Done,
		"progress": s.Progress,
		"error":    s.Error,
	}
	if s.Done && s.Result != nil {
		resp["added"] = s.Result.Added
		resp["updated"] = s.Result.Updated
		resp["deleted"] = s.Result.Deleted
	}
	jsonOK(w, resp)
}

// ---- /api/auth/google -------------------------------------------------------

func apiGoogleStatus(w http.ResponseWriter, r *http.Request) {
	cfg, _ := loadConfig()
	jsonOK(w, map[string]interface{}{
		"connected": cfg.GoogleRefreshToken != "",
	})
}

func apiGoogleDisconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	if err := mutateConfig(func(c *Config) error {
		c.GoogleRefreshToken = ""
		return nil
	}); err != nil {
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	logEvent("[UI] Google Calendar disconnected")
	jsonOK(w, map[string]interface{}{"ok": true})
}

// ---- /api/auth/password -----------------------------------------------------

func apiSetPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			return
		}
		jsonError(w, http.StatusBadRequest, "Malformed JSON payload.")
		return
	}
	if len(body.NewPassword) < minPasswordLen {
		jsonError(w, http.StatusBadRequest, fmt.Sprintf("Password must be at least %d characters.", minPasswordLen))
		return
	}
	if len(body.NewPassword) > maxPasswordLen {
		jsonError(w, http.StatusBadRequest, fmt.Sprintf("Password must be no more than %d characters.", maxPasswordLen))
		return
	}
	hash, err := hashPassword(body.NewPassword)
	if err != nil {
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var unauthorized, remember bool
	err = mutateConfig(func(c *Config) error {
		if s, ok := currentSession(r, c.WebUIPasswordHash); ok {
			remember = s.Remember
		}
		if c.WebUIPasswordHash != "" && !checkPassword(c.WebUIPasswordHash, body.OldPassword) {
			unauthorized = true
			return fmt.Errorf("Current password is incorrect.")
		}
		c.WebUIPasswordHash = hash
		return nil
	})
	if err != nil {
		if unauthorized {
			jsonError(w, http.StatusUnauthorized, "Current password is incorrect.")
			return
		}
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	logEvent("[Auth] Web UI password changed")
	clearSessions()
	createSession(w, hash, remember)
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Password updated."})
}

func apiClearPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		OldPassword string `json:"old_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			return
		}
		jsonError(w, http.StatusBadRequest, "Malformed JSON payload.")
		return
	}
	var unauthorized, alreadyClear, lanBlocked bool
	err := mutateConfig(func(c *Config) error {
		if c.WebUIPasswordHash == "" {
			alreadyClear = true
			return fmt.Errorf("no password set")
		}
		if !checkPassword(c.WebUIPasswordHash, body.OldPassword) {
			unauthorized = true
			return fmt.Errorf("Current password is incorrect.")
		}
		if c.WebBindAddress == "0.0.0.0" {
			lanBlocked = true
			return fmt.Errorf("Cannot remove the password while LAN access is enabled. Switch to Local only and restart Calendarr first.")
		}
		if openToNetwork(*c) {
			lanBlocked = true
			return fmt.Errorf("Restart Calendarr first. Until then this page is still open to your network, so it needs the password.")
		}
		c.WebUIPasswordHash = ""
		return nil
	})
	if err != nil {
		if alreadyClear {
			jsonOK(w, map[string]interface{}{"ok": true})
			return
		}
		if unauthorized {
			jsonError(w, http.StatusUnauthorized, "Current password is incorrect.")
			return
		}
		if lanBlocked {
			jsonError(w, http.StatusBadRequest, err.Error())
			return
		}
		jsonError(w, http.StatusInternalServerError, err.Error())
		return
	}
	logEvent("[Auth] Web UI password removed")
	clearSessions()
	destroySession(r, w)
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Password removed."})
}

// ---- /api/run ---------------------------------------------------------------

func apiRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	if !runSyncJob() {
		if syncHeld() {
			jsonError(w, http.StatusConflict, syncHeldMessage)
			return
		}
		if op := getOperationState(); op.Active {
			jsonError(w, http.StatusConflict, operationConflictMessage(op))
			return
		}
		jsonError(w, http.StatusConflict, "Already running")
		return
	}
	logEvent("[UI] Manual sync triggered")
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Sync started"})
}

// ---- /api/cleanup -----------------------------------------------------------

func apiCleanup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err.Error() != "EOF" {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			return
		}
		// Decoding errors here are non-fatal — Mode falls back to "past".
	}
	if body.Mode == "" {
		body.Mode = "past"
	}
	if body.Mode != "past" && body.Mode != "future" && body.Mode != "all" {
		body.Mode = "past"
	}

	cs := getCleanupState()
	if cs.Running {
		jsonError(w, http.StatusConflict, "Cleanup already in progress.")
		return
	}
	op, ok := tryBeginOperation("cleanup", "Cleanup")
	if !ok {
		jsonError(w, http.StatusConflict, operationConflictMessage(op))
		return
	}
	setCleanupRunning()
	cfg, _ := loadConfig()
	safeGo(func() {
		defer finishOperation(op.ID)
		defer finishCleanupOnPanic()
		_, _ = runCleanup(cfg, body.Mode)
	})
	jsonOK(w, map[string]interface{}{"ok": true, "started": true})
}

func apiCleanupTarget(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		CalendarID string   `json:"calendar_id"`
		Mode       string   `json:"mode"`
		Sources    []string `json:"sources"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			return
		}
		adminLog("Target cleanup rejected", err.Error())
		jsonError(w, http.StatusBadRequest, "Malformed JSON payload.")
		return
	}

	cs := getCleanupState()
	if cs.Running {
		jsonError(w, http.StatusConflict, "Cleanup already in progress.")
		return
	}
	op, ok := tryBeginOperation("cleanup", "Target cleanup")
	if !ok {
		jsonError(w, http.StatusConflict, operationConflictMessage(op))
		return
	}
	setCleanupRunning()
	cfg, _ := loadConfig()
	calendarID := body.CalendarID
	sources := body.Sources
	mode := targetCleanupMode(body.Mode, sources)
	safeGo(func() {
		defer finishOperation(op.ID)
		defer finishCleanupOnPanic()
		_, scanned, deleted, err := cleanupTargetCalendar(cfg, calendarID, mode, sources)
		if err != nil {
			finishCleanup(false, scanned, deleted, err.Error())
			return
		}
		finishCleanup(true, scanned, deleted, fmt.Sprintf("Done. Scanned %d events, deleted %d.", scanned, deleted))
	})
	jsonOK(w, map[string]interface{}{"ok": true, "started": true})
}

func finishPreviewOnPanic() {
	if p := recover(); p != nil {
		if getPreviewState().Running {
			finishPreview(&SyncResult{}, "Preview failed unexpectedly. Check the logs for details.")
		}
		panic(p)
	}
}

func finishCleanupOnPanic() {
	if p := recover(); p != nil {
		s := getCleanupState()
		if s.Running {
			finishCleanup(false, s.Scanned, s.Deleted, "Cleanup failed unexpectedly. Check the logs for details.")
		}
		panic(p)
	}
}

func targetCleanupMode(mode string, sources []string) string {
	if strings.TrimSpace(mode) == "" && len(sources) > 0 {
		return "all"
	}
	return mode
}

func apiCalendarTargetsSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		Targets []CalendarTarget `json:"targets"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			return
		}
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	var saved []CalendarTarget
	var version string
	err := mutateConfig(func(c *Config) error {
		c.CalendarTargets = body.Targets
		normalizeCalendarTargets(c)
		saved = c.CalendarTargets
		version = settingsVersion(*c)
		return nil
	})
	if err != nil {
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	jsonOK(w, map[string]interface{}{"ok": true, "targets": saved, "settings_version": version})
}

func apiSettingsSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	if err := parseSettingsRequest(r); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Settings payload too large.")
			return
		}
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	var restartRequired bool
	var healthFeedToken, version string
	err := mutateConfig(func(c *Config) error {
		oldBind := c.WebBindAddress
		oldPort := c.WebPort
		if err := applySettingsForm(c, r); err != nil {
			return err
		}
		if c.WebBindAddress == "0.0.0.0" && c.WebUIPasswordHash == "" {
			return fmt.Errorf("Set a Web UI password before enabling Local network access.")
		}
		restartRequired = oldBind != c.WebBindAddress || oldPort != c.WebPort
		healthFeedToken = c.HealthFeedToken
		version = settingsVersion(*c)
		return nil
	})
	if err != nil {
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	logEvent("[UI] Settings saved")
	msg := "Saved"
	if restartRequired {
		msg = "Saved. Restart the Calendarr service for Web UI access or port changes to take effect."
	}
	jsonOK(w, map[string]interface{}{"ok": true, "message": msg, "restart_required": restartRequired, "health_feed_token": healthFeedToken, "settings_version": version})
}

// apiSettingsVersion lets a page that was left open check that what it shows is
// still what is saved.
func apiSettingsVersion(w http.ResponseWriter, r *http.Request) {
	cfg, err := loadConfig()
	if err != nil {
		jsonError(w, http.StatusInternalServerError, "Could not read the settings.")
		return
	}
	jsonOK(w, map[string]interface{}{
		"settings": settingsVersion(cfg),
		"ignored":  contentVersion(loadIgnoredList()),
	})
}

func apiCleanupStatus(w http.ResponseWriter, r *http.Request) {
	cs := getCleanupState()
	var okVal interface{}
	if cs.Ok != nil {
		okVal = *cs.Ok
	}
	jsonOK(w, map[string]interface{}{
		"running": cs.Running,
		"done":    cs.Done,
		"ok":      okVal,
		"deleted": cs.Deleted,
		"scanned": cs.Scanned,
		"message": cs.Message,
	})
}

// ---- /api/restart -----------------------------------------------------------

func apiRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	op, ok := tryBeginOperation("restart", "Service restart")
	if !ok {
		jsonError(w, http.StatusConflict, operationConflictMessage(op))
		return
	}
	adminLog("Service restart initiated", serviceName)
	if err := requestRestart(); err != nil {
		finishOperation(op.ID)
		jsonOK(w, map[string]interface{}{"ok": false, "message": fmt.Sprintf("Restart failed: %v", err)})
		return
	}
	releaseIfStillHere(op)
	resp := map[string]interface{}{"ok": true, "message": "Restart initiated.", "instance": instanceID}
	if cfg, err := loadConfig(); err == nil && activeWebPort != 0 && cfg.WebPort != activeWebPort {
		resp["new_port"] = cfg.WebPort
	}
	jsonOK(w, resp)
}

// restartGrace is how long a restart or update may take to end this process.
var restartGrace = 2 * time.Minute

// releaseIfStillHere lets syncing continue if a restart never happened. The
// operation would otherwise block every sync until someone restarted by hand.
func releaseIfStillHere(op OperationState) {
	time.AfterFunc(restartGrace, func() {
		if now := getOperationState(); !now.Active || now.ID != op.ID {
			return
		}
		finishOperation(op.ID)
		logEvent("[System] ERROR: " + op.Label + " did not happen: Calendarr is still running. Restart the service by hand.")
	})
}

// ---- /api/stop --------------------------------------------------------------

func apiStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	op, ok := tryBeginOperation("stop", "Service stop")
	if !ok {
		jsonError(w, http.StatusConflict, operationConflictMessage(op))
		return
	}
	adminLog("Service stop initiated via tray", "")
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Service stopping..."})
	go func() {
		time.Sleep(500 * time.Millisecond) // let the response send first
		os.Exit(0)
	}()
}

// ---- /api/update/* ----------------------------------------------------------

func apiUpdateStatus(w http.ResponseWriter, r *http.Request) {
	s := getUpdateState()
	lastChecked := ""
	if !s.LastChecked.IsZero() {
		lastChecked = s.LastChecked.Format("2006-01-02 15:04:05")
	}
	jsonOK(w, map[string]interface{}{
		"available":    s.Available,
		"latest_ver":   s.LatestVer,
		"release_url":  s.ReleaseURL,
		"checking":     s.Checking,
		"last_checked": lastChecked,
		"error":        s.Error,
	})
}

func apiUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	go checkForUpdates(updateCheckManual)
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Check started"})
}

func apiUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	op, ok := tryBeginOperation("update", "Update")
	if !ok {
		jsonError(w, http.StatusConflict, operationConflictMessage(op))
		return
	}
	if err := downloadUpdate(); err != nil {
		finishOperation(op.ID)
		logEvent("[Updater] Apply failed: " + err.Error())
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	releaseIfStillHere(op)
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Update downloading. The service will restart automatically in a few seconds.", "instance": instanceID})
}

// ---- /api/ignored/save ------------------------------------------------------

func apiIgnoredSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		Shows []string `json:"shows"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			return
		}
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	if body.Shows == nil {
		jsonError(w, http.StatusBadRequest, "The request has no list of shows, so nothing was changed.")
		return
	}
	if err := saveIgnoredList(body.Shows); err != nil {
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	logEvent(fmt.Sprintf("[UI] Ignored shows updated (%d ignored)", len(body.Shows)))
	jsonOK(w, map[string]interface{}{"ok": true, "version": contentVersion(loadIgnoredList())})
}

// ---- /api/sonarr-shows ------------------------------------------------------

func apiSonarrShows(w http.ResponseWriter, r *http.Request) {
	cfg, _ := loadConfig()
	shows, err := fetchSonarrShows(cfg)
	if err != nil {
		jsonOK(w, map[string]interface{}{"shows": []SonarrShowInfo{}, "error": err.Error()})
		return
	}
	jsonOK(w, map[string]interface{}{"shows": shows, "error": nil})
}

// ---- /api/upcoming ----------------------------------------------------------

func apiUpcoming(w http.ResponseWriter, r *http.Request) {
	cfg, _ := loadConfig()
	targets := calendarTargets(cfg)
	calSvc, err := getCalService(cfg)
	if err != nil {
		jsonOK(w, map[string]interface{}{"events": []interface{}{}, "error": err.Error()})
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	end := time.Now().UTC().Add(120 * 24 * time.Hour).Format(time.RFC3339)
	type event struct {
		Title    string `json:"title"`
		Date     string `json:"date"`
		Kind     string `json:"kind"`
		Calendar string `json:"calendar"`
	}
	var events []event
	for _, target := range targets {
		res, err := calSvc.Events.List(target.ID).
			TimeMin(now).TimeMax(end).
			SingleEvents(true).OrderBy("startTime").MaxResults(500).Do()
		if err != nil {
			jsonOK(w, map[string]interface{}{"events": []interface{}{}, "error": err.Error()})
			return
		}
		calName := target.Name
		if calName == "" {
			calName = target.ID
		}
		for _, e := range res.Items {
			title := e.Summary
			date := eventDay(e.Start)
			kind := upcomingEventKind(title, e.Description, cfg)
			if kind == "" {
				continue
			}
			events = append(events, event{Title: title, Date: date, Kind: kind, Calendar: calName})
		}
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].Date != events[j].Date {
			return events[i].Date < events[j].Date
		}
		return events[i].Title < events[j].Title
	})
	if events == nil {
		events = []event{}
	}
	jsonOK(w, map[string]interface{}{"events": events, "error": nil})
}

// eventDay returns the calendar day of an all-day or timed event.
func eventDay(start *calendar.EventDateTime) string {
	if start == nil {
		return ""
	}
	if start.Date != "" {
		return start.Date
	}
	day, _, _ := strings.Cut(start.DateTime, "T")
	return day
}

func upcomingEventKind(summary, description string, cfg Config) string {
	switch cleanupEventKindForEvent(summary, description, cfg) {
	case "radarr_theater":
		return "theater"
	case "radarr_digital":
		return "digital"
	case "sonarr":
		return "episode"
	case "steam":
		return "steam"
	default:
		return ""
	}
}

// ---- /api/test/* ------------------------------------------------------------

func logSettingsTestStart(service string) {
	logEvent(fmt.Sprintf("[Settings Test] %s start", service))
}

func logSettingsTestSuccess(service string) {
	logEvent(fmt.Sprintf("[Settings Test] %s success", service))
}

func logSettingsTestFailure(service, reason string) {
	logEvent(fmt.Sprintf("[Settings Test] %s failure: %s", service, sanitizeSettingsTestReason(reason)))
}

func sanitizeSettingsTestReason(reason string) string {
	reason = strings.TrimSpace(reason)
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" {
		return "unknown error"
	}
	reason = settingsTestURLRe.ReplaceAllString(reason, "[url]")
	reason = redactSecretLikeText(reason)
	if len(reason) > 300 {
		reason = reason[:300] + "..."
	}
	return reason
}

var settingsTestURLRe = regexp.MustCompile(`(?i)\bhttps?://[^\s"']+|\b[a-z0-9.-]+\.[a-z]{2,}(/[^\s"']*)?`)

func settingsTestError(w http.ResponseWriter, service string, status int, msg string) {
	logSettingsTestFailure(service, msg)
	jsonError(w, status, msg)
}

func apiTestRadarr(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	const service = "Radarr"
	logSettingsTestStart(service)
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		URL    string `json:"radarr_url"`
		APIKey string `json:"radarr_api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			logSettingsTestFailure(service, "Request body too large.")
			return
		}
		settingsTestError(w, service, http.StatusBadRequest, "Malformed JSON payload.")
		return
	}
	if body.URL == "" || body.APIKey == "" {
		settingsTestError(w, service, http.StatusBadRequest, "URL and API Key are required.")
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := newRequestWithKey("GET", body.URL+"/system/status", body.APIKey)
	if err != nil {
		settingsTestError(w, service, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		settingsTestError(w, service, http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		settingsTestError(w, service, http.StatusBadGateway, fmt.Sprintf("HTTP %d", resp.StatusCode))
		return
	}
	var info map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		settingsTestError(w, service, http.StatusBadGateway, "Could not read Radarr response.")
		return
	}
	ver, _ := info["version"].(string)
	logSettingsTestSuccess(service)
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Connected! Radarr v" + ver})
}

func apiTestSonarr(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	const service = "Sonarr"
	logSettingsTestStart(service)
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		URL    string `json:"sonarr_url"`
		APIKey string `json:"sonarr_api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			logSettingsTestFailure(service, "Request body too large.")
			return
		}
		settingsTestError(w, service, http.StatusBadRequest, "Malformed JSON payload.")
		return
	}
	if body.URL == "" || body.APIKey == "" {
		settingsTestError(w, service, http.StatusBadRequest, "URL and API Key are required.")
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := newRequestWithKey("GET", body.URL+"/system/status", body.APIKey)
	if err != nil {
		settingsTestError(w, service, http.StatusBadRequest, err.Error())
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		settingsTestError(w, service, http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		settingsTestError(w, service, http.StatusBadGateway, fmt.Sprintf("HTTP %d", resp.StatusCode))
		return
	}
	var info map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		settingsTestError(w, service, http.StatusBadGateway, "Could not read Sonarr response.")
		return
	}
	ver, _ := info["version"].(string)
	logSettingsTestSuccess(service)
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Connected! Sonarr v" + ver})
}

func apiTestPushover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	const service = "Pushover"
	logSettingsTestStart(service)
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		Token string `json:"pushover_app_token"`
		User  string `json:"pushover_user_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			logSettingsTestFailure(service, "Request body too large.")
			return
		}
		settingsTestError(w, service, http.StatusBadRequest, "Malformed JSON payload.")
		return
	}
	if body.Token == "" || body.User == "" {
		settingsTestError(w, service, http.StatusBadRequest, "App Token and User Key are required.")
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.PostForm("https://api.pushover.net/1/users/validate.json", url.Values{
		"token": {body.Token},
		"user":  {body.User},
	})
	if err != nil {
		settingsTestError(w, service, http.StatusBadGateway, err.Error())
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		settingsTestError(w, service, http.StatusBadGateway, "Could not read Pushover response.")
		return
	}
	ok, msg := pushoverValidationMessage(resp.StatusCode, data)
	if ok {
		logSettingsTestSuccess(service)
		jsonOK(w, map[string]interface{}{"ok": true, "message": msg})
		return
	}
	settingsTestError(w, service, http.StatusBadGateway, msg)
}

func pushoverValidationMessage(statusCode int, data []byte) (bool, string) {
	var result map[string]interface{}
	if len(data) > 0 && json.Unmarshal(data, &result) == nil {
		if status, _ := result["status"].(float64); status == 1 && statusCode == http.StatusOK {
			return true, "Credentials valid!"
		}
		if msg := pushoverErrorMessage(result); msg != "" {
			return false, msg
		}
	}
	if statusCode != http.StatusOK {
		return false, fmt.Sprintf("HTTP %d", statusCode)
	}
	return false, "Could not read Pushover response."
}

func pushoverErrorMessage(result map[string]interface{}) string {
	msg := "Invalid credentials"
	if errs, ok := result["errors"].([]interface{}); ok && len(errs) > 0 {
		parts := make([]string, len(errs))
		for i, e := range errs {
			parts[i] = fmt.Sprint(e)
		}
		msg = strings.Join(parts, ", ")
	}
	return redactSecretLikeText(msg)
}

func apiTestSteam(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	const service = "Steam"
	logSettingsTestStart(service)
	limitBody(w, r, maxJSONBodyBytes)
	var body struct {
		SteamID string `json:"steam_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		if isBodyTooLarge(err) {
			writeTooLarge(w, "Request body too large.")
			logSettingsTestFailure(service, "Request body too large.")
			return
		}
		settingsTestError(w, service, http.StatusBadRequest, "Malformed JSON payload.")
		return
	}
	if strings.TrimSpace(body.SteamID) == "" {
		settingsTestError(w, service, http.StatusBadRequest, "Steam ID is required.")
		return
	}
	testCfg := Config{
		SteamID: body.SteamID,
	}
	var buf strings.Builder
	err := checkSteamConnectivity(testCfg, &buf)
	output := buf.String()
	if err != nil {
		logSettingsTestFailure(service, err.Error())
		jsonError(w, http.StatusBadGateway, output+"\nError: "+err.Error())
		return
	}
	logSettingsTestSuccess(service)
	jsonOK(w, map[string]interface{}{"ok": true, "message": output})
}

func apiTestCalendar(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	const service = "Calendar"
	logSettingsTestStart(service)
	cfg, _ := loadConfig()
	calSvc, err := getCalService(cfg)
	if err != nil {
		logSettingsTestFailure(service, err.Error())
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	targets := calendarTargets(cfg)
	cal, err := calSvc.Calendars.Get(targets[0].ID).Do()
	if err != nil {
		logSettingsTestFailure(service, err.Error())
		jsonOK(w, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	name := cal.Summary
	if name == "" {
		name = cal.Id
	}
	logSettingsTestSuccess(service)
	jsonOK(w, map[string]interface{}{"ok": true, "message": "Connected! Calendar: " + name})
}

// ---- /api/calendars ---------------------------------------------------------

func apiCalendars(w http.ResponseWriter, r *http.Request) {
	cfg, _ := loadConfig()
	calSvc, err := getCalService(cfg)
	if err != nil {
		jsonOK(w, map[string]interface{}{"ok": false, "calendars": []interface{}{}, "error": err.Error()})
		return
	}
	list, err := calSvc.CalendarList.List().Do()
	if err != nil {
		jsonOK(w, map[string]interface{}{"ok": false, "calendars": []interface{}{}, "error": err.Error()})
		return
	}
	type calItem struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Primary bool   `json:"primary"`
	}
	var cals []calItem
	for _, c := range list.Items {
		cals = append(cals, calItem{ID: c.Id, Name: c.Summary, Primary: c.Primary})
	}
	sort.Slice(cals, func(i, j int) bool {
		if cals[i].Primary != cals[j].Primary {
			return cals[i].Primary
		}
		return cals[i].Name < cals[j].Name
	})
	if cals == nil {
		cals = []calItem{}
	}
	jsonOK(w, map[string]interface{}{"ok": true, "calendars": cals})
}
