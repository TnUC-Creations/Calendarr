package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const lanVisitor = "192.168.1.50:1"

// visit sends a request through the whole server, as a browser elsewhere would.
func visit(method, target, remote, contentType string, body io.Reader, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, body)
	req.RemoteAddr = remote
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	mux := http.NewServeMux()
	registerRoutes(mux)
	rec := httptest.NewRecorder()
	httpMiddleware(authMiddleware(csrfMiddleware(mux))).ServeHTTP(rec, req)
	return rec
}

// openToLAN sets up a server that listens on the network with a password.
func openToLAN(t *testing.T) {
	t.Helper()
	startWithPassword(t, "correct horse")
	_ = os.MkdirAll(dataPath(logsDir), 0755)
	if err := mutateConfig(func(c *Config) error {
		c.WebBindAddress = "0.0.0.0"
		c.GoogleRefreshToken = "GOOGLE-SECRET"
		c.RadarrAPIKey = "RADARR-SECRET"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	activeBindAddress = "0.0.0.0"
	t.Cleanup(func() { activeBindAddress = "" })
}

func assertClosed(t *testing.T, when string) {
	t.Helper()
	for _, p := range []string{"/", "/settings", "/backup", "/history", "/api/status", "/login"} {
		rec := visit(http.MethodGet, p, lanVisitor, "", nil)
		body := rec.Body.String()
		if p != "/login" && rec.Code == http.StatusOK {
			t.Errorf("%s: %s opened without signing in", when, p)
		}
		if strings.Contains(body, `name="new_password"`) {
			t.Errorf("%s: %s offers to set a new password", when, p)
		}
	}
	form := url.Values{csrfFieldName: {csrfToken}, "new_password": {"attacker1"}, "confirm_password": {"attacker1"}}
	visit(http.MethodPost, "/login", lanVisitor, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if data, _ := os.ReadFile(dataPath(configFile)); len(data) > 0 {
		var c Config
		_ = json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &c)
		if checkPassword(c.WebUIPasswordHash, "attacker1") {
			t.Errorf("%s: a visitor set their own password", when)
		}
	}
}

func TestUnreadableSettingsNeverOpenThePage(t *testing.T) {
	openToLAN(t)
	good, _ := os.ReadFile(dataPath(configFile))
	for name, data := range map[string][]byte{
		"stray comma": bytes.Replace(good, []byte("\n}"), []byte(",\n}"), 1),
		"cut off":     good[:len(good)/2],
		"empty":       {},
	} {
		_ = os.WriteFile(dataPath(configFile), data, 0600)
		assertClosed(t, name)
		if rec := visit(http.MethodGet, "/", lanVisitor, "", nil); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: status %d, want 503", name, rec.Code)
		}
		if got, _ := os.ReadFile(dataPath(configFile)); !bytes.Equal(got, data) {
			t.Errorf("%s: the damaged file was changed", name)
		}
	}
	_ = os.Remove(dataPath(configFile))
	assertClosed(t, "deleted")
	if rec := visit(http.MethodGet, "/health", lanVisitor, "", nil); rec.Code == http.StatusServiceUnavailable {
		t.Errorf("/health = %d, it should not depend on the settings", rec.Code)
	}
}

func TestSettingsSavedByNotepadStillLoad(t *testing.T) {
	openToLAN(t)
	good, _ := os.ReadFile(dataPath(configFile))
	_ = os.WriteFile(dataPath(configFile), append([]byte("\xef\xbb\xbf"), good...), 0600)
	cfg, err := loadConfig()
	if err != nil || cfg.RadarrAPIKey != "RADARR-SECRET" {
		t.Fatalf("err = %v, key = %q", err, cfg.RadarrAPIKey)
	}
	if rec := visit(http.MethodGet, "/", lanVisitor, "", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want the sign-in redirect", rec.Code)
	}
}

func TestPasswordStaysWhileTheNetworkIsStillOpen(t *testing.T) {
	openToLAN(t)
	_, c := postLogin(t, url.Values{"password": {"correct horse"}})
	// The saved setting is now local only, but the old listener runs until a restart.
	if err := mutateConfig(func(c *Config) error { c.WebBindAddress = "127.0.0.1"; return nil }); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/auth/password/clear", strings.NewReader(`{"old_password":"correct horse"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrfToken)
	req.AddCookie(c)
	rec := httptest.NewRecorder()
	apiClearPassword(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "estart") {
		t.Errorf("clear = %d %s", rec.Code, rec.Body)
	}
	assertClosed(t, "after switching to local only")

	rec = uploadBackup(t, map[string]string{"config.json": `{"radarr_api_key":"R","sonarr_api_key":"S","web_bind_address":"127.0.0.1"}`}, c)
	if cfg, _ := loadConfig(); cfg.WebUIPasswordHash == "" {
		t.Errorf("a backup without a password was restored: %s", flashText(rec))
	}

	if err := mutateConfig(func(c *Config) error { c.WebUIPasswordHash = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	assertClosed(t, "password blanked by hand")
}

func uploadBackup(t *testing.T, files map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var archive, form bytes.Buffer
	zw := zip.NewWriter(&archive)
	for name, content := range files {
		method := zip.Deflate
		if name == "padding" {
			method = zip.Store
		}
		f, _ := zw.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		_, _ = io.WriteString(f, content)
	}
	_ = zw.Close()
	mw := multipart.NewWriter(&form)
	_ = mw.WriteField(csrfFieldName, csrfToken)
	part, _ := mw.CreateFormFile("config_file", "backup.zip")
	_, _ = part.Write(archive.Bytes())
	_ = mw.Close()
	return visit(http.MethodPost, "/restore", "127.0.0.1:9", mw.FormDataContentType(), &form, cookies...)
}

func flashText(rec *httptest.ResponseRecorder) string {
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			s, _ := url.QueryUnescape(c.Value)
			return s
		}
	}
	return ""
}

func TestRestoreRefusesFilesThatAreNotCalendarrBackups(t *testing.T) {
	openToLAN(t)
	_, c := postLogin(t, url.Values{"password": {"correct horse"}})
	before, _ := os.ReadFile(dataPath(configFile))
	for name, files := range map[string]map[string]string{
		"empty object":  {"config.json": `{}`},
		"other program": {"config.json": `{"compilerOptions":{"strict":true}}`},
		"too big":       {"config.json": `{"radarr_api_key":"R"}`, "padding": strings.Repeat("x", 6<<20)},
		"zip bomb":      {"config.json": strings.Repeat(" ", 20<<20) + `{"radarr_api_key":"R","web_ui_password_hash":"x"}`},
	} {
		rec := uploadBackup(t, files, c)
		if after, _ := os.ReadFile(dataPath(configFile)); !bytes.Equal(before, after) {
			t.Fatalf("%s replaced the settings: %s", name, flashText(rec))
		}
		if msg := flashText(rec); !strings.Contains(msg, "danger") {
			t.Errorf("%s: flash = %q", name, msg)
		}
	}
	if msg := flashText(uploadBackup(t, map[string]string{"config.json": `{"radarr_api_key":"R"}`, "padding": strings.Repeat("x", 6<<20)}, c)); !strings.Contains(msg, "too large") {
		t.Errorf("a big upload says %q", msg)
	}
}

func TestRestoreKeepsThePreviousSettings(t *testing.T) {
	openToLAN(t)
	_, c := postLogin(t, url.Values{"password": {"correct horse"}})
	before, _ := os.ReadFile(dataPath(configFile))
	cfg, _ := loadConfig()
	cfg.RadarrAPIKey = "FROM-BACKUP"
	cfg.WebPort = 5077
	data, _ := json.Marshal(cfg)
	activeWebPort = 5000
	t.Cleanup(func() { activeWebPort = 0 })
	rec := uploadBackup(t, map[string]string{"config.json": string(data), "ignored_shows.json": `["A Show"]`}, c)
	now, _ := loadConfig()
	if now.RadarrAPIKey != "FROM-BACKUP" || len(loadIgnoredList()) != 1 {
		t.Fatalf("not restored: %s", flashText(rec))
	}
	if kept, _ := os.ReadFile(dataPath(configFile + ".bak")); !bytes.Equal(kept, before) {
		t.Error("the previous settings were not kept")
	}
	if msg := flashText(rec); !strings.Contains(msg, "estart") {
		t.Errorf("a changed port should ask for a restart: %q", msg)
	}
}

func TestUploadsAreCutOffBeforeSignIn(t *testing.T) {
	openToLAN(t)
	for _, path := range []string{"/login", "/health", "/restore"} {
		read := &countingReader{}
		body := io.MultiReader(strings.NewReader("--B\r\nContent-Disposition: form-data; name=\"f\"; filename=\"x\"\r\n\r\n"), io.LimitReader(read, 64<<20))
		rec := visit(http.MethodPost, path, lanVisitor, "multipart/form-data; boundary=B", body)
		if read.n > 8<<20 {
			t.Errorf("%s read %d MB before refusing (%d)", path, read.n>>20, rec.Code)
		}
	}
}

type countingReader struct{ n int64 }

func (c *countingReader) Read(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

func TestReadsAndSavesDoNotCollide(t *testing.T) {
	openToLAN(t)
	cfg, _ := loadConfig()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	bad := map[string]int{}
	note := func(what string, err error) {
		if err != nil {
			mu.Lock()
			bad[what+": "+err.Error()]++
			mu.Unlock()
		}
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, err := loadConfig()
				note("read", err)
				_ = loadHistory()
			}
		}()
	}
	for i := 0; i < 300; i++ {
		note("save", saveConfig(cfg))
		note("history", saveHistory([]HistoryEntry{{Message: "x"}}))
	}
	close(stop)
	wg.Wait()
	for what, n := range bad {
		t.Errorf("%d x %s", n, what)
	}
}

