//go:build !windows

package main

import (
	"errors"
	"os"
	"strconv"
	"time"
)

// selfUpdateSupported reports whether the About page can install updates itself.
// Outside Windows the page only reports that a new version exists.
const selfUpdateSupported = false

// restartExitCode asks systemd to start Calendarr again. The unit file lists it
// in RestartForceExitStatus, so a normal stop (exit code 0) stays stopped.
const restartExitCode = 75

func runIfWindowsService() bool { return false }

func installService(_, _ string) error {
	return errors.New("--install is for Windows only; on Linux use the systemd unit in packaging/linux")
}

func uninstallService() error {
	return errors.New("--uninstall is for Windows only; on Linux disable the systemd unit instead")
}

// startedBySystemd reports whether systemd launched this exact process.
// systemd puts the PID of the process it starts in SYSTEMD_EXEC_PID; a program
// run by hand from a systemd-managed shell inherits a different PID.
func startedBySystemd() bool {
	return os.Getenv("SYSTEMD_EXEC_PID") == strconv.Itoa(os.Getpid())
}

// requestRestart exits shortly after the HTTP response is sent and lets systemd
// bring Calendarr back.
func requestRestart() error {
	if !startedBySystemd() {
		return errors.New("Calendarr was not started by systemd, so it cannot restart itself. Stop it and start it again by hand")
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		os.Exit(restartExitCode)
	}()
	return nil
}

func downloadUpdate() error {
	return errors.New("in-app updates are only available on Windows; download the new version from the release page")
}

func removeUpdateLeftovers() {}
