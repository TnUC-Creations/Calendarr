//go:build !windows

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestStartedBySystemdNeedsThisProcessID(t *testing.T) {
	t.Setenv("SYSTEMD_EXEC_PID", "")
	if startedBySystemd() {
		t.Fatal("no SYSTEMD_EXEC_PID: want false")
	}
	// A shell started by systemd passes its own PID down to what it runs.
	t.Setenv("SYSTEMD_EXEC_PID", strconv.Itoa(os.Getppid()))
	if startedBySystemd() {
		t.Fatal("another process's PID: want false")
	}
	t.Setenv("SYSTEMD_EXEC_PID", strconv.Itoa(os.Getpid()))
	if !startedBySystemd() {
		t.Fatal("this process's PID: want true")
	}
}

func TestRequestRestartRefusesOutsideSystemd(t *testing.T) {
	t.Setenv("SYSTEMD_EXEC_PID", "")
	if err := requestRestart(); err == nil || !strings.Contains(err.Error(), "systemd") {
		t.Fatalf("requestRestart outside systemd = %v, want an error naming systemd", err)
	}
}

func TestDownloadUpdateRefusedOutsideWindows(t *testing.T) {
	if err := downloadUpdate(); err == nil {
		t.Fatal("downloadUpdate should refuse outside Windows")
	}
}

func TestSaveConfigIsPrivateToOwner(t *testing.T) {
	old := dataDir
	dataDir = t.TempDir()
	t.Cleanup(func() { dataDir = old })
	if err := saveConfig(defaultConfig()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dataDir, configFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0600 {
		t.Fatalf("config.json mode = %o, want 600", got)
	}
}

func TestSystemdUnitHandlesRestartExitCode(t *testing.T) {
	unit, err := os.ReadFile("packaging/linux/calendarr.service")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unit), "\r") {
		t.Fatal("systemd unit must use LF line endings")
	}
	for _, key := range []string{"SuccessExitStatus=", "RestartForceExitStatus="} {
		if !strings.Contains(string(unit), key+strconv.Itoa(restartExitCode)+"\n") {
			t.Fatalf("unit needs %s%d for the Restart Service button", key, restartExitCode)
		}
	}
}
