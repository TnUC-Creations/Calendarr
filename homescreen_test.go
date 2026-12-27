package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	_ "image/png"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
)

// ---- Files a phone fetches for the home-screen app ----------------------------

func TestHomeScreenFilesNeedNoSignIn(t *testing.T) {
	openToLAN(t)
	for path, size := range map[string]int{
		"/assets/apple-touch-icon.png":      180,
		"/apple-touch-icon.png":             180,
		"/apple-touch-icon-precomposed.png": 180,
		"/assets/icon-192.png":              192,
		"/assets/icon-512.png":              512,
		"/assets/icon-maskable-512.png":     512,
	} {
		rec := visit(http.MethodGet, path, lanVisitor, "", nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
			t.Errorf("%s = %d %q, want 200 image/png", path, rec.Code, rec.Header().Get("Content-Type"))
			continue
		}
		img, _, err := image.Decode(rec.Body)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if b := img.Bounds(); b.Dx() != size || b.Dy() != size {
			t.Errorf("%s is %dx%d, want %d", path, b.Dx(), b.Dy(), size)
		}
		if o, ok := img.(interface{ Opaque() bool }); !ok || !o.Opaque() {
			t.Errorf("%s has see-through parts, which iOS paints black", path)
		}
	}
}

func TestOnlyTheTwoExactIconPathsSkipSignIn(t *testing.T) {
	openToLAN(t)
	for _, path := range []string{
		"/apple-touch-icon-120x120.png",
		"/apple-touch-icon.png/",
		"/apple-touch-icon.png/settings",
		"/apple-touch-icon-precomposed.png.bak",
		"/x/apple-touch-icon.png",
		"/manifest.webmanifest",
	} {
		rec := visit(http.MethodGet, path, lanVisitor, "", nil)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Errorf("%s = %d to %q, want a redirect to /login", path, rec.Code, rec.Header().Get("Location"))
		}
	}
}

