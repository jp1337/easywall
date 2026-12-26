package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A logout that survives only in memory works again after a restart. The
// revocation set is persisted in the web state file and loaded at startup.
func TestRevokedSessionsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revoked_sessions.json")
	configureRevokedSessions(path)
	t.Cleanup(func() { configureRevokedSessions("") })

	sid := newSessionID()
	revokeSession(sid)
	if !sessionRevoked(sid) {
		t.Fatal("setup: the session was not revoked")
	}

	// What a restarted process does: drop the in-memory set and read the file.
	configureRevokedSessions(path)
	if !sessionRevoked(sid) {
		t.Error("a session revoked before the restart was accepted after it")
	}

	var f revokedSessionsFile
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own temp file
	if err != nil {
		t.Fatalf("read revocation store: %v", err)
	}
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("parse revocation store: %v", err)
	}
	if _, ok := f.Revoked[sid]; !ok {
		t.Errorf("the revocation store does not name the revoked session: %v", f.Revoked)
	}
}

// An entry older than a session lifetime names a cookie refused on its own age,
// so loading the file must drop it rather than grow the set.
func TestRevokedSessionsLoadDropsExpiredEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revoked_sessions.json")
	stale, fresh := newSessionID(), newSessionID()
	data, err := json.Marshal(revokedSessionsFile{Revoked: map[string]int64{
		stale: time.Now().Add(-2 * time.Duration(SessionLifetime) * time.Second).Unix(),
		fresh: time.Now().Unix(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	configureRevokedSessions(path)
	t.Cleanup(func() { configureRevokedSessions("") })

	if sessionRevoked(stale) {
		t.Error("an expired revocation was loaded")
	}
	if !sessionRevoked(fresh) {
		t.Error("a fresh revocation was not loaded")
	}
}

// The logout route writes the revocation store in the server's own state dir.
func TestLogoutPersistsTheRevocation(t *testing.T) {
	s := newTestServer(t, newFakeCore(t))
	cookie := makeAuthCookie(t, s)

	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(cookie)
	sid := s.sessionID(req)
	if sid == "" {
		t.Fatal("setup: the auth cookie carries no session id")
	}

	if rec := doRequest(s, "POST", "/logout", nil, cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("logout got %d, want 303", rec.Code)
	}
	configureRevokedSessions(s.cfg.RevokedSessionsPath())
	t.Cleanup(func() { configureRevokedSessions("") })
	if !sessionRevoked(sid) {
		t.Error("logout did not persist the revocation to the state file")
	}
}
