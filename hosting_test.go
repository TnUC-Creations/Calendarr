package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func useTempDataDir(t *testing.T) {
	t.Helper()
	old := dataDir
	dataDir = t.TempDir()
	t.Cleanup(func() { dataDir = old })
}

func TestHoldSyncBlocksEveryCalendarWrite(t *testing.T) {
	resetRuntimeStateForTest(t)
	useTempDataDir(t)
	t.Setenv(holdSyncEnv, "1")

	if runSyncJob() {
		t.Fatal("runSyncJob started while syncing is on hold")
	}
	for name, h := range map[string]http.HandlerFunc{"/api/cleanup": apiCleanup, "/api/cleanup-target": apiCleanupTarget} {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodPost, name, strings.NewReader(`{"mode":"all","calendar_id":"x"}`)))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "on hold") {
			t.Fatalf("%s while on hold: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// Restart and similar actions don't touch the calendar.
	op, ok := tryBeginOperation("restart", "Service restart")
	if !ok {
		t.Fatal("restart should still be allowed on hold")
	}
	finishOperation(op.ID)
}

func TestHoldSyncOffValues(t *testing.T) {
	for _, v := range []string{"", "0", "false"} {
		t.Setenv(holdSyncEnv, v)
		if syncHeld() {
			t.Fatalf("%s=%q should not hold syncing", holdSyncEnv, v)
		}
	}
	// Anything else holds: a typo must not let two copies sync.
	for _, v := range []string{"1", "true", "yes", "on"} {
		t.Setenv(holdSyncEnv, v)
		if !syncHeld() {
			t.Fatalf("%s=%q should hold syncing", holdSyncEnv, v)
		}
	}
}

func TestHoldSyncShowsOnEveryPage(t *testing.T) {
	loadTemplates()
	for _, held := range []bool{true, false} {
		var out bytes.Buffer
		data := DashboardData{PageBase: PageBase{CurrentPage: "dashboard", CalendarConnected: true, SyncHeld: held}}
		if err := pageTemplates["dashboard"].ExecuteTemplate(&out, "layout", data); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "Syncing is on hold"); got != held {
			t.Fatalf("SyncHeld=%t: banner shown = %t", held, got)
		}
	}
}