func TestManifestDescribesTheAppAndItsIcons(t *testing.T) {
	openToLAN(t)
	rec := visit(http.MethodGet, "/assets/manifest.webmanifest", lanVisitor, "", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/manifest+json" {
		t.Fatalf("manifest = %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	var m struct {
		Name      string `json:"name"`
		ShortName string `json:"short_name"`
		StartURL  string `json:"start_url"`
		Scope     string `json:"scope"`
		Display   string `json:"display"`
		Icons     []struct {
			Src, Sizes, Type, Purpose string
		} `json:"icons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m.Name != "Calendarr" || m.ShortName != "Calendarr" || m.StartURL != "/" || m.Scope != "/" || m.Display != "standalone" {
		t.Errorf("unexpected manifest: %+v", m)
	}
	purposes := map[string]bool{}
	for _, icon := range m.Icons {
		purposes[icon.Purpose+" "+icon.Sizes] = true
		rec := visit(http.MethodGet, icon.Src, lanVisitor, "", nil)
		img, _, err := image.DecodeConfig(rec.Body)
		if err != nil {
			t.Errorf("%s: %v", icon.Src, err)
			continue
		}
		if got := fmt.Sprintf("%dx%d", img.Width, img.Height); got != icon.Sizes || icon.Type != rec.Header().Get("Content-Type") {
			t.Errorf("%s is %s %s, but the manifest says %s %s", icon.Src, got, rec.Header().Get("Content-Type"), icon.Sizes, icon.Type)
		}
	}
	for _, want := range []string{"any 192x192", "any 512x512", "maskable 512x512"} {
		if !purposes[want] {
			t.Errorf("no %s icon in the manifest", want)
		}
	}
}

// ---- Pages --------------------------------------------------------------------

func TestEveryPageCanBecomeAHomeScreenApp(t *testing.T) {
	openToLAN(t)
	cfg, _ := loadConfig()
	pages := map[string]string{"/login": visit(http.MethodGet, "/login", lanVisitor, "", nil).Body.String()}
	_, session := postLogin(t, url.Values{"password": {"correct horse"}})
	if session == nil || cfg.WebUIPasswordHash == "" {
		t.Fatal("could not sign in")
	}
	for _, p := range []string{"/", "/upcoming", "/history", "/settings", "/ignored", "/logs", "/about"} {
		rec := visit(http.MethodGet, p, lanVisitor, "", nil, session)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s = %d", p, rec.Code)
		}
		pages[p] = rec.Body.String()
	}
	for p, page := range pages {
		head, _, _ := strings.Cut(page, "</head>")
		for _, tag := range []string{
			`<link rel="manifest" href="/assets/manifest.webmanifest">`,
			`<link rel="apple-touch-icon" sizes="180x180" href="/assets/apple-touch-icon.png">`,
			`<meta name="theme-color" content="#161b22">`,
			`<meta name="apple-mobile-web-app-capable" content="yes">`,
			`<meta name="mobile-web-app-capable" content="yes">`,
			`<meta name="apple-mobile-web-app-title" content="Calendarr">`,
			`viewport-fit=cover`,
		} {
			if n := strings.Count(head, tag); n != 1 {
				t.Errorf("%s has %s in its head %d times, want once", p, tag, n)
			}
		}
	}
}

func TestErrorPagesLinkBackToCalendarr(t *testing.T) {
	openToLAN(t)
	_, session := postLogin(t, url.Values{"password": {"correct horse"}})
	for _, p := range []string{"/no-such-page", "/logs/download?file=missing.log"} {
		rec := visit(http.MethodGet, p, lanVisitor, "", nil, session)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `<a href="/"`) {
			t.Errorf("%s = %d, link home: %v", p, rec.Code, strings.Contains(rec.Body.String(), `<a href="/"`))
		}
	}
	rec := visit(http.MethodGet, "/api/no-such-thing", lanVisitor, "", nil, session)
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "<html") {
		t.Errorf("a script got %d %q, want a plain 404", rec.Code, rec.Body.String())
	}
}

// Downloads strand an iPhone home-screen app, so each link has to be marked.
func TestDownloadLinksAreMarked(t *testing.T) {
	entries, err := templateFS.ReadDir("templates")
	if err != nil {
		t.Fatal(err)
	}
	links := 0
	for _, e := range entries {
		data, err := os.ReadFile("templates/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, `href="/backup"`) || strings.Contains(line, `href="/logs/download`) {
				links++
				if !strings.Contains(line, " data-download ") {
					t.Errorf("%s: download link without data-download: %s", e.Name(), strings.TrimSpace(line))
				}
			}
		}
	}
	if links != 2 {
		t.Errorf("found %d download links, want 2", links)
	}
}

// ---- Remember me ----------------------------------------------------------------

func TestRememberMeLastsAsLongAsThePagesSay(t *testing.T) {
	openToLAN(t)
	_, session := postLogin(t, url.Values{"password": {"correct horse"}, "remember": {"1"}})
	if session == nil {
		t.Fatal("could not sign in")
	}
	if session.MaxAge != 180*24*60*60 {
		t.Errorf("MaxAge = %d seconds, want 180 days", session.MaxAge)
	}
	// The app is used over plain HTTP, where a Secure cookie is never kept.
	if session.Secure || session.Path != "/" {
		t.Errorf("Secure = %v, Path = %q", session.Secure, session.Path)
	}
	restartForTest()
	if rec := visit(http.MethodGet, "/", lanVisitor, "", nil, session); rec.Code != http.StatusOK {
		t.Errorf("after a restart / = %d, want 200", rec.Code)
	}
	days := []byte(fmt.Sprintf("for %d days", int(rememberedSessionTTL.Hours()/24)))
	for name, want := range map[string]int{"login.html": 2, "settings.html": 1} {
		data, err := os.ReadFile("templates/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if got := bytes.Count(data, days); got != want {
			t.Errorf("%s says %q %d times, want %d", name, days, got, want)
		}
	}
}
