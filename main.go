package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// ---- App metadata -----------------------------------------------------------

const (
	appName    = "Calendarr"
	appVersion = "1.16.0"
	appAuthor  = "TnUC Creations"
	appCreated = "April 2026"

	// serviceName is the service name shown in logs and used by the Windows
	// service install, uninstall, restart, and update steps.
	serviceName = "Calendarr"
)

// startTime is set once at launch and used to display uptime on the About page.
var startTime = time.Now()

// ---- File paths (relative to working directory set by NSSM) ----------------

const (
	configFile  = "config.json"
	logsDir     = "logs"
	historyFile = "history.json"
)

// currentLogFile returns the path to today's daily log file.
func currentLogFile() string {
	return filepath.Join(dataPath(logsDir), "sync-"+time.Now().Format("2006-01-02")+".log")
}

// pruneOldLogs deletes daily log files beyond the newest maxFiles, oldest first.
func pruneOldLogs(maxFiles int) {
	if maxFiles <= 0 {
		maxFiles = 30
	}
	entries, err := os.ReadDir(dataPath(logsDir))
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && strings.HasPrefix(n, "sync-") && strings.HasSuffix(n, ".log") {
			names = append(names, n)
		}
	}
	sort.Strings(names) // oldest first (date-based names)
	for len(names) > maxFiles {
		_ = os.Remove(filepath.Join(dataPath(logsDir), names[0]))
		names = names[1:]
	}
}

// ---- Sync job ---------------------------------------------------------------

// runSyncJob starts a sync in a goroutine if one isn't already running.
// Returns false if a sync was already in progress. Uses tryStartRun so two
// callers racing in the same instant cannot both launch a worker.
func runSyncJob() bool {
	if syncHeld() {
		logEvent("[Sync] Skipped: syncing is on hold on this server")
		return false
	}
	if !tryStartRun() {
		return false
	}
	safeGo(func() {
		defer recordSyncOutcome()
		syncWorker()
	})
	return true
}

