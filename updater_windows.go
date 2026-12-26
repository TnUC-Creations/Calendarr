package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// downloadUpdate downloads and checks the new exe, swaps it into place, and
// launches a detached script that restarts the service. Everything that can fail
// happens before the service stops, so a failure leaves the old version running.
func downloadUpdate() error {
	state := getUpdateState()
	if !state.Available {
		return fmt.Errorf("no update available")
	}
	if state.DownloadURL == "" {
		return fmt.Errorf("no download URL in release — visit the release page to update manually")
	}
	if state.ChecksumURL == "" {
		return fmt.Errorf("release is missing calendarr.exe.sha256 — in-app update is blocked for safety")
	}

	if state.SignatureURL == "" {
		return fmt.Errorf("release is missing calendarr.exe.sig - in-app update is blocked for safety")
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot determine exe path: %w", err)
	}
	exeDir := filepath.Dir(exePath)
	updatePath := filepath.Join(exeDir, "calendarr-update.exe")
	logPath, err := filepath.Abs(dataPath(updateLogFile))
	if err != nil {
		return fmt.Errorf("cannot determine data path: %w", err)
	}

	logEvent(fmt.Sprintf("[Updater] Starting update: v%s → v%s", appVersion, state.LatestVer))
	appLog("[Updater] Downloading: %s", state.DownloadURL)
	expectedSHA, err := downloadExpectedSHA256(state.ChecksumURL)
	if err != nil {
		return err
	}
	signature, err := downloadSignature(state.SignatureURL)
	if err != nil {
		return err
	}

	// Download the new exe.
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(state.DownloadURL)
	if err != nil {
		return fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}

	f, err := os.Create(updatePath)
	if err != nil {
		return fmt.Errorf("cannot create update file: %w", err)
	}
	n, err := io.Copy(f, resp.Body)
	if err != nil {
		f.Close()
		os.Remove(updatePath)
		return fmt.Errorf("download incomplete: %w", err)
	}
	f.Close()
	appLog("[Updater] Download complete: %.2f MB", float64(n)/(1024*1024))
	if err := verifySHA256(updatePath, expectedSHA); err != nil {
		os.Remove(updatePath)
		return err
	}
	if err := verifyUpdateSignature(updatePath, signature); err != nil {
		os.Remove(updatePath)
		return err
	}

	// Validate the downloaded file is a Windows PE executable.
	// If the repo is private and auth is missing, GitHub returns an HTML login
	// page instead of the binary. Copying that over calendarr.exe breaks the
	// service. The MZ header (0x4D 0x5A) is present in every valid Windows exe.
	peCheck, err := os.Open(updatePath)
	if err == nil {
		magic := make([]byte, 2)
		peCheck.Read(magic)
		peCheck.Close()
		if magic[0] != 0x4D || magic[1] != 0x5A {
			os.Remove(updatePath)
			return fmt.Errorf("downloaded file is not a valid Windows executable — the release asset may require authentication to download")
		}
	}

	if err := checkUpdateRuns(updatePath, state.LatestVer); err != nil {
		os.Remove(updatePath)
		return err
	}
	undo, err := swapExecutable(exePath, updatePath)
	if err != nil {
		os.Remove(updatePath)
		return err
	}

	appLog("[Updater] Launching update script — service will stop in ~5 seconds")
	if err := runDetachedScript(exeDir, "_update.bat", updateScript,
		"CALENDARR_EXE="+exePath, "CALENDARR_LOG="+logPath, "CALENDARR_SERVICE="+serviceName); err != nil {
		undo()
		return fmt.Errorf("cannot launch update script: %w", err)
	}
	logEvent(fmt.Sprintf("[Updater] New version in place — restarting %s", serviceName))
	return nil
}

// checkUpdateRuns starts the downloaded exe with --version, so a file that can't
// run here, or is not the version that was offered, never replaces the old one.
func checkUpdateRuns(updatePath, wantVersion string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, updatePath, "--version").Output()
	if err != nil {
		return fmt.Errorf("the downloaded version does not run on this computer: %w", err)
	}
	if got := strings.TrimSpace(string(out)); got != versionLine(wantVersion) {
		return fmt.Errorf("the download is %q, but v%s was expected", got, wantVersion)
	}
	return nil
}