func TestBindAddressOverrideWinsOverSavedSetting(t *testing.T) {
	useTempDataDir(t)
	t.Setenv(bindAddressEnv, "127.0.0.1")
	// Write the file directly, as a restored backup or a hand edit would.
	if err := os.WriteFile(filepath.Join(dataDir, configFile), []byte(`{"web_bind_address":"0.0.0.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig()
	if err != nil || cfg.WebBindAddress != "127.0.0.1" {
		t.Fatalf("bind = %q, err = %v; want 127.0.0.1", cfg.WebBindAddress, err)
	}
	// A damaged file must not reopen it either.
	if err := os.WriteFile(filepath.Join(dataDir, configFile), []byte(`{"web_bind_address":"0.0.0.0","web_port":"x"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := loadConfig(); err == nil || cfg.WebBindAddress != "127.0.0.1" {
		t.Fatalf("damaged config: bind = %q, err = %v; want 127.0.0.1 and an error", cfg.WebBindAddress, err)
	}
}

func TestSettingsHidesAccessChoiceWhenFixed(t *testing.T) {
	loadTemplates()
	for _, fixed := range []bool{true, false} {
		var out bytes.Buffer
		cfg := defaultConfig()
		data := SettingsData{PageBase: PageBase{CurrentPage: "settings"}, Config: cfg, BindAddressFixed: fixed}
		if err := pageTemplates["settings"].ExecuteTemplate(&out, "layout", data); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), `id="web-bind-address"`); got == fixed {
			t.Fatalf("BindAddressFixed=%t: access choice shown = %t", fixed, got)
		}
		if !strings.Contains(out.String(), `name="web_bind_address"`) {
			t.Fatalf("BindAddressFixed=%t: form must still send web_bind_address", fixed)
		}
	}
}

func TestHealthReportsSyncStatusOnlyWhenEnabled(t *testing.T) {
	resetRuntimeStateForTest(t)
	useTempDataDir(t)
	cfg := defaultConfig()
	cfg.PublicHealthFeed = true
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	health := func() map[string]interface{} {
		t.Helper()
		rec := httptest.NewRecorder()
		apiHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
		var body map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	if body := health(); len(body) != 2 {
		t.Fatalf("default /health = %v, want ok and version only", body)
	}

	t.Setenv(healthStatusEnv, "1")
	if body := health(); body["last_sync_ok"] != nil || body["last_sync_failed"] != false || body["sync_held"] != false {
		t.Fatalf("before any sync = %v", body)
	}
	good := time.Date(2026, 12, 26, 6, 0, 0, 0, time.UTC)
	finishRun(good, "Success", nil, SyncStats{})
	recordSyncOutcome()
	finishRun(good.Add(6*time.Hour), "Error: secret detail", nil, SyncStats{})
	recordSyncOutcome()

	// A restart clears memory; the outcome must come back from disk.
	resetRuntimeStateForTest(t)
	body := health()
	if body["last_sync_ok"] != good.Format(time.RFC3339) || body["last_sync_failed"] != true {
		t.Fatalf("after good then failed sync = %v", body)
	}
	if strings.Contains(strings.ToLower(body["version"].(string)), "secret") || len(body) != 5 {
		t.Fatalf("/health = %v, want exactly five fields and no error text", body)
	}
}

func TestListenAddressStaysLocalUntilPasswordIsSet(t *testing.T) {
	t.Setenv(bindAddressEnv, "0.0.0.0")
	cfg := defaultConfig()
	applyBindAddressOverride(&cfg)
	if got := listenAddress(cfg); got != "127.0.0.1" {
		t.Fatalf("no password: listen on %q, want 127.0.0.1", got)
	}
	cfg.WebUIPasswordHash = "configured"
	if got := listenAddress(cfg); got != "0.0.0.0" {
		t.Fatalf("password set: listen on %q, want 0.0.0.0", got)
	}
}

func TestRestoreRefusesPasswordlessBackupWhenAddressIsOpen(t *testing.T) {
	useTempDataDir(t)
	t.Setenv(bindAddressEnv, "0.0.0.0")
	cfg := defaultConfig()
	cfg.WebUIPasswordHash = "configured"
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	f, err := zw.Create("config.json")
	if err != nil {
		t.Fatal(err)
	}
	// The backup itself looks harmless: local only, no password.
	if _, err := f.Write([]byte(`{"web_bind_address":"127.0.0.1","radarr_api_key":"x","calendar_id":"primary"}`)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, err := mw.CreateFormFile("config_file", "backup.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(archive.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/restore", &form)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	handleRestore(httptest.NewRecorder(), req)

	if got, err := loadConfig(); err != nil || got.WebUIPasswordHash != "configured" {
		t.Fatalf("password after restore = %q, err = %v; the restore should have been refused", got.WebUIPasswordHash, err)
	}
}

func TestOpenAddressWithoutPasswordStaysLocalWithoutSwitch(t *testing.T) {
	t.Setenv(bindAddressEnv, "")
	cfg := defaultConfig()
	cfg.WebBindAddress = "0.0.0.0"
	if got := listenAddress(cfg); got != "127.0.0.1" {
		t.Fatalf("saved 0.0.0.0, no password: listen on %q, want 127.0.0.1", got)
	}
}

func TestBindAddressSwitchIsNeverSaved(t *testing.T) {
	useTempDataDir(t)
	saved := func() string {
		t.Helper()
		t.Setenv(bindAddressEnv, "")
		cfg, err := loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		return cfg.WebBindAddress
	}

	// First run with the switch on writes the default config.
	t.Setenv(bindAddressEnv, "0.0.0.0")
	cfg, _ := loadConfig()
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got := saved(); got != "127.0.0.1" {
		t.Fatalf("after first run: saved address = %q, want 127.0.0.1", got)
	}

	// The owner's own choice survives a save made while the switch is on.
	cfg = defaultConfig()
	cfg.WebBindAddress = "0.0.0.0"
	cfg.WebUIPasswordHash = "configured"
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv(bindAddressEnv, "127.0.0.1")
	if err := mutateConfig(func(c *Config) error { c.MaxLogFiles = 7; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := saved(); got != "0.0.0.0" {
		t.Fatalf("after an unrelated save: saved address = %q, want 0.0.0.0", got)
	}
}
