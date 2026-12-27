package web

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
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

// The per-address limit bounds one address. Somebody who knows the password and
// holds a /48 has 65,536 of them, so the codes are bounded for the account too —
// and a passkey or a recovery code still gets the operator in.
func TestTheAuthenticatorCodeHasAnAccountWideBudget(t *testing.T) {
	s := newTestServer(t, newFakeCore(t))
	secret, recovery := enrol(t, s)
	resetLoginLimiter()
	t.Cleanup(resetLoginLimiter)
	sent := make(chan string, 8)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent <- string(body)
	}))
	t.Cleanup(hook.Close)
	if err := s.cfg.SaveNotifications("webhook", hook.URL, false, false, false, true); err != nil {
		t.Fatal(err)
	}
	s.rebuildNotifier()

	// Every try comes from a /64 of its own.
	n := 0
	try := func(code string) *httptest.ResponseRecorder {
		n++
		post := func(path, body string, cookies []*http.Cookie) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.RemoteAddr = fmt.Sprintf("[2001:db8:1:%x::1]:4444", n)
			for _, c := range cookies {
				req.AddCookie(c)
			}
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, req)
			return rec
		}
		login := post("/login", "username=admin&password=testpassword123%21", nil)
		assertRedirect(t, login, "/login/verify")
		return post("/login/verify", "code="+code, login.Result().Cookies())
	}

	s.totpBudget = rate.NewLimiter(0, 3) // the real size is checked below
	for range 3 {
		assertRedirect(t, try("000000"), "/login/verify")
	}
	assertRedirect(t, try(currentCode(t, secret)), "/login/verify") // right, and not looked at
	assertRedirect(t, try("000000"), "/login/verify")
	assertRedirect(t, try(url.QueryEscape(recovery[0])), "/dashboard")

	select {
	case body := <-sent:
		if !strings.Contains(body, "knows the password") {
			t.Errorf("the notification does not say what happened: %s", body)
		}
	case <-time.After(5 * time.Second):
		t.Error("nobody was told that the password is known")
	}
	select {
	case body := <-sent:
		t.Errorf("a second notification within the hour: %s", body)
	case <-time.After(200 * time.Millisecond):
	}

	if b := newTOTPBudget(); b.Burst() != 20 || b.Limit() != rate.Every(10*time.Minute) {
		t.Errorf("budget = %d at %v per second, want 20 and one every ten minutes", b.Burst(), b.Limit())
	}
}
