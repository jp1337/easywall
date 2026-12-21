package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Everything here is reachable without signing in.

func TestTheLanguageListIsBounded(t *testing.T) {
	many := strings.Repeat("zu,", 5000)
	for name, set := range map[string]func(*http.Request){
		"header":        func(r *http.Request) { r.Header.Set("Accept-Language", many) },
		"cookie list":   func(r *http.Request) { r.Header.Set("Cookie", LangCookie+"="+many) },
		"one long tag":  func(r *http.Request) { r.Header.Set("Accept-Language", strings.Repeat("a-", 5000)) },
		"short cookies": func(r *http.Request) { r.Header.Set("Cookie", LangCookie+"=de,fr,en") },
	} {
		r := httptest.NewRequest(http.MethodGet, "/login", nil)
		set(r)
		got := langCandidates(r, "en")
		if len(got) > maxAcceptLanguages+2 {
			t.Errorf("%s: %d languages to match for every string on the page", name, len(got))
		}
		for _, l := range got {
			if len(l) > maxLangTag || strings.Contains(l, ",") {
				t.Errorf("%s: %.40q was taken for a language", name, l)
			}
		}
	}

	r := httptest.NewRequest(http.MethodGet, "/login", nil)
	r.Header.Set("Accept-Language", "de-AT;q=0.9, fr")
	r.AddCookie(&http.Cookie{Name: LangCookie, Value: "en"})
	if got := strings.Join(langCandidates(r, "en"), " "); got != "en de-AT fr en en" {
		t.Errorf("an ordinary browser's languages = %q", got)
	}
}

func TestTheServerBoundsRequestHeaders(t *testing.T) {
	s, err := NewServer(newTestServer(t, newFakeCore(t)).cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.httpSrv.MaxHeaderBytes; got != maxHeaderBytes {
		t.Errorf("MaxHeaderBytes = %d, want %d; 0 is Go's 1 MB", got, maxHeaderBytes)
	}
}

// Enrolling a factor ends every other session. Removing it again restores the
// credential fingerprint those sessions carry, so a stolen cookie that was kept
// fresh in between must not have kept its identity.
func TestASessionEndedByAFactorStaysEnded(t *testing.T) {
	s := newTestServer(t, newFakeCore(t))
	s.cfg.RequireSecondFactor = false
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	status := func(c *http.Cookie) int {
		req := httptest.NewRequest(http.MethodGet, "/options", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		s.router.ServeHTTP(rec, req)
		return rec.Code
	}

	stolen := makeAuthCookie(t, s)
	if got := status(stolen); got != http.StatusOK {
		t.Fatalf("the session does not work to begin with: %d", got)
	}
	enrol(t, s)
	if got := status(stolen); got != http.StatusSeeOther {
		t.Fatalf("enrolling left the other session running: %d", got)
	}

	time.Sleep(1100 * time.Millisecond) // the cookie's timestamp counts seconds
	var fresh *http.Cookie
	for _, c := range doFormRequest(s, http.MethodPost, "/login", "username=x&password=x", stolen).Result().Cookies() {
		if c.Name == SessionName {
			fresh = c
		}
	}
	if fresh == nil {
		t.Fatal("a failed sign-in saved no session, so this proves nothing")
	}
	if err := s.cfg.SaveTOTP("", nil); err != nil {
		t.Fatal(err)
	}
	if got := status(fresh); got != http.StatusSeeOther {
		t.Errorf("the ended session works again once the factor is gone: %d", got)
	}
}
