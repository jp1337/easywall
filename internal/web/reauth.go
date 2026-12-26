package web

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/jp1337/easywall/internal/shared"
)

// reauthAttempts bounds wrong current-password guesses made with a signed-in
// session, keyed by the session identifier the attempt came from.
//
// The re-authentication routes — changing the password, enrolling or disabling
// a second factor, adding or removing a passkey — are behind RequireAuth, so
// the login rate limit never saw them. A stolen session cookie was therefore a
// standing invitation to guess the password as fast as the single Argon2 slot
// allowed, with no budget and no audit record. The budget belongs to the
// session, not the client address: the attacker holding that cookie can change
// source address freely, while the session is the thing being abused. A
// successful check clears the count so an operator who mistypes once is not
// left near a limit they never approached.
//
// Entries expire after reauthWindow, which is also when the counter restarts.
// The table is bounded by the sessions the operator (or a thief of one) holds:
// an entry is created only by a request that already passed RequireAuth.
var reauthAttempts = struct {
	mu sync.Mutex
	at map[string]reauthCounter
}{at: make(map[string]reauthCounter)}

type reauthCounter struct {
	n     int
	begun time.Time
}

const (
	reauthBudget = 5
	reauthWindow = 10 * time.Minute
)

// reauthKey names the session a re-authentication attempt belongs to, falling
// back to the client address for a session cookie without an id.
func (s *Server) reauthKey(r *http.Request) string {
	if id := s.sessionID(r); id != "" {
		return "sid:" + id
	}
	ip, _ := s.clientAddr(r)
	return "ip:" + limiterKey(ip)
}

// reserveReauthAttempt charges one guess to this key before the password is
// checked, and reports whether the budget had one to give. Check and charge are
// one critical section: checking first and recording a failure after the
// Argon2 run let a concurrent burst on one session all read the same count and
// get dozens of guesses through a budget of five. The sign-in limiter and
// reservePendingAttempt charge in the same order for the same reason.
func reserveReauthAttempt(key string) (n int, ok bool) {
	now := time.Now()
	reauthAttempts.mu.Lock()
	defer reauthAttempts.mu.Unlock()

	for other, c := range reauthAttempts.at {
		if now.Sub(c.begun) > reauthWindow {
			delete(reauthAttempts.at, other)
		}
	}
	c, found := reauthAttempts.at[key]
	if !found || now.Sub(c.begun) > reauthWindow {
		c = reauthCounter{begun: now}
	}
	if c.n >= reauthBudget {
		reauthAttempts.at[key] = c
		return c.n, false
	}
	c.n++
	reauthAttempts.at[key] = c
	return c.n, true
}

// refundReauthAttempt gives back a reservation whose password was never
// checked (the Argon2 slot could not be reached before loginHashWait).
func refundReauthAttempt(key string) {
	reauthAttempts.mu.Lock()
	defer reauthAttempts.mu.Unlock()
	c, ok := reauthAttempts.at[key]
	if !ok || c.n == 0 {
		return
	}
	c.n--
	if c.n == 0 {
		delete(reauthAttempts.at, key)
		return
	}
	reauthAttempts.at[key] = c
}

// resetReauthAttempts clears the count after a correct current password.
func resetReauthAttempts(key string) {
	reauthAttempts.mu.Lock()
	defer reauthAttempts.mu.Unlock()
	delete(reauthAttempts.at, key)
}

// requireCurrentPassword verifies the current password for the authenticated
// session and handles the refusal response itself. It is the one gate on every
// route that lets a session change the account's credentials or factors.
//
// It answers 429 when the session's re-authentication budget is spent and 503
// when the Argon2 slot could not be reached before loginHashWait, the same
// bound and status the sign-in path uses. A wrong password flashes
// password_wrong and redirects, exactly as each caller used to do itself.
func (s *Server) requireCurrentPassword(w http.ResponseWriter, r *http.Request) bool {
	key := s.reauthKey(r)
	n, allowed := reserveReauthAttempt(key)
	if !allowed {
		slog.Warn("re-authentication rate limit exceeded")
		s.recordLoginEvent(r, shared.EvRateLimited, 0)
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return false
	}

	_, hash := s.cfg.Credentials()
	ctx, cancel := context.WithTimeout(r.Context(), loginHashWait)
	ok, err := verifyPasswordCtx(ctx, r.FormValue("current_password"), hash)
	cancel()
	if err != nil {
		// Not checked at all, so neither a success nor a failure to record;
		// the reservation goes back so a busy server does not spend the budget.
		refundReauthAttempt(key)
		w.Header().Set("Retry-After", "5")
		http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		return false
	}
	if !ok {
		s.recordLoginEvent(r, shared.EvLoginFailed, reauthBudget-n)
		s.setFlash(w, r, "password_wrong")
		http.Redirect(w, r, "/password", http.StatusSeeOther)
		return false
	}
	resetReauthAttempts(key)
	return true
}
