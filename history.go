package main

import (
	"encoding/json"
	"os"
	"sync"
)

// HistoryEntry matches the objects in history.json.
type HistoryEntry struct {
	Timestamp string `json:"timestamp"`
	Action    string `json:"action"`
	Message   string `json:"message"`
}

// historyMu serializes load-modify-save sequences against history.json. Plain
// reads via loadHistory do not need it.
var historyMu sync.Mutex

func loadHistory() []HistoryEntry {
	entries, _ := readHistory()
	return entries
}

func readHistory() ([]HistoryEntry, error) {
	data, err := readDataFile(historyFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var entries []HistoryEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// saveHistory writes the entries atomically. Acquires historyMu so concurrent
// callers cannot interleave with appendHistory.
func saveHistory(entries []HistoryEntry) error {
	historyMu.Lock()
	defer historyMu.Unlock()
	return saveHistoryLocked(entries)
}

// saveHistoryLocked writes the entries. Caller MUST already hold historyMu.
func saveHistoryLocked(entries []HistoryEntry) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	return writeDataFile(historyFile, data)
}

// appendHistory adds entries and caps the total per the configured MaxHistoryEntries.
// Holds historyMu across the load and save so two simultaneous appenders cannot
// each load the same baseline and clobber each other's appends.
func appendHistory(newEntries []HistoryEntry) {
	historyMu.Lock()
	defer historyMu.Unlock()
	existing, err := readHistory()
	if err != nil {
		// Never write over a history that couldn't be read. Keep it aside.
		if moveErr := os.Rename(dataPath(historyFile), dataPath(historyFile+".damaged")); moveErr != nil {
			appLog("[History] history.json can't be read (%v) or moved (%v), so new entries are not saved.", err, moveErr)
			return
		}
		appLog("[History] history.json can't be read (%v). It was kept as history.json.damaged, and a new one was started.", err)
	}
	existing = append(existing, newEntries...)
	cap := 2000
	if cfg, err := loadConfig(); err == nil && cfg.MaxHistoryEntries > 0 {
		cap = cfg.MaxHistoryEntries
	}
	if len(existing) > cap {
		existing = existing[len(existing)-cap:]
	}
	_ = saveHistoryLocked(existing)
}

// cleanupHistoryTmp removes a leftover history.json.tmp from a crash mid-rename
// during a previous run. Called once at startup.
func cleanupHistoryTmp() {
	tmp := dataPath(historyFile) + ".tmp"
	if _, err := os.Stat(tmp); err == nil {
		_ = os.Remove(tmp)
	}
}
