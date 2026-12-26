package main

import (
	"encoding/json"
	"os"
	"strings"
	"time"
)

// Environment switches for whoever runs the server. They win over the Settings
// page, so a saved setting or a restored backup cannot undo them.
const (
	// holdSyncEnv blocks every calendar write: scheduled syncs, Run Now, and
	// cleanup. Preview still works. Use it while moving between servers, because
	// two copies must not sync to the same calendar.
	holdSyncEnv = "CALENDARR_HOLD_SYNC"

	// bindAddressEnv fixes the address the web page listens on.
	bindAddressEnv = "CALENDARR_BIND_ADDRESS"

	// healthStatusEnv adds sync status to /health, which otherwise reports only
	// that the app is up and its version.
	healthStatusEnv = "CALENDARR_HEALTH_STATUS"
)

const syncHeldMessage = "Syncing is on hold on this server, so nothing was changed. Preview still works."

// envEnabled treats anything except empty, 0, false, no, and off as on.
func envEnabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

func syncHeld() bool { return envEnabled(holdSyncEnv) }

func bindAddressFixed() bool { return strings.TrimSpace(os.Getenv(bindAddressEnv)) != "" }

func applyBindAddressOverride(cfg *Config) {
	if bindAddressFixed() {
		cfg.WebBindAddress = normalizeWebBindAddress(os.Getenv(bindAddressEnv))
	}
}

// savedBindAddress returns the address in config.json, ignoring the switch.
// Saves use it so the switch never ends up in the file and outlives itself.
func savedBindAddress() string {
	var saved struct {
		WebBindAddress string `json:"web_bind_address"`
	}
	if data, err := readDataFile(configFile); err == nil {
		_ = json.Unmarshal(data, &saved)
	}
	return normalizeWebBindAddress(saved.WebBindAddress)
}

// listenAddress is the address to open at startup. Without a password the page
// stays local, however the address was set. Otherwise the first visitor on the
// network could set the password.
func listenAddress(cfg Config) string {
	if cfg.WebBindAddress == "0.0.0.0" && strings.TrimSpace(cfg.WebUIPasswordHash) == "" {
		return "127.0.0.1"
	}
	return cfg.WebBindAddress
}

// openToNetwork reports whether other computers can reach the page, now or after
// the next restart. A changed address only takes effect at a restart.
func openToNetwork(cfg Config) bool {
	return cfg.WebBindAddress == "0.0.0.0" || activeBindAddress == "0.0.0.0"
}

// ---- Last sync outcome -------------------------------------------------------

const syncOutcomeFile = "last_sync.json"

// syncOutcome survives restarts so /health can show that syncing has stopped
// working. It never holds error text, which could contain addresses or keys.
type syncOutcome struct {
	LastOK *time.Time `json:"last_ok"`
	Failed bool       `json:"failed"`
}

func loadSyncOutcome() syncOutcome {
	var o syncOutcome
	if data, err := readDataFile(syncOutcomeFile); err == nil {
		_ = json.Unmarshal(data, &o)
	}
	return o
}

// recordSyncOutcome saves the result of the sync that just finished.
func recordSyncOutcome() {
	s := getAppState()
	if s.LastRun == nil {
		return
	}
	o := loadSyncOutcome()
	o.Failed = strings.Contains(s.LastRunStatus, "Error")
	if !o.Failed {
		o.LastOK = s.LastRun
	}
	data, err := json.Marshal(o)
	if err != nil {
		return
	}
	if err := writeDataFile(syncOutcomeFile, data); err != nil {
		appLog("[Health] Could not save the last sync result: %v", err)
	}
}
