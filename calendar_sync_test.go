package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"
)

// fakeCalendar stands in for Google Calendar, so real syncs can run in tests.
type fakeCalendar struct {
	mu     sync.Mutex
	events map[string]*calendar.Event
	nextID int
	lists  int
	gone   string // deleting an event whose title starts with this answers 410
	refuse string // adding an event whose title contains this answers 403
}

func (f *fakeCalendar) add(summary, date, description string) *calendar.Event {
	f.nextID++
	ev := allDayCalendarEvent(summary, description, date, "")
	ev.Id = fmt.Sprintf("e%04d", f.nextID)
	f.events[ev.Id] = ev
	return ev
}

func (f *fakeCalendar) titles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, ev := range f.events {
		out = append(out, ev.Summary)
	}
	sort.Strings(out)
	return out
}

func (f *fakeCalendar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	fail := func(code int) {
		w.WriteHeader(code)
		fmt.Fprintf(w, `{"error":{"code":%d,"message":"refused"}}`, code)
	}
	_, id, _ := strings.Cut(r.URL.Path, "/events/")
	var ev calendar.Event
	if r.Method == http.MethodPost || r.Method == http.MethodPut {
		_ = json.NewDecoder(r.Body).Decode(&ev)
	}
	switch {
	case !strings.Contains(r.URL.Path, "/events"):
		_, _ = io.WriteString(w, `{"id":"primary","summary":"Home"}`)
	case r.Method == http.MethodGet:
		f.lists++
		items := []*calendar.Event{}
		for _, e := range f.events {
			start := e.Start.Date
			if start == "" {
				start = e.Start.DateTime[:10]
			}
			if m := r.URL.Query().Get("timeMax"); m != "" && start >= m[:10] {
				continue
			}
			if m := r.URL.Query().Get("timeMin"); m != "" && start < m[:10] {
				continue
			}
			items = append(items, e)
		}
		sort.Slice(items, func(i, j int) bool { return items[i].Id < items[j].Id })
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": items})
	case r.Method == http.MethodPost:
		if f.refuse != "" && strings.Contains(ev.Summary, f.refuse) {
			fail(http.StatusForbidden)
			return
		}
		f.nextID++
		ev.Id = fmt.Sprintf("e%04d", f.nextID)
		f.events[ev.Id] = &ev
		_ = json.NewEncoder(w).Encode(ev)
	case r.Method == http.MethodPut:
		ev.Id = id
		f.events[id] = &ev
		_ = json.NewEncoder(w).Encode(ev)
	case r.Method == http.MethodDelete:
		if e := f.events[id]; e == nil || (f.gone != "" && strings.HasPrefix(e.Summary, f.gone)) {
			fail(http.StatusGone)
			return
		}
		delete(f.events, id)
		w.WriteHeader(http.StatusNoContent)
	}
}

type fakeSources struct{ movies, series, episodes string }

func day(n int) string { return time.Now().AddDate(0, 0, n).Format("2006-01-02") }

