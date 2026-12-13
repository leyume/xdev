package server

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"xdev/web"
)

// TestLocalTime: stored UTC timestamps render in the server's zone, the way the
// Activity page shows them, so the project sidebar and the Activity page agree.
func TestLocalTime(t *testing.T) {
	saved := time.Local
	time.Local = time.FixedZone("EST", -5*3600)
	defer func() { time.Local = saved }()
	for in, want := range map[string]string{
		"2026-12-11 15:59:16":  "2026-12-11 10:59:16",
		"2026-12-11T15:59:16Z": "2026-12-11 10:59:16",
		"2026-12-11 02:00:00":  "2026-12-10 21:00:00",
		"not a time":           "not a time",
	} {
		if got := localTime(in); got != want {
			t.Errorf("localTime(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestNotFoundPage: a browser gets the styled page (after sign-in); a script
// gets the plain error it can parse.
func TestNotFoundPage(t *testing.T) {
	srv, _ := actionFixture(t)
	r := httptest.NewRequest("GET", "/settings", nil)
	r.Header.Set("Accept", "text/html,application/xhtml+xml")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Errorf("signed out: %d → %q, want a redirect to /login", w.Code, w.Header().Get("Location"))
	}
	r = httptest.NewRequest("GET", "/settings", nil)
	w = httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "<html") {
		t.Errorf("script: %d %q, want a plain 404", w.Code, w.Body.String())
	}
}

// TestStaticCachingAndGzip: a versioned asset is cacheable for a year and both
// it and pages are gzipped for clients that ask; an unversioned one revalidates.
func TestStaticCachingAndGzip(t *testing.T) {
	srv, _ := actionFixture(t)
	get := func(url string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", url, nil)
		r.Header.Set("Accept-Encoding", "gzip, br")
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, r)
		return w
	}
	w := get(asset("app.css"))
	if w.Code != 200 || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") || w.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("versioned css: %d cache=%q enc=%q", w.Code, w.Header().Get("Cache-Control"), w.Header().Get("Content-Encoding"))
	}
	if w := get("/static/app.css"); w.Header().Get("Cache-Control") != "no-cache" {
		t.Errorf("unversioned css cache = %q, want no-cache", w.Header().Get("Cache-Control"))
	}
	if w := get("/login"); w.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("login page not gzipped: %v", w.Header())
	}
}

// TestUtilityClassesStyled: app.css is hand-kept, so a Tailwind-style class in a
// template (md:ml-[220px], -translate-x-full) does nothing unless app.css has
// the rule. That is how sidebar mode lost its margin when the compiler went.
func TestUtilityClassesStyled(t *testing.T) {
	css := appCSS(t)
	quoted := regexp.MustCompile(`'([^'\s]+)'`)
	utilityRe := regexp.MustCompile(`^-?[a-z][a-z0-9-]*[:\[][^{}'=]*[^:{}'=]$`)
	files, _ := fs.Glob(web.TemplatesFS, "templates/*.html")
	for _, f := range files {
		b, _ := web.TemplatesFS.ReadFile(f)
		for _, attr := range regexp.MustCompile(`class="([^"]*)"`).FindAllStringSubmatch(string(b), -1) {
			toks := strings.Fields(attr[1])
			for _, q := range quoted.FindAllStringSubmatch(attr[1], -1) {
				toks = append(toks, q[1])
			}
			for _, c := range toks {
				if !utilityRe.MatchString(c) {
					continue
				}
				sel := "." + regexp.MustCompile(`([:\[\]])`).ReplaceAllString(c, `\$1`)
				if !strings.Contains(css, sel) {
					t.Errorf("%s: class %q has no rule in app.css (want %s)", f, c, sel)
				}
			}
		}
	}
}
