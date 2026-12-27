package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Web UI authentication: optional password + session cookies.
//
// Policy:
//   - When no password is set AND bind is localhost-only, every route is
//     allowed (back-compat for existing localhost users).
//   - When no password is set AND bind is 0.0.0.0, all routes except the
//     allowlist redirect to /login so the operator must finish setup before
//     LAN access is granted.
//   - When a password is set, every non-allowlisted route requires a valid
//     session cookie.

const (
	sessionCookieName = "calendarr_session"
	sessionsFile      = "web_sessions.json"

	// An ordinary sign-in ends when the browser closes, or after a day. "Remember
	// me" keeps the device signed in for 180 days, including across restarts.
	browserSessionTTL    = 24 * time.Hour
	rememberedSessionTTL = 180 * 24 * time.Hour

	bcryptCost     = 12
	minPasswordLen = 8
	maxPasswordLen = 72 // bcrypt hard limit

	authAttemptWindow    = 15 * time.Minute
	authLockoutThreshold = 5
	authLockoutDuration  = 2 * time.Minute
	authGlobalThreshold  = 25
	authGlobalBackoff    = 30 * time.Second
)

// webSession is one signed-in browser. Password ties it to the password it was
// granted under, so any change to the saved hash ends it, however it was made.
type webSession struct {
	Expires  time.Time `json:"expires"`
	Password string    `json:"password"`
	Remember bool      `json:"-"`
}

// sessionStore holds active sessions. Remembered ones are also kept in
// sessionsFile; a restart ends the rest.
var (
	sessionStore   = map[string]webSession{} // sessionKey(cookie value) -> session
	sessionStoreMu sync.Mutex

	authAttemptMu      sync.Mutex
	authAttemptsByIP   = map[string]authAttemptState{}
	authGlobalFailures []time.Time
)

type authAttemptState struct {
	Failures     int
	FirstFailure time.Time
	LockedUntil  time.Time
}

// hashPassword returns a bcrypt hash for the given plain-text password.
func hashPassword(plain string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(plain), bcryptCost)
	if err != nil {
		return "", err
	}
	return string(h), nil
}

// checkPassword reports whether plain matches the stored hash.
func checkPassword(hash, plain string) bool {
	if hash == "" || plain == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain)) == nil
}