func TestParallelGuessesStayWithinTheLimit(t *testing.T) {
	openToLAN(t)
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			form := url.Values{csrfFieldName: {csrfToken}, "password": {fmt.Sprint("wrong", i)}}
			visit(http.MethodPost, "/login", lanVisitor, "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
		}(i)
	}
	wg.Wait()
	authAttemptMu.Lock()
	checked := len(authGlobalFailures)
	authAttemptMu.Unlock()
	if checked > authLockoutThreshold {
		t.Errorf("%d guesses were checked, the limit is %d", checked, authLockoutThreshold)
	}
	if _, c := postLogin(t, url.Values{"password": {"correct horse"}}); c == nil {
		t.Error("the owner, at another address, was locked out too")
	}
}

func TestGlobalBlockEndsWhenThePageSaysItDoes(t *testing.T) {
	openToLAN(t)
	fail := func(ago time.Duration) {
		resetAuthAttemptsForTest()
		for i := 0; i < authGlobalThreshold; i++ {
			authGlobalFailures = append(authGlobalFailures, time.Now().Add(-ago))
		}
	}
	fail(5 * time.Second)
	if _, c := postLogin(t, url.Values{"password": {"correct horse"}}); c != nil {
		t.Error("no pause right after many failures")
	}
	fail(authGlobalBackoff + time.Second)
	if _, c := postLogin(t, url.Values{"password": {"correct horse"}}); c == nil {
		t.Error("still blocked after the wait the page gave")
	}
}