func syncWorker() {
	runTime := time.Now()
	defer finishRunOnPanic(runTime)

	cfg, err := loadConfig()
	if err != nil {
		finishRun(runTime, fmt.Sprintf("Error: %v", err), nil, SyncStats{})
		return
	}

	// Open the log file immediately and write the run header so that
	// auto-refresh shows progress live as the sync runs rather than waiting
	// for the entire sync to complete before anything appears.
	var w io.Writer = io.Discard
	logFile, fileErr := os.OpenFile(currentLogFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if fileErr == nil {
		fmt.Fprintf(logFile, "\n%s\nRun at %s  [Calendarr v%s | uptime: %s]\n",
			separator(), runTime.Format("2006-01-02 15:04:05"), appVersion, formatUptime(time.Since(startTime)))
		w = logFile
	}

	result, syncErr := runSync(cfg, w, false)
	fmt.Fprintf(w, "[Sync] Total time: %s\n", time.Since(runTime).Round(time.Millisecond))

	status := "Success"
	if syncErr != nil {
		status = fmt.Sprintf("Error: %v", syncErr)
	}

	// Write to history early (crash-safe — before Pushover or log file write).
	ts := runTime.Format("2006-01-02 15:04:05")
	var entries []HistoryEntry
	for _, m := range result.Added {
		entries = append(entries, HistoryEntry{Timestamp: ts, Action: "added", Message: m})
	}
	for _, m := range result.Updated {
		entries = append(entries, HistoryEntry{Timestamp: ts, Action: "updated", Message: m})
	}
	for _, m := range result.Deleted {
		entries = append(entries, HistoryEntry{Timestamp: ts, Action: "deleted", Message: m})
	}
	if len(entries) > 0 {
		appendHistory(entries)
	}

	// Prune old log files per config.
	if cfg2, err2 := loadConfig(); err2 == nil {
		pruneOldLogs(cfg2.MaxLogFiles)
	}

	var changes []RunChange
	for _, m := range result.Added {
		changes = append(changes, RunChange{Action: "added", Message: m})
	}
	for _, m := range result.Updated {
		changes = append(changes, RunChange{Action: "updated", Message: m})
	}
	for _, m := range result.Deleted {
		changes = append(changes, RunChange{Action: "deleted", Message: m})
	}
	stats := SyncStats{
		Added:   len(result.Added),
		Updated: len(result.Updated),
		Deleted: len(result.Deleted),
	}

	// Auto-cleanup: remove past Calendarr events after a successful sync.
	var cleanupDeleted []string
	var cleanupErr error
	if cfg.AutoCleanupPast && !statusFailed(status) {
		cleanupDeleted, cleanupErr = runCleanup(cfg, "past")
		if len(cleanupDeleted) > 0 {
			stats.Deleted += len(cleanupDeleted)
			for _, m := range cleanupDeleted {
				changes = append(changes, RunChange{Action: "deleted", Message: m})
			}
		}
		if cleanupErr != nil {
			status = fmt.Sprintf("Error: %v", cleanupErr)
			fmt.Fprintf(w, "[ERROR] Auto-cleanup failed: %v\n", cleanupErr)
		}
	}

	// Steam config-level error (non-fatal but should alert the user).
	if result.SteamConfigError != "" {
		if cfg.UsePushover && cfg.PushoverOnError && cfg.PushoverToken != "" && cfg.PushoverUser != "" {
			msg := fmt.Sprintf("[Steam] Config error: %s", result.SteamConfigError)
			fmt.Fprintf(w, "[Pushover] Steam config error notification: ENABLED — sending\n")
			sendPushover(cfg.PushoverToken, cfg.PushoverUser, msg, cfg.PushoverSound)
		}
		if status == "Success" {
			status = fmt.Sprintf("Success (Steam warning: %s)", result.SteamConfigError)
		}
	}
	if result.SteamWarning != "" && status == "Success" {
		status = fmt.Sprintf("Success (Steam warning: %s)", result.SteamWarning)
	}
	finishRun(runTime, status, changes, stats)

	if cleanupErr != nil && cfg.UsePushover && cfg.PushoverOnError && cfg.PushoverToken != "" && cfg.PushoverUser != "" {
		fmt.Fprintf(w, "[Pushover] Auto-cleanup failed — sending failure reason\n")
		sendPushover(cfg.PushoverToken, cfg.PushoverUser, fmt.Sprintf("Auto-cleanup failed: %v", cleanupErr), cfg.PushoverSound)
	}

	// Log Pushover decisions and send — written to w so they appear in the log file.
	if syncErr != nil {
		if cfg.UsePushover && cfg.PushoverOnError && cfg.PushoverToken != "" && cfg.PushoverUser != "" {
			msg := fmt.Sprintf("Sync failed: %v", syncErr)
			fmt.Fprintf(w, "[Pushover] Error notification: ENABLED — sending failure reason\n")
			sendPushover(cfg.PushoverToken, cfg.PushoverUser, msg, cfg.PushoverSound)
		} else if cfg.UsePushover && cfg.PushoverOnError {
			fmt.Fprintf(w, "[Pushover] Error notification: ENABLED but credentials missing — skipped\n")
		} else {
			fmt.Fprintf(w, "[Pushover] Error notification: DISABLED\n")
		}
	} else if cfg.UsePushover && cfg.PushoverToken != "" && cfg.PushoverUser != "" {
		totalDeleted := len(result.Deleted) + len(cleanupDeleted)
		fmt.Fprintf(w, "[Pushover] Sync result: %d added, %d updated, %d deleted (%d from auto-cleanup)\n",
			len(result.Added), len(result.Updated), len(result.Deleted), len(cleanupDeleted))

		var notifyAdded, notifyUpdated, notifyDeleted []string
		if cfg.PushoverOnAdded {
			notifyAdded = result.Added
			fmt.Fprintf(w, "[Pushover] Add notifications: ENABLED — %d item(s)\n", len(notifyAdded))
		} else {
			fmt.Fprintf(w, "[Pushover] Add notifications: DISABLED\n")
		}
		if cfg.PushoverOnUpdated {
			notifyUpdated = result.Updated
			fmt.Fprintf(w, "[Pushover] Update notifications: ENABLED — %d item(s)\n", len(notifyUpdated))
		} else {
			fmt.Fprintf(w, "[Pushover] Update notifications: DISABLED\n")
		}
		if cfg.PushoverOnDeleted {
			notifyDeleted = append(result.Deleted, cleanupDeleted...)
			fmt.Fprintf(w, "[Pushover] Delete notifications: ENABLED — %d item(s)\n", len(notifyDeleted))
		} else {
			fmt.Fprintf(w, "[Pushover] Delete notifications: DISABLED (%d item(s) suppressed)\n", totalDeleted)
		}

		if msg := buildPushoverMessage(notifyAdded, notifyUpdated, notifyDeleted); msg != "" {
			fmt.Fprintf(w, "[Pushover] Sending notification\n")
			sendPushover(cfg.PushoverToken, cfg.PushoverUser, msg, cfg.PushoverSound)
		} else {
			fmt.Fprintf(w, "[Pushover] Nothing to send — no items in enabled categories\n")
		}
	} else if cfg.UsePushover {
		fmt.Fprintf(w, "[Pushover] Skipped — token or user key not configured\n")
	}

	fmt.Fprintf(w, "Status: %s\nAdded: %d  Updated: %d  Deleted: %d\n",
		status, len(result.Added), len(result.Updated), len(result.Deleted))
	if logFile != nil {
		logFile.Close()
	}
}

// statusFailed reports whether a run failed. Only the start counts, because a
// warning after "Success" can quote an error.
func statusFailed(status string) bool { return strings.HasPrefix(status, "Error") }

func finishRunOnPanic(runTime time.Time) {
	if p := recover(); p != nil {
		if isRunning() {
			finishRun(runTime, "Error: sync failed unexpectedly. Check the logs for details.", nil, SyncStats{})
		}
		panic(p)
	}
}

// ---- Background scheduler ---------------------------------------------------

func backgroundScheduler() {
	time.Sleep(3 * time.Second)

	cfg, _ := loadConfig()
	if cfg.SyncOnStart {
		logEvent("[Scheduler] Sync on start enabled — triggering immediate sync")
		runSyncJob()
	} else {
		next := time.Now().Add(time.Duration(cfg.RunIntervalHours * float64(time.Hour)))
		setNextRun(next)
		logEvent(fmt.Sprintf("[Scheduler] Next sync scheduled for %s", next.Format("2006-01-02 15:04:05")))
	}

	for {
		cfg, _ = loadConfig()
		interval := time.Duration(cfg.RunIntervalHours * float64(time.Hour))
		waitStart := time.Now()
		next := waitStart.Add(interval)
		setNextRun(next)
		logEvent(fmt.Sprintf("[Scheduler] Next sync scheduled for %s", next.Format("2006-01-02 15:04:05")))

		// Sleep in small increments so a shortened interval can take effect mid-wait.
		for time.Now().Before(next) {
			time.Sleep(30 * time.Second)
			cur, _ := loadConfig()
			curInterval := time.Duration(cur.RunIntervalHours * float64(time.Hour))
			if curInterval > 0 && curInterval < interval {
				interval = curInterval
				next = waitStart.Add(curInterval)
				setNextRun(next)
				if time.Now().After(next) {
					logEvent("[Scheduler] Interval shortened — running sync now")
					break
				}
				logEvent(fmt.Sprintf("[Scheduler] Interval shortened — next sync now %s", next.Format("2006-01-02 15:04:05")))
			}
		}

		runSyncJob()
	}
}

// ---- HTTP routes ------------------------------------------------------------

func registerRoutes(mux *http.ServeMux) {
	// Pages
	mux.HandleFunc("/", handleDashboard)
	mux.HandleFunc("/upcoming", handleUpcoming)
	mux.HandleFunc("/history", handleHistory)
	mux.HandleFunc("/history/clear", handleHistoryClear)
	mux.HandleFunc("/settings", handleSettings)
	mux.HandleFunc("/ignored", handleIgnored)
	mux.HandleFunc("/logs", handleLogs)
	mux.HandleFunc("/logs/download", handleLogsDownload)
	mux.HandleFunc("/logs/clear", handleLogsClear)
	mux.HandleFunc("/about", handleAbout)
	mux.HandleFunc("/run", handleRunNow)
	mux.HandleFunc("/backup", handleBackup)
	mux.HandleFunc("/restore", handleRestore)
	mux.HandleFunc("/login", handleLogin)
	mux.HandleFunc("/logout", handleLogout)
	mux.HandleFunc("/favicon.ico", handleFavicon)
	mux.HandleFunc("/assets/sidebar-logo.png", handleSidebarLogo)
	mux.HandleFunc("/assets/sidebar-logo-v2.png", handleSidebarLogoV2)
	mux.HandleFunc("/assets/about-banner-dark.png", handleAboutBannerDark)
	mux.HandleFunc("/assets/about-banner-light.png", handleAboutBannerLight)
	mux.HandleFunc("/assets/apple-touch-icon.png", servePNG(appleTouchIconData))
	mux.HandleFunc("/assets/icon-192.png", servePNG(icon192Data))
	mux.HandleFunc("/assets/icon-512.png", servePNG(icon512Data))
	mux.HandleFunc("/assets/icon-maskable-512.png", servePNG(iconMaskable512Data))
	mux.HandleFunc("/assets/manifest.webmanifest", handleManifest)
	// iOS also looks for the icon here, without the page's sign-in.
	mux.HandleFunc("/apple-touch-icon.png", servePNG(appleTouchIconData))
	mux.HandleFunc("/apple-touch-icon-precomposed.png", servePNG(appleTouchIconData))

	// Health endpoint — auth-exempt, used by the dashboard monitor
	mux.HandleFunc("/health", apiHealth)
	mux.HandleFunc("/health/feed", apiHealthFeed)

	// JSON API
	mux.HandleFunc("/api/status", apiStatus)
	mux.HandleFunc("/api/source-health", apiSourceHealth)
	mux.HandleFunc("/api/run", apiRun)
	mux.HandleFunc("/api/cleanup", apiCleanup)
	mux.HandleFunc("/api/cleanup/target", apiCleanupTarget)
	mux.HandleFunc("/api/cleanup/status", apiCleanupStatus)
	mux.HandleFunc("/api/settings/save", apiSettingsSave)
	mux.HandleFunc("/api/settings/calendar-targets", apiCalendarTargetsSave)
	mux.HandleFunc("/api/settings/version", apiSettingsVersion)
	mux.HandleFunc("/api/restart", apiRestart)
	mux.HandleFunc("/api/ignored/save", apiIgnoredSave)
	mux.HandleFunc("/api/sonarr-shows", apiSonarrShows)
	mux.HandleFunc("/api/upcoming", apiUpcoming)
	mux.HandleFunc("/api/test/radarr", apiTestRadarr)
	mux.HandleFunc("/api/test/sonarr", apiTestSonarr)
	mux.HandleFunc("/api/test/steam", apiTestSteam)
	mux.HandleFunc("/api/test/pushover", apiTestPushover)
	mux.HandleFunc("/api/test/calendar", apiTestCalendar)
	mux.HandleFunc("/api/stop", apiStop)
	mux.HandleFunc("/api/update/status", apiUpdateStatus)
	mux.HandleFunc("/api/update/check", apiUpdateCheck)
	mux.HandleFunc("/api/update/apply", apiUpdateApply)
	mux.HandleFunc("/api/logs/content", apiLogsContent)
	mux.HandleFunc("/api/preview", apiPreview)
	mux.HandleFunc("/api/preview/status", apiPreviewStatus)
	mux.HandleFunc("/oauth/start", handleOAuthStart)
	mux.HandleFunc("/oauth/callback", handleOAuthCallback)
	mux.HandleFunc("/api/auth/google/status", apiGoogleStatus)
	mux.HandleFunc("/api/auth/google/disconnect", apiGoogleDisconnect)
	mux.HandleFunc("/api/auth/password", apiSetPassword)
	mux.HandleFunc("/api/auth/password/clear", apiClearPassword)
	mux.HandleFunc("/api/calendars", apiCalendars)
}

// ---- Entry point ------------------------------------------------------------

func main() {
	// Parse CLI flags before any file I/O so dataDir is available immediately.
	installFlag := flag.Bool("install", false, "Install Calendarr as a Windows service (Windows only, requires Administrator)")
	uninstallFlag := flag.Bool("uninstall", false, "Uninstall the Calendarr Windows service (Windows only, requires Administrator)")
	dataDirFlag := flag.String("data", "", "Data directory for config, logs, and history (default: current directory)")
	versionFlag := flag.Bool("version", false, "Print the version and exit")
	flag.Parse()
	if *versionFlag {
		fmt.Println(versionLine(appVersion))
		return
	}

	if *dataDirFlag != "" {
		dataDir = *dataDirFlag
	}

	// Service install / uninstall — run and exit, no web server.
	if *installFlag {
		exePath, err := os.Executable()
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
		if err := installService(exePath, *dataDirFlag); err != nil {
			fmt.Fprintln(os.Stderr, "Install failed:", err)
			os.Exit(1)
		}
		fmt.Printf("Service %q installed successfully.\n", serviceName)
		return
	}

	if *uninstallFlag {
		if err := uninstallService(); err != nil {
			fmt.Fprintln(os.Stderr, "Uninstall failed:", err)
			os.Exit(1)
		}
		fmt.Printf("Service %q uninstalled successfully.\n", serviceName)
		return
	}

	// Check if launched by Windows Service Control Manager.
	if runIfWindowsService() {
		return
	}

	// Running from the command line.
	startApp()
}

// versionLine is what --version prints. The updater compares it before it
// installs a download, so its form must not change.
func versionLine(version string) string { return "Calendarr v" + version }

const updateLogFile = "calendarr-update.log"

// reportPreviousUpdate copies the update script's result to the daily log and
// clears up after it.
func reportPreviousUpdate() {
	path := dataPath(updateLogFile)
	if content, err := os.ReadFile(path); err == nil {
		logEvent("[Updater] Previous update result:\n" + strings.TrimSpace(string(content)))
		_ = os.Remove(path)
	}
	removeUpdateLeftovers()
}

// startApp contains all normal startup logic. Called directly from main()
// when running from the command line, or from the Windows service Execute
// handler when running as a service.
func startApp() {
	if dataDir != "" {
		_ = os.MkdirAll(dataDir, 0755)
	}
	_ = os.MkdirAll(dataPath(logsDir), 0755)

	log.SetOutput(logFileWriter{})
	log.SetFlags(log.Ldate | log.Ltime)

	loadTemplates()

	cleanupConfigTmp()
	cleanupHistoryTmp()

	cfg, err := loadConfig()
	if err != nil {
		if os.IsNotExist(err) {
			// First run — write a default config.json so the UI is usable immediately.
			if err := saveConfig(cfg); err != nil {
				logEvent(fmt.Sprintf("[Startup] ERROR: config.json could not be created: %v", err))
			} else {
				logEvent("[Startup] First run — default config.json created")
			}
		} else {
			logEvent(fmt.Sprintf("[Startup] ERROR: config.json could not be read: %v", err))
			fmt.Fprintf(os.Stderr, "WARNING: could not load config.json: %v\n", err)
		}
	}

	// Log startup details — useful for debugging service/path issues.
	dataDirLabel := "(current directory)"
	if dataDir != "" {
		dataDirLabel = dataDir
	}
	bindAddr := listenAddress(cfg)
	logEvent(fmt.Sprintf("[Startup] Calendarr v%s | %s/%s | bind %s:%d | data: %s",
		appVersion, runtime.GOOS, runtime.GOARCH, bindAddr, cfg.WebPort, dataDirLabel))
	if bindAddr != cfg.WebBindAddress {
		logEvent("[Startup] No Web UI password is set, so the web page is open on this computer only. Set one there, then restart.")
	}
	if syncHeld() {
		logEvent("[Startup] Syncing is on hold (" + holdSyncEnv + "). Scheduled syncs, Run Now, and cleanup are blocked.")
	}
	activeWebPort = cfg.WebPort
	activeBindAddress = bindAddr
	loadSessions()

	safeGo(backgroundScheduler)
	safeGo(backgroundUpdateChecker)
	safeGo(sessionSweeper)
	safeGo(func() {
		// The update script is still watching the new version at this point.
		time.Sleep(time.Minute)
		reportPreviousUpdate()
	})

	mux := http.NewServeMux()
	registerRoutes(mux)

	addr := fmt.Sprintf("%s:%d", bindAddr, cfg.WebPort)
	fmt.Printf("%s v%s listening on http://%s\n", appName, appVersion, addr)
	server := &http.Server{
		Addr:              addr,
		Handler:           httpMiddleware(authMiddleware(csrfMiddleware(mux))),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	if err := server.ListenAndServe(); err != nil {
		// A Windows service has no visible stderr, so this must be in the log.
		logEvent(fmt.Sprintf("[Startup] ERROR: The web page could not open on %s, so Calendarr is stopping: %v. If another program uses that port, change web_port in config.json.", addr, err))
		fmt.Fprintln(os.Stderr, "Server error:", err)
		os.Exit(1)
	}
}