func newSessionID() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// sessionKey is what the store and the saved file use in place of the cookie
// value, so neither can be used to sign in.
func sessionKey(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func passwordFingerprint(passwordHash string) string {
	sum := sha256.Sum256([]byte("calendarr-session|" + passwordHash))
	return hex.EncodeToString(sum[:16])
}

// createSession stores a new session and writes the cookie to the response.
func createSession(w http.ResponseWriter, passwordHash string, remember bool) {
	id := newSessionID()
	if id == "" {
		return
	}
	ttl, maxAge := browserSessionTTL, 0 // no Max-Age: the browser drops it on close
	if remember {
		ttl, maxAge = rememberedSessionTTL, int(rememberedSessionTTL.Seconds())
	}
	sessionStoreMu.Lock()
	sessionStore[sessionKey(id)] = webSession{
		Expires:  time.Now().Add(ttl),
		Password: passwordFingerprint(passwordHash),
		Remember: remember,
	}
	if remember {
		saveSessionsLocked()
	}
	sessionStoreMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    id,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// destroySession deletes the caller's session and clears the cookie.
func destroySession(r *http.Request, w http.ResponseWriter) {
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		key := sessionKey(c.Value)
		sessionStoreMu.Lock()
		s, ok := sessionStore[key]
		delete(sessionStore, key)
		if ok && s.Remember {
			saveSessionsLocked()
		}
		sessionStoreMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearSessions revokes every active browser session. Use after password
// changes so old browsers cannot keep using the previous access grant.
func clearSessions() {
	sessionStoreMu.Lock()
	sessionStore = map[string]webSession{}
	saveSessionsLocked()
	sessionStoreMu.Unlock()
}

// currentSession returns the request's session if it is still good for the
// given password.
func currentSession(r *http.Request, passwordHash string) (webSession, bool) {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" || passwordHash == "" {
		return webSession{}, false
	}
	sessionStoreMu.Lock()
	defer sessionStoreMu.Unlock()
	s, ok := sessionStore[sessionKey(c.Value)]
	if !ok || time.Now().After(s.Expires) || s.Password != passwordFingerprint(passwordHash) {
		return webSession{}, false
	}
	return s, true
}

func sessionValid(r *http.Request, passwordHash string) bool {
	_, ok := currentSession(r, passwordHash)
	return ok
}

// loadSessions brings back remembered devices at startup. A missing or damaged
// file only means those devices sign in again.
func loadSessions() {
	data, err := readDataFile(sessionsFile)
	if err != nil {
		return
	}
	var saved map[string]webSession
	if err := json.Unmarshal(data, &saved); err != nil {
		appLog("[Auth] Remembered devices could not be read, so they need to sign in again: %v", err)
		return
	}
	now := time.Now()
	sessionStoreMu.Lock()
	defer sessionStoreMu.Unlock()
	for key, s := range saved {
		if now.Before(s.Expires) {
			s.Remember = true
			sessionStore[key] = s
		}
	}
}

// saveSessionsLocked writes the remembered sessions. Caller MUST hold
// sessionStoreMu.
func saveSessionsLocked() {
	saved := map[string]webSession{}
	for key, s := range sessionStore {
		if s.Remember {
			saved[key] = s
		}
	}
	if len(saved) == 0 {
		if err := os.Remove(dataPath(sessionsFile)); err != nil && !os.IsNotExist(err) {
			appLog("[Auth] Could not remove remembered devices: %v", err)
		}
		return
	}
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return
	}
	if err := writeDataFile(sessionsFile, data); err != nil {
		appLog("[Auth] Could not save remembered devices: %v", err)
	}
}

// sessionSweeper periodically purges expired sessions so the map cannot grow
// unbounded across long uptimes.
func sessionSweeper() {
	t := time.NewTicker(15 * time.Minute)
	defer t.Stop()
	for range t.C {
		now := time.Now()
		sessionStoreMu.Lock()
		changed := false
		for key, s := range sessionStore {
			if now.After(s.Expires) {
				delete(sessionStore, key)
				changed = changed || s.Remember
			}
		}
		if changed {
			saveSessionsLocked()
		}
		sessionStoreMu.Unlock()
		pruneAuthAttempts(time.Now())
	}
}

func clientIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(remoteAddr)
}

// beginLoginAttempt returns how long the visitor must wait, or 0 if this attempt
// may go ahead. It counts the attempt as a failure right away, because checking a
// password is slow and parallel guesses would otherwise all get through. A
// correct password takes it back with recordLoginSuccess.
func beginLoginAttempt(remoteAddr string) (wait time.Duration) {
	now := time.Now()
	authAttemptMu.Lock()
	defer authAttemptMu.Unlock()
	pruneAuthAttemptsLocked(now)
	if wait := throttleDelayLocked(clientIP(remoteAddr), now); wait > 0 {
		return wait
	}
	recordFailureLocked(clientIP(remoteAddr), now)
	return 0
}

func authThrottleDelay(remoteAddr string) time.Duration {
	now := time.Now()
	authAttemptMu.Lock()
	defer authAttemptMu.Unlock()
	pruneAuthAttemptsLocked(now)
	return throttleDelayLocked(clientIP(remoteAddr), now)
}

func throttleDelayLocked(ip string, now time.Time) time.Duration {
	var until time.Time
	if n := len(authGlobalFailures); n >= authGlobalThreshold {
		until = authGlobalFailures[n-1].Add(authGlobalBackoff)
	}
	if st := authAttemptsByIP[ip]; st.LockedUntil.After(until) {
		until = st.LockedUntil
	}
	if !until.After(now) {
		return 0
	}
	// Round up, so the wait never shows as 0s.
	return (until.Sub(now) + time.Second - 1).Truncate(time.Second)
}

