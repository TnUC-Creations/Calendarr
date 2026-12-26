package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"google.golang.org/api/calendar/v3"
)

func postSettings(t *testing.T, form url.Values) map[string]interface{} {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/settings/save", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	apiSettingsSave(rec, req)
	var body map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return body
}

func TestSettingsRejectValuesThatWouldBreakStartup(t *testing.T) {
	startWithPassword(t, "")
	good := url.Values{"web_port": {"5055"}, "run_interval_hours": {"3"}, "radarr_url": {"http://kept"}}
	if body := postSettings(t, good); body["ok"] != true {
		t.Fatalf("good settings refused: %v", body)
	}
	for name, change := range map[string][2]string{
		"port too high":     {"web_port", "80980"},
		"port zero":         {"web_port", "0"},
		"port not a number": {"web_port", "abc"},
		"interval too low":  {"run_interval_hours", "0.1"},
		"interval NaN":      {"run_interval_hours", "NaN"},
		"interval infinite": {"run_interval_hours", "Inf"},
	} {
		form := url.Values{"web_port": {"5055"}, "run_interval_hours": {"3"}, "radarr_url": {"http://lost"}}
		form.Set(change[0], change[1])
		body := postSettings(t, form)
		if msg, _ := body["message"].(string); body["ok"] != false || msg == "" {
			t.Errorf("%s: accepted: %v", name, body)
		}
		cfg, err := loadConfig()
		if err != nil || cfg.WebPort != 5055 || cfg.RunIntervalHours != 3 || cfg.RadarrURL != "http://kept" {
			t.Fatalf("%s: settings changed anyway: port=%d interval=%v url=%s err=%v", name, cfg.WebPort, cfg.RunIntervalHours, cfg.RadarrURL, err)
		}
	}
}

func TestAlreadySavedBadPortDoesNotStopStartup(t *testing.T) {
	startWithPassword(t, "")
	cfg := defaultConfig()
	cfg.WebPort = 80980
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got, _ := loadConfig(); got.WebPort != 5000 {
		t.Fatalf("port = %d, want 5000", got.WebPort)
	}
}

func TestSettingsVersionTracksOnlyUserSettings(t *testing.T) {
	cfg := defaultConfig()
	base := settingsVersion(cfg)
	cfg.LastUpdatePushoverTag = "v9"
	cfg.GoogleRefreshToken = "token"
	cfg.WebUIPasswordHash = "hash"
	if settingsVersion(cfg) != base {
		t.Error("the app's own bookkeeping looks like a settings change")
	}
	changed := cfg
	changed.RadarrURL = "http://elsewhere"
	if settingsVersion(changed) == base {
		t.Error("a changed URL was missed")
	}
	changed = cfg
	changed.CalendarTargets = []CalendarTarget{{ID: "tv"}}
	if settingsVersion(changed) == base {
		t.Error("a changed calendar was missed")
	}
}

func TestSaveReturnsTheVersionThePageWillSee(t *testing.T) {
	startWithPassword(t, "correct horse")
	t.Setenv("CALENDARR_BIND_ADDRESS", "127.0.0.1") // the saved address must not matter here
	body := postSettings(t, url.Values{"web_port": {"5055"}, "run_interval_hours": {"3"}, "web_bind_address": {"0.0.0.0"}})
	rec := httptest.NewRecorder()
	apiSettingsVersion(rec, httptest.NewRequest(http.MethodGet, "/api/settings/version", nil))
	var now map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &now); err != nil {
		t.Fatal(err)
	}
	if now["settings"] == "" || now["settings"] != body["settings_version"] {
		t.Fatalf("saved %v, server now says %v", body["settings_version"], now["settings"])
	}
	if err := saveIgnoredList([]string{"A Show"}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	apiSettingsVersion(rec, httptest.NewRequest(http.MethodGet, "/api/settings/version", nil))
	var later map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &later)
	if later["ignored"] == now["ignored"] || later["settings"] != now["settings"] {
		t.Fatalf("ignored list change not seen on its own: %v -> %v", now, later)
	}
}

func TestRememberMeStaysCheckedAfterWrongPassword(t *testing.T) {
	startWithPassword(t, "correct horse")
	for _, remember := range []bool{true, false} {
		form := url.Values{"password": {"wrong"}}
		if remember {
			form.Set("remember", "1")
		}
		rec, _ := postLogin(t, form)
		if got := strings.Contains(rec.Body.String(), `value="1" checked`); got != remember {
			t.Errorf("remember=%v came back as %v", remember, got)
		}
	}
}

func TestStatusShowsWhichStartAnswered(t *testing.T) {
	rec := httptest.NewRecorder()
	apiStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var body map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["instance"] != instanceID || instanceID == "" {
		t.Fatalf("instance = %v, want %q", body["instance"], instanceID)
	}
}

func TestEventDayHandlesTimedEvents(t *testing.T) {
	for want, start := range map[string]*calendar.EventDateTime{
		"2026-12-26": {Date: "2026-12-26"},
		"2026-12-27": {DateTime: "2026-12-27T20:30:00-07:00"},
		"":           nil,
	} {
		if got := eventDay(start); got != want {
			t.Errorf("eventDay(%+v) = %q, want %q", start, got, want)
		}
	}
}

func TestABlankPortOrIntervalIsNotCalledSaved(t *testing.T) {
	startWithPassword(t, "")
	for _, field := range []string{"web_port", "run_interval_hours"} {
		if body := postSettings(t, url.Values{field: {" "}}); body["ok"] != false {
			t.Errorf("blank %s: %v", field, body)
		}
	}
	if body := postSettings(t, url.Values{"radarr_url": {"http://x"}}); body["ok"] != true {
		t.Errorf("a form without those fields: %v", body)
	}
}

// The save bar used to say "Saved" right under the banner that said otherwise.
func TestARefusedSaveDoesNotReloadAsSaved(t *testing.T) {
	startWithPassword(t, "")
	show := func(category string) string {
		req := httptest.NewRequest(http.MethodGet, "/settings", nil)
		cookie := httptest.NewRecorder()
		setFlash(cookie, category, "The reason")
		req.AddCookie(cookie.Result().Cookies()[0])
		rec := httptest.NewRecorder()
		handleSettings(rec, req)
		body := rec.Body.String()
		if !strings.Contains(body, "The reason") {
			t.Fatalf("no %s banner", category)
		}
		_, rest, _ := strings.Cut(body, `id="settings-save-status"`)
		_, rest, _ = strings.Cut(rest, ">")
		text, _, _ := strings.Cut(rest, "<")
		return text
	}
	if got := show("danger"); got != "" {
		t.Errorf("after a refused save the bar says %q", got)
	}
	if got := show("success"); got != "Saved" {
		t.Errorf("after a good save the bar says %q", got)
	}
}
