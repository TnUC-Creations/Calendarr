package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// startWithPassword gives the test its own data folder and a saved password.
func startWithPassword(t *testing.T, password string) {
	t.Helper()
	oldDir := dataDir
	dataDir = t.TempDir()
	resetAuthAttemptsForTest()
	clearSessions()
	t.Cleanup(func() {
		clearSessions()
		dataDir = oldDir
	})
	if len(pageTemplates) == 0 {
		loadTemplates()
	}
	cfg := defaultConfig()
	if password != "" {
		hash, err := hashPassword(password)
		if err != nil {
			t.Fatal(err)
		}
		cfg.WebUIPasswordHash = hash
	}
	if err := saveConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

// restartForTest forgets everything a real restart would forget.
func restartForTest() {
	sessionStoreMu.Lock()
	sessionStore = map[string]webSession{}
	sessionStoreMu.Unlock()
	csrfToken = newCSRFToken()
	loadSessions()
}

func postLogin(t *testing.T, form url.Values) (*httptest.ResponseRecorder, *http.Cookie) {
	t.Helper()
	form.Set(csrfFieldName, csrfToken)
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	authMiddleware(csrfMiddleware(http.HandlerFunc(handleLogin))).ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return rec, c
		}
	}
	return rec, nil
}

func signedIn(c *http.Cookie) bool {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(c)
	rec := httptest.NewRecorder()
	authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})).ServeHTTP(rec, req)
	return rec.Code == http.StatusTeapot
}

func TestRememberedSignInSurvivesRestart(t *testing.T) {
	startWithPassword(t, "correct horse")
	_, c := postLogin(t, url.Values{"password": {"correct horse"}, "remember": {"1"}})
	if c == nil {
		t.Fatal("no session cookie")
	}
	if c.MaxAge != int(rememberedSessionTTL.Seconds()) {
		t.Fatalf("MaxAge = %d, want %d", c.MaxAge, int(rememberedSessionTTL.Seconds()))
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatal("session cookie lost its protections")
	}
	restartForTest()
	if !signedIn(c) {
		t.Fatal("remembered device was signed out by a restart")
	}
}

func TestOrdinarySignInEndsWithBrowserAndRestart(t *testing.T) {
	startWithPassword(t, "correct horse")
	_, c := postLogin(t, url.Values{"password": {"correct horse"}})
	if c == nil {
		t.Fatal("no session cookie")
	}
	if c.MaxAge != 0 || !c.Expires.IsZero() {
		t.Fatalf("cookie outlives the browser: MaxAge=%d Expires=%v", c.MaxAge, c.Expires)
	}
	if !signedIn(c) {
		t.Fatal("not signed in")
	}
	if _, err := os.Stat(dataPath(sessionsFile)); !os.IsNotExist(err) {
		t.Fatalf("an ordinary sign-in was written to disk (err=%v)", err)
	}
	restartForTest()
	if signedIn(c) {
		t.Fatal("ordinary sign-in survived a restart")
	}
}

func TestSavedSessionsHoldNoUsableSecrets(t *testing.T) {
	startWithPassword(t, "correct horse")
	_, c := postLogin(t, url.Values{"password": {"correct horse"}, "remember": {"1"}})
	data, err := os.ReadFile(dataPath(sessionsFile))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := loadConfig()
	for name, secret := range map[string]string{"cookie": c.Value, "password": "correct horse", "password hash": cfg.WebUIPasswordHash} {
		if strings.Contains(string(data), secret) {
			t.Errorf("saved sessions contain the %s", name)
		}
	}
}

func TestPasswordChangeEndsRememberedSessions(t *testing.T) {
	// The hash can change without the app's help: a restored backup, or a
	// password reset done by editing config.json.
	startWithPassword(t, "correct horse")
	_, c := postLogin(t, url.Values{"password": {"correct horse"}, "remember": {"1"}})
	other, _ := hashPassword("another password")
	if err := mutateConfig(func(cfg *Config) error { cfg.WebUIPasswordHash = other; return nil }); err != nil {
		t.Fatal(err)
	}
	if signedIn(c) {
		t.Fatal("old session still works after the password changed")
	}
	restartForTest()
	if signedIn(c) {
		t.Fatal("old session came back after a restart")
	}
}

func TestLogoutForgetsRememberedDevice(t *testing.T) {
	startWithPassword(t, "correct horse")
	_, c := postLogin(t, url.Values{"password": {"correct horse"}, "remember": {"1"}})
	req := httptest.NewRequest(http.MethodGet, "/logout", nil)
	req.AddCookie(c)
	handleLogout(httptest.NewRecorder(), req)
	restartForTest()
	if signedIn(c) {
		t.Fatal("signed-out device is still remembered")
	}
}

func TestClearSessionsRemovesSavedSessions(t *testing.T) {
	startWithPassword(t, "correct horse")
	_, c := postLogin(t, url.Values{"password": {"correct horse"}, "remember": {"1"}})
	clearSessions()
	restartForTest()
	if signedIn(c) {
		t.Fatal("cleared session came back after a restart")
	}
}