func recordFailureLocked(ip string, now time.Time) {
	st := authAttemptsByIP[ip]
	if st.FirstFailure.IsZero() || now.Sub(st.FirstFailure) > authAttemptWindow {
		st = authAttemptState{FirstFailure: now}
	}
	st.Failures++
	if st.Failures >= authLockoutThreshold {
		extra := st.Failures - authLockoutThreshold
		if extra > 4 {
			extra = 4
		}
		st.LockedUntil = now.Add(authLockoutDuration + time.Duration(extra)*authLockoutDuration)
	}
	authAttemptsByIP[ip] = st
	authGlobalFailures = append(authGlobalFailures, now)
}

// recordLoginSuccess clears the address, including the attempt that succeeded.
func recordLoginSuccess(remoteAddr string) {
	authAttemptMu.Lock()
	defer authAttemptMu.Unlock()
	delete(authAttemptsByIP, clientIP(remoteAddr))
	if n := len(authGlobalFailures); n > 0 {
		authGlobalFailures = authGlobalFailures[:n-1]
	}
}

func pruneAuthAttempts(now time.Time) {
	authAttemptMu.Lock()
	defer authAttemptMu.Unlock()
	pruneAuthAttemptsLocked(now)
}

func pruneAuthAttemptsLocked(now time.Time) {
	cutoff := now.Add(-authAttemptWindow)
	for ip, st := range authAttemptsByIP {
		if st.LockedUntil.IsZero() || now.After(st.LockedUntil) {
			if st.FirstFailure.IsZero() || st.FirstFailure.Before(cutoff) {
				delete(authAttemptsByIP, ip)
			}
		}
	}
	kept := authGlobalFailures[:0]
	for _, ts := range authGlobalFailures {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	authGlobalFailures = kept
}

// authAllowlistedPath returns true for routes that bypass auth entirely.
func authAllowlistedPath(p string) bool {
	switch p {
	case "/login", "/logout", "/favicon.ico", "/health", "/health/feed",
		"/apple-touch-icon.png", "/apple-touch-icon-precomposed.png":
		return true
	}
	return strings.HasPrefix(p, "/assets/")
}

// authMiddleware enforces the policy described at the top of this file.
func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authAllowlistedPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		cfg, err := loadConfig()
		if err != nil {
			refuseWithoutSettings(w, r, err)
			return
		}
		passwordSet := cfg.WebUIPasswordHash != ""

		if !passwordSet {
			// Back-compat: localhost-only without a password is allowed.
			if !openToNetwork(cfg) {
				next.ServeHTTP(w, r)
				return
			}
			// Bound to LAN with no password — force operator to set one.
			redirectOrJSON(w, r, "/login", "Set a Web UI password before enabling LAN access.")
			return
		}

		if sessionValid(r, cfg.WebUIPasswordHash) {
			next.ServeHTTP(w, r)
			return
		}
		redirectOrJSON(w, r, "/login", "You're signed out. Reload this page or tap the Calendarr logo to sign in again.")
	})
}

var (
	settingsErrorMu     sync.Mutex
	settingsErrorLogged time.Time
)

// refuseWithoutSettings answers while config.json can't be read. There is no way
// to know then whether a password is set, so nothing may open.
func refuseWithoutSettings(w http.ResponseWriter, r *http.Request, err error) {
	settingsErrorMu.Lock()
	if time.Since(settingsErrorLogged) > 10*time.Minute {
		settingsErrorLogged = time.Now()
		appLog("[Auth] ERROR: The web page is closed because config.json can't be read: %v", err)
	}
	settingsErrorMu.Unlock()
	const msg = "Calendarr can't read its settings file, so this page is closed to keep your password and keys safe. Fix or restore config.json in the data folder, then restart Calendarr. Today's log says what is wrong."
	if wantsJSON(r) {
		jsonError(w, http.StatusServiceUnavailable, msg)
		return
	}
	errorPage(w, r, http.StatusServiceUnavailable, msg)
}

// redirectOrJSON sends a 302 to the login page for browser navigation, or a
// 401 JSON response for AJAX/JSON requests so callers can react sensibly.
func redirectOrJSON(w http.ResponseWriter, r *http.Request, location, msg string) {
	if wantsJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"ok":false,"message":"` + msg + `"}`))
		return
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func wantsJSON(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return true
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html") {
		return true
	}
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	return strings.HasPrefix(ct, "application/json")
}
