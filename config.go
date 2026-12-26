package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// dataDir is the root directory for all data files (config, logs, history, etc.).
// Set by the --data CLI flag; empty means use the current working directory.
var dataDir string

// configMu serializes load-change-save sequences on config.json so simultaneous
// saves cannot lose each other's changes. Plain reads do not need it.
var configMu sync.Mutex

// dataFileMu keeps reads and replacements of data files apart. On Windows a file
// can't be replaced while it is being read, and can't be read while it is being
// replaced.
var dataFileMu sync.RWMutex

func readDataFile(rel string) ([]byte, error) {
	dataFileMu.RLock()
	defer dataFileMu.RUnlock()
	return os.ReadFile(dataPath(rel))
}

// writeDataFile replaces a file in one step, so readers see the old or the new
// content and a crash can't leave half a file.
func writeDataFile(rel string, data []byte) error {
	dataFileMu.Lock()
	defer dataFileMu.Unlock()
	target := dataPath(rel)
	tmp := target + ".tmp"
	err := os.WriteFile(tmp, data, 0600)
	if err == nil {
		err = os.Rename(tmp, target)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// dataPath joins rel to dataDir. Absolute paths are returned unchanged.
func dataPath(rel string) string {
	if filepath.IsAbs(rel) || dataDir == "" {
		return rel
	}
	return filepath.Join(dataDir, rel)
}

// sanitizedIgnoredShowsFile constrains the ignored shows filename to a single
// safe basename inside the data directory. It rejects absolute paths, traversal
// segments, and any embedded path separator. Anything suspicious falls back to
// the default name.
func sanitizedIgnoredShowsFile(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "ignored_shows.json"
	}
	if filepath.IsAbs(name) || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "ignored_shows.json"
	}
	cleaned := filepath.Clean(name)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "..") {
		return "ignored_shows.json"
	}
	return cleaned
}

// Config mirrors config.json exactly. Bool fields default to true via defaultConfig()
// so that missing keys in an existing config.json are handled gracefully.
type Config struct {
	UseRadarr    bool   `json:"use_radarr"`
	RadarrURL    string `json:"radarr_url"`
	RadarrAPIKey string `json:"radarr_api_key"`

	UseSonarr    bool   `json:"use_sonarr"`
	SonarrURL    string `json:"sonarr_url"`
	SonarrAPIKey string `json:"sonarr_api_key"`

	UseSteam      bool   `json:"use_steam"`
	SteamID       string `json:"steam_id"`
	SteamAPIKey   string `json:"steam_api_key,omitempty"`
	SteamTemplate string `json:"steam_template"`
	SteamMaxGames int    `json:"steam_max_games"`

	RadarrTheaterDayOffset int  `json:"radarr_theater_day_offset"`
	RadarrDigitalDayOffset int  `json:"radarr_digital_day_offset"`
	SonarrDayOffset        int  `json:"sonarr_day_offset"`
	RadarrTrackTheater     bool `json:"radarr_track_theater"`
	RadarrTrackDigital     bool `json:"radarr_track_digital"`

	CalendarID         string           `json:"calendar_id"`
	CalendarTargets    []CalendarTarget `json:"calendar_targets"`
	GoogleRefreshToken string           `json:"google_refresh_token"`

	PushoverToken         string `json:"pushover_app_token"`
	PushoverUser          string `json:"pushover_user_key"`
	PushoverSound         string `json:"pushover_sound"`
	UsePushover           bool   `json:"use_pushover"`
	PushoverOnAdded       bool   `json:"pushover_on_added"`
	PushoverOnUpdated     bool   `json:"pushover_on_updated"`
	PushoverOnDeleted     bool   `json:"pushover_on_deleted"`
	PushoverOnError       bool   `json:"pushover_on_error"`
	PushoverOnUpdate      bool   `json:"pushover_on_update_available"`
	LastUpdatePushoverTag string `json:"last_update_pushover_tag"`

	RunIntervalHours float64 `json:"run_interval_hours"`
	WebPort          int     `json:"web_port"`
	WebBindAddress   string  `json:"web_bind_address"`
	SyncOnStart      bool    `json:"sync_on_start"`
	ServiceName      string  `json:"service_name"`

	IgnoredShowsFile     string `json:"ignored_shows_file"`
	MovieTheaterTemplate string `json:"movie_theater_template"`
	MovieDigitalTemplate string `json:"movie_digital_template"`
	EpisodeTemplate      string `json:"episode_template"`

	MaxLogFiles        int    `json:"max_log_files"`
	MaxHistoryEntries  int    `json:"max_history_entries"`
	AutoCleanupPast    bool   `json:"auto_cleanup_past"`
	PublicHealthFeed   bool   `json:"public_health_feed"`
	DetailedHealthFeed bool   `json:"detailed_health_feed"`
	HealthFeedToken    string `json:"health_feed_token"`

	WebUIPasswordHash string `json:"web_ui_password_hash"`
}