func TestExpiredAndDamagedSavedSessionsAreIgnored(t *testing.T) {
	startWithPassword(t, "correct horse")
	_, c := postLogin(t, url.Values{"password": {"correct horse"}, "remember": {"1"}})
	sessionStoreMu.Lock()
	for k, s := range sessionStore {
		s.Expires = time.Now().Add(-time.Minute)
		sessionStore[k] = s
	}
	saveSessionsLocked()
	sessionStoreMu.Unlock()
	restartForTest()
	if signedIn(c) {
		t.Fatal("expired session was accepted")
	}
	if err := os.WriteFile(dataPath(sessionsFile), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	restartForTest()
	if signedIn(c) {
		t.Fatal("damaged file produced a session")
	}
}

func TestChangingPasswordKeepsThisDeviceRemembered(t *testing.T) {
	startWithPassword(t, "correct horse")
	for _, remember := range []bool{true, false} {
		form := url.Values{"password": {"correct horse"}}
		if remember {
			form.Set("remember", "1")
		}
		_, c := postLogin(t, form)
		req := httptest.NewRequest(http.MethodPost, "/api/auth/password",
			strings.NewReader(`{"old_password":"correct horse","new_password":"correct horse"}`))
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		apiSetPassword(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body)
		}
		next := rec.Result().Cookies()[0]
		if !signedIn(next) {
			t.Fatal("the browser that changed the password was signed out")
		}
		if got := next.MaxAge > 0; got != remember {
			t.Fatalf("remembered = %v after the change, want %v", got, remember)
		}
	}
}

// ---- Pages left open across a restart ----------------------------------------

func TestStaleSignInPageAsksAgain(t *testing.T) {
	startWithPassword(t, "correct horse")
	form := url.Values{csrfFieldName: {newCSRFToken()}, "password": {"correct horse"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	authMiddleware(csrfMiddleware(http.HandlerFunc(handleLogin))).ServeHTTP(rec, req)

	body := rec.Body.String()
	if strings.Contains(body, "invalid CSRF token") || !strings.Contains(body, stalePageSignIn) {
		t.Fatalf("unhelpful answer: %.200s", body)
	}
	if !strings.Contains(body, csrfToken) {
		t.Fatal("the page came back without a working token")
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			t.Fatal("signed in without a valid token")
		}
	}
	if authThrottleDelay(req.RemoteAddr) != 0 || len(authAttemptsByIP) != 0 {
		t.Fatal("counted as a wrong password")
	}
}

func TestStaleScriptRequestGetsFreshToken(t *testing.T) {
	called := false
	h := csrfMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	req := httptest.NewRequest(http.MethodPost, "/api/run", nil)
	req.Header.Set("X-CSRF-Token", newCSRFToken())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if called || rec.Code != http.StatusForbidden {
		t.Fatalf("called=%v status=%d", called, rec.Code)
	}
	if rec.Header().Get(freshTokenHeader) != csrfToken {
		t.Fatal("no fresh token for the page to retry with")
	}
	if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") || !strings.Contains(rec.Body.String(), `"ok":false`) {
		t.Fatalf("not a JSON answer: %s", rec.Body)
	}
}

func TestStaleFormReturnsToItsPageUnchanged(t *testing.T) {
	for path, want := range map[string]string{
		"/run": "/", "/settings": "/settings", "/restore": "/settings",
		"/history/clear": "/history", "/logs/clear": "/logs", "//evil.example/x": "/",
	} {
		called := false
		h := csrfMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("_csrf=old"))
		req.URL.Path = path
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "text/html")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if called {
			t.Fatalf("%s ran with an old token", path)
		}
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
			t.Fatalf("%s: %d -> %q, want 303 -> %q", path, rec.Code, rec.Header().Get("Location"), want)
		}
		if !strings.Contains(rec.Header().Get("Set-Cookie"), flashCookie) {
			t.Fatalf("%s: no message for the page to show", path)
		}
	}
}

// ---- Page content -------------------------------------------------------------

func TestEveryPasswordBoxHasAnEyeButton(t *testing.T) {
	for _, name := range []string{"login.html", "settings.html"} {
		data, err := os.ReadFile("templates/" + name)
		if err != nil {
			t.Fatal(err)
		}
		// Each box and its button share one input group, so splitting on the
		// groups leaves at most one box per piece, with its button after it.
		page := string(data)
		boxes := strings.Count(page, `type="password"`) - strings.Count(page, `input[type="password"]`)
		eyes := strings.Count(page, `onclick="toggleSecret(this)"`)
		if boxes == 0 || boxes != eyes {
			t.Errorf("%s: %d password boxes but %d eye buttons", name, boxes, eyes)
		}
		for _, piece := range strings.Split(page, `<div class="input-group`)[1:] {
			piece = strings.SplitN(piece, "</div>", 2)[0]
			if strings.Contains(piece, `type="password"`) && !strings.Contains(piece, `onclick="toggleSecret(this)"`) {
				t.Errorf("%s: a password box has no eye button in its group", name)
			}
		}
	}
}

func TestSignInPageOffersRememberMe(t *testing.T) {
	startWithPassword(t, "correct horse")
	for _, setup := range []bool{false, true} {
		rec := httptest.NewRecorder()
		renderLogin(rec, setup, false, "")
		body := rec.Body.String()
		if !strings.Contains(body, `type="checkbox"`) || !strings.Contains(body, `name="remember"`) {
			t.Errorf("setup=%v: no remember me box", setup)
		}
	}
}
