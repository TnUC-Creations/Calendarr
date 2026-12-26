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
	// me" keeps the device signed in for 30 days, including across restarts.
	browserSessionTTL    = 24 * time.Hour
	rememberedSessionTTL = 30 * 24 * time.Hour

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
	data, err := os.ReadFile(dataPath(sessionsFile))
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
	target := dataPath(sessionsFile)
	saved := map[string]webSession{}
	for key, s := range sessionStore {
		if s.Remember {
			saved[key] = s
		}
	}
	if len(saved) == 0 {
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			appLog("[Auth] Could not remove remembered devices: %v", err)
		}
		return
	}
	data, err := json.MarshalIndent(saved, "", "  ")
	if err != nil {
		return
	}
	tmp := target + ".tmp"
	if err = os.WriteFile(tmp, data, 0600); err == nil {
		err = os.Rename(tmp, target)
	}
	if err != nil {
		_ = os.Remove(tmp)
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

func authThrottleDelay(remoteAddr string) time.Duration {
	now := time.Now()
	ip := clientIP(remoteAddr)

	authAttemptMu.Lock()
	defer authAttemptMu.Unlock()
	pruneAuthAttemptsLocked(now)

	if len(authGlobalFailures) >= authGlobalThreshold {
		return authGlobalBackoff
	}
	if st, ok := authAttemptsByIP[ip]; ok && now.Before(st.LockedUntil) {
		return time.Until(st.LockedUntil).Round(time.Second)
	}
	return 0
}

func recordLoginFailure(remoteAddr string) time.Duration {
	now := time.Now()
	ip := clientIP(remoteAddr)

	authAttemptMu.Lock()
	defer authAttemptMu.Unlock()
	pruneAuthAttemptsLocked(now)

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

	if now.Before(st.LockedUntil) {
		return time.Until(st.LockedUntil).Round(time.Second)
	}
	return 0
}

func recordLoginSuccess(remoteAddr string) {
	ip := clientIP(remoteAddr)
	authAttemptMu.Lock()
	delete(authAttemptsByIP, ip)
	authAttemptMu.Unlock()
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
	case "/login", "/logout", "/favicon.ico", "/health", "/health/feed":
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

		cfg, _ := loadConfig()
		passwordSet := cfg.WebUIPasswordHash != ""

		if !passwordSet {
			// Back-compat: localhost-only without a password is allowed.
			if cfg.WebBindAddress != "0.0.0.0" {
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
		redirectOrJSON(w, r, "/login", "You're signed out. Reload this page to sign in again.")
	})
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
