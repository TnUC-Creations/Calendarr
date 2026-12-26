package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// downloadUpdate downloads the new exe and sets up a self-deleting batch file
// that stops the service, kills the tray app, swaps the exe, and restarts.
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
	batPath := filepath.Join(exeDir, "_update.bat")
	logPath := dataPath("calendarr-update.log")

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

	// Write the swap batch file.
	// ping replaces timeout: timeout hangs when cmd has no console (CREATE_NO_WINDOW).
	// Each step is logged to logPath; the result appears in the daily log on restart.
	bat := updateBatchScript(updatePath, exePath, logPath, serviceName)
	if err := os.WriteFile(batPath, []byte(bat), 0644); err != nil {
		os.Remove(updatePath)
		return fmt.Errorf("cannot write update script: %w", err)
	}

	// Launch outside the service's Job Object (BREAKAWAY_FROM_JOB) so the batch
	// survives the service stopping itself.
	appLog("[Updater] Launching update script — service will stop in ~5 seconds")
	if err := startDetached("cmd", "/c", batPath); err != nil {
		os.Remove(updatePath)
		os.Remove(batPath)
		return fmt.Errorf("cannot launch update script: %w", err)
	}
	logEvent(fmt.Sprintf("[Updater] Script launched — stopping %s, swapping exe, restarting", serviceName))

	return nil
}

func updateBatchScript(updatePath, exePath, logPath, serviceName string) string {
	return fmt.Sprintf(
		"@echo off\r\n"+
			"echo [%%TIME%%] Update started. >> \"%s\"\r\n"+
			"ping 127.0.0.1 -n 6 >nul 2>&1\r\n"+
			"echo [%%TIME%%] Stopping service: %s >> \"%s\"\r\n"+
			"net stop \"%s\" >> \"%s\" 2>&1\r\n"+
			"if errorlevel 1 goto stop_failed\r\n"+
			"ping 127.0.0.1 -n 3 >nul 2>&1\r\n"+
			"echo [%%TIME%%] Copying new exe... >> \"%s\"\r\n"+
			"copy /y \"%s\" \"%s\" >> \"%s\" 2>&1\r\n"+
			"if errorlevel 1 goto copy_failed\r\n"+
			"echo [%%TIME%%] Starting service: %s >> \"%s\"\r\n"+
			"net start \"%s\" >> \"%s\" 2>&1\r\n"+
			"if errorlevel 1 goto start_failed\r\n"+
			"del /f /q \"%s\"\r\n"+
			"echo [%%TIME%%] Complete. >> \"%s\"\r\n"+
			"del /f /q \"%%~f0\"\r\n"+
			"exit /b 0\r\n"+
			":stop_failed\r\n"+
			"echo [%%TIME%%] ERROR: Failed stopping service. Payload and update script preserved. >> \"%s\"\r\n"+
			"exit /b 1\r\n"+
			":copy_failed\r\n"+
			"echo [%%TIME%%] ERROR: Failed copying new exe. Payload and update script preserved. >> \"%s\"\r\n"+
			"exit /b 1\r\n"+
			":start_failed\r\n"+
			"echo [%%TIME%%] ERROR: Failed starting service. Payload and update script preserved. >> \"%s\"\r\n"+
			"exit /b 1\r\n",
		logPath,
		serviceName, logPath,
		serviceName, logPath,
		logPath,
		updatePath, exePath, logPath,
		serviceName, logPath,
		serviceName, logPath,
		updatePath,
		logPath,
		logPath,
		logPath,
		logPath,
	)
}