const maxCalendarTargets = 5

type CalendarTarget struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	RadarrEnabled bool   `json:"radarr_enabled"`
	SonarrEnabled bool   `json:"sonarr_enabled"`
	SteamEnabled  bool   `json:"steam_enabled"`
	RadarrColorID string `json:"radarr_color_id"`
	SonarrColorID string `json:"sonarr_color_id"`
	SteamColorID  string `json:"steam_color_id"`
}

func defaultConfig() Config {
	return Config{
		UseRadarr:            true,
		RadarrURL:            "http://localhost:7878/api/v3",
		UseSonarr:            true,
		SonarrURL:            "http://localhost:8989/api/v3",
		RadarrTrackTheater:   true,
		RadarrTrackDigital:   true,
		UsePushover:          true,
		PushoverSound:        "intermission",
		PushoverOnAdded:      true,
		PushoverOnUpdated:    true,
		PushoverOnDeleted:    false,
		SyncOnStart:          false,
		RunIntervalHours:     6,
		WebPort:              5000,
		WebBindAddress:       "127.0.0.1",
		IgnoredShowsFile:     "ignored_shows.json",
		MovieTheaterTemplate: "{title} Theater Release",
		MovieDigitalTemplate: "{title} Digital Release",
		EpisodeTemplate:      "{title} S{season:02d}E{episode:02d}",
		SteamTemplate:        "{title} - Steam Release",
		SteamMaxGames:        500,
		MaxLogFiles:          30,
		MaxHistoryEntries:    2000,
	}
}

func normalizeCalendarTargets(cfg *Config) {
	seen := make(map[string]struct{})
	targets := make([]CalendarTarget, 0, maxCalendarTargets)
	for _, t := range cfg.CalendarTargets {
		t.ID = strings.TrimSpace(t.ID)
		t.Name = strings.TrimSpace(t.Name)
		t.RadarrColorID = normalizeCalendarColorID(t.RadarrColorID)
		t.SonarrColorID = normalizeCalendarColorID(t.SonarrColorID)
		t.SteamColorID = normalizeCalendarColorID(t.SteamColorID)
		if t.ID == "" {
			continue
		}
		key := strings.ToLower(t.ID)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		targets = append(targets, t)
		if len(targets) == maxCalendarTargets {
			break
		}
	}
	if len(targets) == 0 {
		id := strings.TrimSpace(cfg.CalendarID)
		if id == "" {
			id = "primary"
		}
		targets = append(targets, CalendarTarget{
			ID:            id,
			RadarrEnabled: cfg.UseRadarr,
			SonarrEnabled: cfg.UseSonarr,
			SteamEnabled:  cfg.UseSteam,
		})
	}
	if cfg.UseSteam {
		hasSteamTarget := false
		for _, target := range targets {
			if target.SteamEnabled {
				hasSteamTarget = true
				break
			}
		}
		if !hasSteamTarget {
			targets[0].SteamEnabled = true
		}
	}
	cfg.CalendarTargets = targets
	cfg.CalendarID = targets[0].ID
}

func normalizeCalendarColorID(id string) string {
	id = strings.TrimSpace(id)
	switch id {
	case "", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11":
		return id
	default:
		return ""
	}
}

func calendarTargets(cfg Config) []CalendarTarget {
	normalizeCalendarTargets(&cfg)
	return cfg.CalendarTargets
}

func calendarTargetsForSource(targets []CalendarTarget, source string) []CalendarTarget {
	filtered := make([]CalendarTarget, 0, len(targets))
	for _, target := range targets {
		switch source {
		case "radarr":
			if target.RadarrEnabled {
				filtered = append(filtered, target)
			}
		case "sonarr":
			if target.SonarrEnabled {
				filtered = append(filtered, target)
			}
		case "steam":
			if target.SteamEnabled {
				filtered = append(filtered, target)
			}
		}
	}
	return filtered
}