// swapExecutable moves the running exe aside and puts the new one in its place.
// Windows allows renaming an exe that is running, but not overwriting it. The
// returned func puts the old one back.
func swapExecutable(exePath, updatePath string) (undo func(), err error) {
	oldPath := exePath + ".old"
	if err := os.Remove(oldPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("the previous update is still waiting for a restart, so restart the service first: %w", err)
	}
	if err := renameWhenFree(exePath, oldPath); err != nil {
		return nil, fmt.Errorf("cannot replace calendarr.exe: %w", err)
	}
	if err := renameWhenFree(updatePath, exePath); err != nil {
		if back := renameWhenFree(oldPath, exePath); back != nil {
			return nil, fmt.Errorf("cannot install the new version (%v), and calendarr.exe is now named calendarr.exe.old: %w", err, back)
		}
		return nil, fmt.Errorf("cannot install the new version: %w", err)
	}
	return func() {
		_ = os.Remove(exePath)
		_ = renameWhenFree(oldPath, exePath)
	}, nil
}

// renameWhenFree retries for three seconds. Windows and virus scanners open a
// program for a moment after it was written, run or stopped.
func renameWhenFree(from, to string) error {
	err := os.Rename(from, to)
	for i := 0; err != nil && !os.IsNotExist(err) && i < 10; i++ {
		time.Sleep(300 * time.Millisecond)
		err = os.Rename(from, to)
	}
	return err
}

// updateScript restarts the service on the new exe, and puts the old one back if
// the new one does not stay up. Paths come from the environment, because cmd
// misreads some characters when they are written into the file. ping replaces
// timeout, which fails without a console.
const updateScript = `@echo off
echo [%TIME%] Update started. >> "%CALENDARR_LOG%"
ping 127.0.0.1 -n 6 >nul 2>&1
echo [%TIME%] Stopping the service. >> "%CALENDARR_LOG%"
net stop "%CALENDARR_SERVICE%" >> "%CALENDARR_LOG%" 2>&1
if errorlevel 1 goto stop_failed
ping 127.0.0.1 -n 3 >nul 2>&1
echo [%TIME%] Starting the new version. >> "%CALENDARR_LOG%"
net start "%CALENDARR_SERVICE%" >> "%CALENDARR_LOG%" 2>&1
if errorlevel 1 goto roll_back
ping 127.0.0.1 -n 16 >nul 2>&1
sc query "%CALENDARR_SERVICE%" | "%SystemRoot%\System32\find.exe" "RUNNING" >nul
if errorlevel 1 goto roll_back
echo [%TIME%] Complete. >> "%CALENDARR_LOG%"
goto end
:stop_failed
echo [%TIME%] ERROR: The service did not stop. The new version starts at the next restart. >> "%CALENDARR_LOG%"
goto end
:roll_back
echo [%TIME%] ERROR: The new version did not stay running. Putting the previous version back. >> "%CALENDARR_LOG%"
net stop "%CALENDARR_SERVICE%" >nul 2>&1
set CALENDARR_TRIES=0
:put_back
move /y "%CALENDARR_EXE%" "%CALENDARR_EXE%.failed" >nul 2>&1
move /y "%CALENDARR_EXE%.old" "%CALENDARR_EXE%" >nul 2>&1
if not exist "%CALENDARR_EXE%.old" goto start_previous
set /a CALENDARR_TRIES+=1 >nul
if %CALENDARR_TRIES% geq 15 goto still_in_use
ping 127.0.0.1 -n 3 >nul 2>&1
goto put_back
:still_in_use
echo [%TIME%] ERROR: calendarr.exe is in use, so the previous version is still named calendarr.exe.old. >> "%CALENDARR_LOG%"
:start_previous
net start "%CALENDARR_SERVICE%" >> "%CALENDARR_LOG%" 2>&1
if errorlevel 1 echo [%TIME%] ERROR: The previous version did not start either. >> "%CALENDARR_LOG%"
:end
del /f /q "%~f0" & exit /b
`

// removeUpdateLeftovers deletes files from an update that has finished.
func removeUpdateLeftovers() {
	exePath, err := os.Executable()
	if err != nil {
		return
	}
	for _, path := range []string{exePath + ".old", exePath + ".failed", filepath.Join(filepath.Dir(exePath), "calendarr-update.exe")} {
		_ = os.Remove(path)
	}
}