func TestOnlyOneFirstPasswordWins(t *testing.T) {
	startWithPassword(t, "")
	_ = os.MkdirAll(dataPath(logsDir), 0755)
	var wg sync.WaitGroup
	var mu sync.Mutex
	signedIn := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := fmt.Sprint("password-", i)
			if _, c := postLogin(t, url.Values{"new_password": {p}, "confirm_password": {p}}); c != nil {
				mu.Lock()
				signedIn++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if signedIn != 1 {
		t.Fatalf("%d visitors set the first password", signedIn)
	}
}

func TestGoogleConnectStartsWhereGoogleReturns(t *testing.T) {
	openToLAN(t)
	_, c := postLogin(t, url.Values{"password": {"correct horse"}})
	for host, ok := range map[string]bool{"localhost:5000": true, "127.0.0.1:5000": false, "server.example.net": false} {
		rec := visit(http.MethodGet, "http://"+host+"/oauth/start", "127.0.0.1:9", "", nil, c)
		toGoogle := strings.Contains(rec.Header().Get("Location"), "accounts.google.com")
		if toGoogle != ok {
			t.Errorf("%s: went to %q", host, rec.Header().Get("Location"))
		}
		if !ok && !strings.Contains(flashText(rec), "http://localhost:5000") {
			t.Errorf("%s: flash = %q", host, flashText(rec))
		}
	}
	// Without a password there is no cookie to lose, so 127.0.0.1 keeps working.
	activeBindAddress = ""
	_ = mutateConfig(func(c *Config) error { c.WebUIPasswordHash, c.WebBindAddress = "", "127.0.0.1"; return nil })
	rec := visit(http.MethodGet, "http://127.0.0.1:5000/oauth/start", "127.0.0.1:9", "", nil)
	if !strings.Contains(rec.Header().Get("Location"), "accounts.google.com") {
		t.Errorf("no password, 127.0.0.1: went to %q", rec.Header().Get("Location"))
	}
}

func TestDamagedHistoryIsKept(t *testing.T) {
	startWithPassword(t, "")
	_ = os.MkdirAll(dataPath(logsDir), 0755)
	appendHistory([]HistoryEntry{{Message: "old"}, {Message: "older"}})
	data, _ := os.ReadFile(dataPath(historyFile))
	damaged := data[:len(data)-3]
	_ = os.WriteFile(dataPath(historyFile), damaged, 0600)
	appendHistory([]HistoryEntry{{Message: "new"}})
	if kept, _ := os.ReadFile(dataPath(historyFile + ".damaged")); !bytes.Equal(kept, damaged) {
		t.Error("the damaged history was lost")
	}
	if h := loadHistory(); len(h) != 1 || h[0].Message != "new" {
		t.Errorf("history = %v", h)
	}
}

func TestHugeIntervalIsLimited(t *testing.T) {
	startWithPassword(t, "")
	_ = mutateConfig(func(c *Config) error { c.RunIntervalHours = 9999999; return nil })
	cfg, _ := loadConfig()
	if d := time.Duration(cfg.RunIntervalHours * float64(time.Hour)); d <= 0 || d > 366*24*time.Hour {
		t.Fatalf("interval = %s", d)
	}
}