// syncSetup starts a fake calendar, Radarr and Sonarr.
func syncSetup(t *testing.T, src *fakeSources, change func(*Config)) (*fakeCalendar, Config) {
	t.Helper()
	startWithPassword(t, "")
	_ = os.MkdirAll(dataPath(logsDir), 0755)
	f := &fakeCalendar{events: map[string]*calendar.Event{}}
	google := httptest.NewServer(f)
	t.Cleanup(google.Close)
	old := calendarOptions
	calendarOptions = func(Config) []option.ClientOption {
		return []option.ClientOption{option.WithEndpoint(google.URL + "/"), option.WithoutAuthentication()}
	}
	t.Cleanup(func() { calendarOptions = old })
	arr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := map[string]string{"/movie": src.movies, "/series": src.series, "/calendar": src.episodes}[r.URL.Path]
		if answer == "" {
			answer = "[]"
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(arr.Close)
	cfg := defaultConfig()
	cfg.UsePushover = false
	cfg.GoogleRefreshToken = "test"
	cfg.RadarrURL, cfg.SonarrURL = arr.URL, arr.URL
	cfg.CalendarTargets = []CalendarTarget{{ID: "primary", RadarrEnabled: true, SonarrEnabled: true, SteamEnabled: true}}
	if change != nil {
		change(&cfg)
	}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	return f, cfg
}

func syncOnce(t *testing.T, cfg Config, dryRun bool) SyncResult {
	t.Helper()
	res, err := runSync(cfg, io.Discard, dryRun)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func wantTitles(t *testing.T, f *fakeCalendar, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	sort.Strings(want)
	if got := f.titles(); !reflect.DeepEqual(got, want) {
		t.Errorf("calendar has %q, want %q", got, want)
	}
}

func episodeJSON(season, episode, inDays int) string {
	at := time.Now().Add(time.Duration(inDays) * 24 * time.Hour)
	return fmt.Sprintf(`{"seriesId":1,"seasonNumber":%d,"episodeNumber":%d,"airDate":%q,"airDateUtc":%q}`,
		season, episode, at.Format("2006-01-02"), at.UTC().Format("2006-01-02T15:04:05Z"))
}

func TestIgnoringAShowRemovesLongEpisodeNumbers(t *testing.T) {
	src := &fakeSources{series: `[{"id":1,"title":"Daily"}]`,
		episodes: "[" + episodeJSON(31, 99, 3) + "," + episodeJSON(31, 100, 4) + "," + episodeJSON(2026, 5, 5) + "]"}
	f, cfg := syncSetup(t, src, nil)
	syncOnce(t, cfg, false)
	wantTitles(t, f, "Daily S31E99", "Daily S31E100", "Daily S2026E05")
	if err := saveIgnoredList([]string{"Daily"}); err != nil {
		t.Fatal(err)
	}
	syncOnce(t, cfg, false)
	wantTitles(t, f)
}

func TestIgnoredCleanupReadsEachCalendarOnce(t *testing.T) {
	f, cfg := syncSetup(t, &fakeSources{}, nil)
	names := []string{}
	for i := 0; i < 40; i++ {
		names = append(names, fmt.Sprintf("Show %d", i))
		f.add(fmt.Sprintf("Show %d S01E02", i), day(5), "")
	}
	f.add("Show 1 Extra S01E02", day(5), "") // a different show
	f.add("Dentist", day(5), "")
	if err := saveIgnoredList(names); err != nil {
		t.Fatal(err)
	}
	res := syncOnce(t, cfg, false)
	wantTitles(t, f, "Show 1 Extra S01E02", "Dentist")
	if len(res.Deleted) != 40 {
		t.Errorf("reported %d deletions, want 40", len(res.Deleted))
	}
	if f.lists > 5 {
		t.Errorf("read the calendar %d times", f.lists)
	}
}

func TestPersonalTimedEventsAreNeverCleanedUp(t *testing.T) {
	f, cfg := syncSetup(t, &fakeSources{}, nil)
	for _, s := range []string{"Severance S02E10", "Premiere party Theater Release"} {
		ev := f.add(s, day(-3), "")
		ev.Start = &calendar.EventDateTime{DateTime: day(-3) + "T20:00:00-07:00"}
		ev.End = &calendar.EventDateTime{DateTime: day(-3) + "T21:00:00-07:00"}
	}
	f.add("Old Show S01E01", day(-3), "")
	if err := saveIgnoredList([]string{"Severance"}); err != nil {
		t.Fatal(err)
	}
	syncOnce(t, cfg, false)
	if _, err := runCleanup(cfg, "all"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := cleanupTargetCalendar(cfg, "primary", "all", nil); err != nil {
		t.Fatal(err)
	}
	wantTitles(t, f, "Severance S02E10", "Premiere party Theater Release")
}

// Events that auto-cleanup would remove again must not be added.
func TestPastEventsAreNotAddedOnEverySync(t *testing.T) {
	src := &fakeSources{series: `[{"id":1,"title":"Show"}]`, episodes: "[" + episodeJSON(1, 2, 1) + "]"}
	f, _ := syncSetup(t, src, func(c *Config) {
		c.AutoCleanupPast = true
		c.SonarrDayOffset = -3
		c.UseSteam = true
		c.SteamID = "76561198000000000"
	})
	fakeSteam(t, http.StatusOK, "Old Game", "Feb 25, 2022")
	for i := 1; i <= 2; i++ {
		syncWorker()
		if s := getAppState(); s.LastRunStats != (SyncStats{}) || s.LastRunStatus != "Success" {
			t.Errorf("sync %d: %s %+v", i, s.LastRunStatus, s.LastRunStats)
		}
	}
	wantTitles(t, f)
}

func fakeSteam(t *testing.T, wishlistStatus int, name, date string) {
	t.Helper()
	oldWishlist, oldDetail := newSteamWishlistHTTPClient, newSteamDetailHTTPClient
	t.Cleanup(func() { newSteamWishlistHTTPClient, newSteamDetailHTTPClient = oldWishlist, oldDetail })
	answer := func(status int, body string) func() *http.Client {
		return func() *http.Client {
			return &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
		}
	}
	newSteamWishlistHTTPClient = answer(wishlistStatus, `{"response":{"items":[{"appid":10}]}}`)
	newSteamDetailHTTPClient = answer(http.StatusOK, fmt.Sprintf(`{"10":{"success":true,"data":{"name":%q,"release_date":{"coming_soon":true,"date":%q}}}}`, name, date))
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSteamFailuresShowInTheStatus(t *testing.T) {
	f, _ := syncSetup(t, &fakeSources{}, func(c *Config) { c.UseSteam = true; c.SteamID = "76561198000000000" })
	inAMonth := time.Now().AddDate(0, 1, 0).Format("Jan 2, 2006")
	fakeSteam(t, http.StatusOK, "Game", inAMonth)
	f.refuse = "Steam"
	syncWorker()
	if s := getAppState().LastRunStatus; !strings.Contains(s, "Steam warning") {
		t.Errorf("Google refused the event, status = %q", s)
	}
	recordSyncOutcome()
	if loadSyncOutcome().Failed {
		t.Error("a Steam warning should not count as a failed sync")
	}
	fakeSteam(t, http.StatusInternalServerError, "Game", inAMonth)
	syncWorker()
	if s := getAppState().LastRunStatus; !strings.Contains(s, "Steam warning") {
		t.Errorf("Steam answered 500, status = %q", s)
	}
}

func TestLongestMatchingTemplateWins(t *testing.T) {
	src := &fakeSources{movies: fmt.Sprintf(`[{"title":"Dune","digitalRelease":%q}]`, day(20))}
	f, cfg := syncSetup(t, src, func(c *Config) {
		c.MovieTheaterTemplate = "{title} Release"
		c.RadarrTrackTheater = false
	})
	f.add("Game - Steam Release", day(9), "Steam App ID: 77")
	f.add("Alien Digital Release", day(-9), "")
	f.add("Heat Release", day(9), "")
	syncOnce(t, cfg, false)
	wantTitles(t, f, "Dune Digital Release", "Alien Digital Release", "Game - Steam Release")
}

func TestAnEventThatIsAlreadyGoneIsNotAnError(t *testing.T) {
	f, cfg := syncSetup(t, &fakeSources{}, func(c *Config) { c.AutoCleanupPast = true })
	f.gone = "A"
	f.add("A S01E01", day(-5), "")
	f.add("B S01E01", day(-4), "")
	if _, err := runCleanup(cfg, "past"); err != nil {
		t.Error(err)
	}
	wantTitles(t, f, "A S01E01") // the fake keeps it, Google would not
}

func TestPreviewCountsEachRemovalOnce(t *testing.T) {
	f, cfg := syncSetup(t, &fakeSources{}, func(c *Config) { c.AutoCleanupPast = true })
	f.add("Foo S01E01", day(-5), "")
	f.add("Bar S01E01", day(-5), "")
	if err := saveIgnoredList([]string{"Foo"}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	apiPreview(rec, httptest.NewRequest(http.MethodPost, "/api/preview", nil))
	for i := 0; i < 200 && !getPreviewState().Done; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if s := getPreviewState(); s.Result == nil || len(s.Result.Deleted) != 2 {
		t.Errorf("preview = %+v, error %q", s.Result, s.Error)
	}
	wantTitles(t, f, "Foo S01E01", "Bar S01E01")
	_ = cfg
}

func TestColorChangeIsNotCalledADateChange(t *testing.T) {
	src := &fakeSources{movies: fmt.Sprintf(`[{"title":"Dune","inCinemas":%q}]`, day(20))}
	f, cfg := syncSetup(t, src, nil)
	syncOnce(t, cfg, false)
	cfg.CalendarTargets[0].RadarrColorID = "5"
	if res := syncOnce(t, cfg, false); len(res.Updated) != 1 || strings.Contains(res.Updated[0], "date") {
		t.Errorf("updated = %q", res.Updated)
	}
	src.movies = fmt.Sprintf(`[{"title":"Dune","inCinemas":%q}]`, day(21))
	if res := syncOnce(t, cfg, false); len(res.Updated) != 1 || !strings.Contains(res.Updated[0], "date changed to "+day(21)) {
		t.Errorf("updated = %q", res.Updated)
	}
	wantTitles(t, f, "Dune Theater Release")
}

// "Today" is the local day. In the evening west of London the UTC day is already
// tomorrow, and tomorrow's releases were left out.
func TestTomorrowsMoviesAreAddedInEveryTimeZone(t *testing.T) {
	old := time.Local
	t.Cleanup(func() { time.Local = old })
	for _, hours := range []int{-12, -7, 0, 9, 14} {
		time.Local = time.FixedZone("test", hours*3600)
		src := &fakeSources{movies: fmt.Sprintf(`[{"title":"Today","inCinemas":%q},{"title":"Tomorrow","inCinemas":%q}]`, day(0), day(1))}
		f, cfg := syncSetup(t, src, nil)
		syncOnce(t, cfg, false)
		wantTitles(t, f, "Tomorrow Theater Release")
	}
}

func TestDamagedIgnoredListStopsTheSync(t *testing.T) {
	src := &fakeSources{series: `[{"id":1,"title":"Daily"}]`, episodes: "[" + episodeJSON(1, 2, 3) + "]"}
	f, cfg := syncSetup(t, src, nil)
	if err := saveIgnoredList([]string{"Daily", "Other"}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(dataPath(cfg.IgnoredShowsFile))
	_ = os.WriteFile(dataPath(cfg.IgnoredShowsFile), data[:len(data)-4], 0600)
	if _, err := runSync(cfg, io.Discard, false); err == nil {
		t.Error("synced without knowing what to ignore")
	}
	wantTitles(t, f)
	_ = os.WriteFile(dataPath(cfg.IgnoredShowsFile), []byte("# old format\nDaily\n"), 0600)
	syncOnce(t, cfg, false)
	wantTitles(t, f)
}

func TestIgnoredSaveNeedsAList(t *testing.T) {
	syncSetup(t, &fakeSources{}, nil)
	_ = saveIgnoredList([]string{"Daily"})
	for body, left := range map[string]int{`{}`: 1, `{"shows":null}`: 1} {
		rec := httptest.NewRecorder()
		apiIgnoredSave(rec, httptest.NewRequest(http.MethodPost, "/api/ignored/save", strings.NewReader(body)))
		if n := len(loadIgnoredList()); n != left || strings.Contains(rec.Body.String(), `"ok":true`) {
			t.Errorf("%s: %d shows left, answer %s", body, n, rec.Body)
		}
	}
	apiIgnoredSave(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/ignored/save", strings.NewReader(`{"shows":[]}`)))
	if n := len(loadIgnoredList()); n != 0 {
		t.Errorf("an empty list left %d shows", n)
	}
}

func TestTemplatesCalendarrCouldNotRecognise(t *testing.T) {
	startWithPassword(t, "")
	base := map[string]string{"web_port": "5000", "run_interval_hours": "6", "movie_theater_template": "{title} Theater Release",
		"movie_digital_template": "{title} Digital Release", "episode_template": "{title} S{season:02d}E{episode:02d}", "steam_template": "{title} - Steam Release"}
	save := func(field, value string) bool {
		form := map[string][]string{}
		for k, v := range base {
			form[k] = []string{v}
		}
		form[field] = []string{value}
		return postSettings(t, form)["ok"] == true
	}
	for _, tc := range []struct {
		field, value string
		ok           bool
	}{
		{"episode_template", "TV: {title} S{season:02d}E{episode:02d}", true},
		{"episode_template", "{title} {season:02d}x{episode:02d}", false},
		{"episode_template", "{title} S{season}E{episode}", false},
		{"episode_template", "S{season:02d}E{episode:02d}", false},
		{"movie_theater_template", "{title} in cinemas", true},
		{"movie_theater_template", "In cinemas: {title}", false},
		{"movie_theater_template", "{title} Digital Release", false},
		{"steam_template", "{title}", false},
	} {
		if got := save(tc.field, tc.value); got != tc.ok {
			t.Errorf("%s = %q: saved %v, want %v", tc.field, tc.value, got, tc.ok)
		}
	}
	// A template saved by an older version must not block other settings.
	_ = mutateConfig(func(c *Config) error { c.EpisodeTemplate = "{title} {season:02d}x{episode:02d}"; return nil })
	if !save("episode_template", "{title} {season:02d}x{episode:02d}") {
		t.Error("an existing template blocks saving")
	}
}