// normalizeLoadedConfig clamps zero / out-of-range values and applies the
// same defaults that loadConfig would apply on a fresh read. Used both by
// loadConfig and by handleRestore so a restored backup is shaped exactly
// like a freshly-loaded config.
func normalizeLoadedConfig(cfg *Config) {
	if cfg.RunIntervalHours <= 0 {
		cfg.RunIntervalHours = 6
	}
	if cfg.RunIntervalHours > maxRunIntervalHours {
		cfg.RunIntervalHours = maxRunIntervalHours
	}
	if !validWebPort(cfg.WebPort) {
		cfg.WebPort = 5000
	}
	cfg.WebBindAddress = normalizeWebBindAddress(cfg.WebBindAddress)
	cfg.IgnoredShowsFile = sanitizedIgnoredShowsFile(cfg.IgnoredShowsFile)
	if cfg.MovieTheaterTemplate == "" {
		cfg.MovieTheaterTemplate = "{title} Theater Release"
	}
	if cfg.MovieDigitalTemplate == "" {
		cfg.MovieDigitalTemplate = "{title} Digital Release"
	}
	if cfg.EpisodeTemplate == "" {
		cfg.EpisodeTemplate = "{title} S{season:02d}E{episode:02d}"
	}
	if cfg.MaxLogFiles <= 0 {
		cfg.MaxLogFiles = 30
	}
	if cfg.MaxHistoryEntries <= 0 {
		cfg.MaxHistoryEntries = 2000
	}
	if cfg.SteamTemplate == "" {
		cfg.SteamTemplate = "{title} - Steam Release"
	}
	if cfg.SteamMaxGames <= 0 || cfg.SteamMaxGames > 500 {
		cfg.SteamMaxGames = 500
	}
	cfg.SteamID = strings.TrimSpace(cfg.SteamID)
	cfg.SteamAPIKey = ""
	normalizeCalendarTargets(cfg)
}

// loadConfig reads config.json on top of defaults so missing bool keys stay true.
func loadConfig() (cfg Config, err error) {
	// Runs on every return path, so a missing or damaged file is covered too.
	defer func() { applyBindAddressOverride(&cfg) }()
	cfg = defaultConfig()
	data, err := readDataFile(configFile)
	if err != nil {
		return cfg, err
	}
	// Some Windows editors put a byte order mark first.
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &cfg); err != nil {
		return cfg, err
	}
	normalizeLoadedConfig(&cfg)
	return cfg, nil
}

func saveConfig(cfg Config) error {
	configMu.Lock()
	defer configMu.Unlock()
	return saveConfigLocked(cfg)
}

// saveConfigLocked performs the actual write. Caller MUST already hold configMu.
// Writes go to a sibling .tmp file and are renamed into place so a crash mid-write
// cannot corrupt the active config.
func saveConfigLocked(cfg Config) error {
	if bindAddressFixed() {
		cfg.WebBindAddress = savedBindAddress()
	}
	cfg.WebBindAddress = normalizeWebBindAddress(cfg.WebBindAddress)
	cfg.IgnoredShowsFile = sanitizedIgnoredShowsFile(cfg.IgnoredShowsFile)
	cfg.SteamAPIKey = ""
	normalizeCalendarTargets(&cfg)
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeDataFile(configFile, data)
}

// mutateConfig is the safe load-modify-save primitive for any endpoint that
// changes settings. It holds configMu across the read and the write so two
// simultaneous mutators cannot lose each other's changes. Errors from fn or
// from the save propagate to the caller unchanged.
func mutateConfig(fn func(*Config) error) error {
	configMu.Lock()
	defer configMu.Unlock()
	cfg, err := loadConfig()
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := fn(&cfg); err != nil {
		return err
	}
	return saveConfigLocked(cfg)
}

// cleanupConfigTmp removes a leftover config.json.tmp from a crash mid-rename
// during a previous run. Called once at startup.
func cleanupConfigTmp() {
	tmp := dataPath(configFile) + ".tmp"
	if _, err := os.Stat(tmp); err == nil {
		_ = os.Remove(tmp)
	}
}

// maxRunIntervalHours is one year. A far larger value would overflow and make
// syncs run without a pause.
const maxRunIntervalHours = 8760

func validWebPort(port int) bool { return port >= 1 && port <= 65535 }

func normalizeWebBindAddress(addr string) string {
	addr = strings.TrimSpace(addr)
	switch addr {
	case "0.0.0.0", "::":
		return "0.0.0.0"
	case "", "localhost", "127.0.0.1":
		return "127.0.0.1"
	default:
		return "127.0.0.1"
	}
}
