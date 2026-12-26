package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func resetReauthBudget() {
	reauthAttempts.mu.Lock()
	reauthAttempts.at = make(map[string]reauthCounter)
	reauthAttempts.mu.Unlock()
}

// A signed-in session must not be able to guess the current password without
// limit on the re-authentication routes. The budget belongs to the session, so
// exhausting it refuses further guesses from that cookie while another session
// is unaffected.
func TestReauthPasswordGuessingIsRateLimited(t *testing.T) {
	resetReauthBudget()
	t.Cleanup(resetReauthBudget)

	s := newTestServer(t, newFakeCore(t))
	cookie := makeAuthCookie(t, s)

	wrong := "current_password=wrong&new_password=ValidPassword123!&confirm_password=ValidPassword123!"
	for i := 0; i < reauthBudget; i++ {
		rec := doFormRequest(s, "POST", "/password", wrong, cookie)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("wrong current password %d: got %d, want 303", i+1, rec.Code)
		}
	}
	blocked := doFormRequest(s, "POST", "/password", wrong, cookie)
	if blocked.Code != http.StatusTooManyRequests {
		t.Errorf("a wrong password past the budget got %d, want 429", blocked.Code)
	}

	// Even the correct password is refused while the budget is spent: the
	// guess itself is what the limit bounds.
	correct := "current_password=" + testPassword + "&new_password=ValidPassword123!&confirm_password=ValidPassword123!"
	if rec := doFormRequest(s, "POST", "/password", correct, cookie); rec.Code != http.StatusTooManyRequests {
		t.Errorf("the correct password from a blocked session got %d, want 429", rec.Code)
	}

	// Another session has its own budget.
	other := makeAuthCookie(t, s)
	if rec := doFormRequest(s, "POST", "/password/2fa/begin", "current_password=wrong", other); rec.Code != http.StatusSeeOther {
		t.Errorf("a different session was caught by the first session's limit: got %d", rec.Code)
	}
}

// A burst of simultaneous guesses must not get more than the budget through:
// the attempt is reserved before the Argon2 check, not counted after it.
func TestReauthConcurrentBurstCannotExceedTheBudget(t *testing.T) {
	resetReauthBudget()
	t.Cleanup(resetReauthBudget)

	s := newTestServer(t, newFakeCore(t))
	cookie := makeAuthCookie(t, s)

	const burst = 12
	codes := make([]int, burst)
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := "current_password=wrong&new_password=ValidPassword123!&confirm_password=ValidPassword123!"
			req := httptest.NewRequest("POST", "/password", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.AddCookie(cookie)
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, req)
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()

	allowed, blocked := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusSeeOther:
			allowed++
		case http.StatusTooManyRequests:
			blocked++
		default:
			t.Errorf("unexpected status %d in burst", c)
		}
	}
	if allowed > reauthBudget {
		t.Errorf("%d concurrent guesses were checked, want at most %d", allowed, reauthBudget)
	}
	if allowed+blocked != burst {
		t.Errorf("allowed %d + blocked %d != %d", allowed, blocked, burst)
	}
}

// A correct current password clears the failed guesses, so an operator who
// mistypes a few times is not left one slip from a lockout.
func TestReauthSuccessClearsTheFailureBudget(t *testing.T) {
	resetReauthBudget()
	t.Cleanup(resetReauthBudget)

	s := newTestServer(t, newFakeCore(t))
	cookie := makeAuthCookie(t, s)

	for i := 0; i < reauthBudget-1; i++ {
		rec := doFormRequest(s, "POST", "/password/2fa/begin", "current_password=wrong", cookie)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("wrong attempt %d: got %d", i+1, rec.Code)
		}
	}
	// A correct password on the same session resets the counter.
	ok := doFormRequest(s, "POST", "/password/2fa/begin", "current_password="+testPassword, cookie)
	if ok.Code != http.StatusOK {
		t.Fatalf("correct current password got %d, want 200", ok.Code)
	}
	if strings.Contains(ok.Body.String(), "Too Many Requests") {
		t.Fatal("the correct password was refused as rate limited")
	}
	for i := 0; i < reauthBudget; i++ {
		rec := doFormRequest(s, "POST", "/password/2fa/begin", "current_password=wrong", cookie)
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("after reset, wrong attempt %d: got %d, want 303", i+1, rec.Code)
		}
	}
}
