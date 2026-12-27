package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
)

const (
	csrfFieldName = "_csrf"

	// freshTokenHeader carries the current token back to a page that was open
	// during a restart, so its script can retry. Other sites can't read it.
	freshTokenHeader = "X-Calendarr-CSRF-Token"

	stalePageSignIn = "This page was out of date, so your password was not checked. Please sign in again."
	stalePageForm   = "Calendarr restarted while that page was open, so nothing was changed. Please try again."
)

var csrfToken = newCSRFToken()

func newCSRFToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func validCSRFToken(token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(csrfToken)) == 1
}

func csrfMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		// Parsing a form reads all of it, so the limit has to be in place first.
		limit := maxFormBodyBytes
		if r.URL.Path == "/restore" {
			limit = maxRestoreBodyBytes
		}
		limitBody(w, r, limit)
		if validCSRFToken(r.Header.Get("X-CSRF-Token")) {
			next.ServeHTTP(w, r)
			return
		}
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		var err error
		switch {
		case strings.HasPrefix(ct, "application/x-www-form-urlencoded"):
			if err = r.ParseForm(); err == nil && validCSRFToken(r.FormValue(csrfFieldName)) {
				next.ServeHTTP(w, r)
				return
			}
		case strings.HasPrefix(ct, "multipart/form-data"):
			// ParseForm does not read multipart bodies, so call ParseMultipartForm
			// directly; otherwise FormValue("_csrf") returns empty and every
			// multipart POST fails CSRF.
			if err = r.ParseMultipartForm(limit); err == nil && validCSRFToken(r.FormValue(csrfFieldName)) {
				next.ServeHTTP(w, r)
				return
			}
		}
		if isBodyTooLarge(err) {
			rejectTooLarge(w, r)
			return
		}
		rejectStalePage(w, r)
	})
}

// rejectStalePage answers a POST whose token is missing or wrong. The usual
// cause is a page left open across a restart, since each start makes a new
// token. Nothing is run; the visitor gets a page or token that works.
func rejectStalePage(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == "/login":
		cfg, err := loadConfig()
		if err != nil {
			refuseWithoutSettings(w, r, err)
			return
		}
		renderLogin(w, cfg.WebUIPasswordHash == "", r.FormValue("remember") != "", stalePageSignIn)
	case wantsJSON(r) || r.Header.Get("X-CSRF-Token") != "":
		w.Header().Set(freshTokenHeader, csrfToken)
		jsonError(w, http.StatusForbidden, stalePageForm)
	default:
		back := "/"
		switch path {
		case "/settings", "/restore":
			back = "/settings"
		case "/history/clear":
			back = "/history"
		case "/logs/clear":
			back = "/logs"
		}
		setFlash(w, "warning", stalePageForm)
		http.Redirect(w, r, back, http.StatusSeeOther)
	}
}

func rejectTooLarge(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/restore":
		setFlash(w, "danger", "Backup file is too large (5 MB max).")
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
	case wantsJSON(r):
		writeTooLarge(w, "")
	default:
		errorPage(w, r, http.StatusRequestEntityTooLarge, "Request body too large.")
	}
}
