package web

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/gorilla/sessions"
)

// SessionIDKey holds a random per-session identifier, so a session can be
// revoked before it expires on its own.
const SessionIDKey = "sid"

// revokedSessions remembers sessions that were logged out.
//
// Sessions live in a signed cookie: the server keeps no record of them, so
// "log out" only asked the *browser* to drop the cookie. The cookie value
// itself stayed valid for the rest of its lifetime, and anyone still holding it
// — a shared machine, a copied value, a proxy log — remained signed in to a
// firewall's administration interface after the button said they were not.
//
// Entries are held for revocationRetention, after which the cookie is refused
// on its own age and there is nothing left to remember. The set therefore stays
// as small as the number of logouts in the last ten minutes.
//
// That retention is only sound because nothing can renew a revoked cookie's
// age, and any Save of a session re-signs it with a fresh timestamp. The rule is
// held where every save goes through — sessionStore.Save below, under this
// set's lock — not at each caller. See threat-model.md, which states it as an
// invariant.
//
// The set is written to <data_dir>/web/revoked_sessions.json on every logout
// and read back at startup, so a restart inside the retention window no longer
// forgets a logout. Losing the record on a restart was the last gap in this
// control: a copied cookie signed out, a web process restart, and the same
// cookie still inside its ten minutes worked again. The file is in the web
// process's own 0700 state directory and written atomically like
// totp_replay.json. A failed write is logged and the in-memory revocation
// still applies; refusing to log the operator out because the disk is full
// would be a worse trade.
var revokedSessions = struct {
	mu   sync.Mutex
	at   map[string]time.Time
	path string
}{at: make(map[string]time.Time)}

// revokedSessionsFile is the on-disk shape: session id to logout time in Unix
// seconds. Seconds are what the signed cookie's own timestamp uses.
type revokedSessionsFile struct {
	Revoked map[string]int64 `json:"revoked"`
}

// configureRevokedSessions points the revocation set at its state file and
// loads the entries a previous process wrote. Expired entries are dropped on
// load for the same reason revokeSession prunes them: the cookie they name is
// refused on its own age.
func configureRevokedSessions(path string) {
	revokedSessions.mu.Lock()
	defer revokedSessions.mu.Unlock()

	revokedSessions.path = path
	revokedSessions.at = make(map[string]time.Time)
	if path == "" {
		return
	}
	data, err := os.ReadFile(path) // #nosec G304 -- fixed name in this process's own state dir
	if err != nil {
		if !os.IsNotExist(err) {
			slog.Warn("could not read the session revocation store; a session logged out "+
				"before this start may be accepted once more", "path", path, "error", err)
		}
		return
	}
	var f revokedSessionsFile
	if err := json.Unmarshal(data, &f); err != nil {
		slog.Warn("the session revocation store does not parse and is being ignored",
			"path", path, "error", err)
		return
	}
	now := time.Now()
	for sid, ts := range f.Revoked {
		at := time.Unix(ts, 0)
		if sid != "" && now.Sub(at) <= revocationRetention {
			revokedSessions.at[sid] = at
		}
	}
}

// persistRevokedLocked writes the set while its lock is held, so the file
// cannot record an older state than a concurrent logout already returned.
func persistRevokedLocked() {
	if revokedSessions.path == "" {
		return
	}
	f := revokedSessionsFile{Revoked: make(map[string]int64, len(revokedSessions.at))}
	for sid, at := range revokedSessions.at {
		f.Revoked[sid] = at.Unix()
	}
	data, err := json.Marshal(f)
	if err != nil {
		slog.Warn("could not encode the session revocation store", "error", err)
		return
	}
	if err := writeFileAtomic(revokedSessions.path, data, 0600); err != nil {
		slog.Warn("could not persist the session revocation store; a session logged out "+
			"now may work again after a restart", "path", revokedSessions.path, "error", err)
	}
}

// revocationRetention is how long a revocation is remembered: one session
// lifetime and one second. securecookie stamps a cookie in whole seconds and
// accepts it while now-stamp <= SessionLifetime, so a cookie signed in the same
// second as its logout is accepted up to SessionLifetime+1s after it. Exactly
// SessionLifetime, as this was, left that second open.
const revocationRetention = time.Duration(SessionLifetime+1) * time.Second

// newSessionID returns a random identifier for a session.
func newSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// Without a usable identifier the session simply cannot be revoked
		// early; it still expires on its own. Failing the login instead would
		// turn an entropy hiccup into a lockout.
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// revokeSession marks a session identifier as logged out.
func revokeSession(id string) {
	if id == "" {
		return
	}
	now := time.Now()

	revokedSessions.mu.Lock()
	defer revokedSessions.mu.Unlock()

	for sid, at := range revokedSessions.at {
		if now.Sub(at) > revocationRetention {
			delete(revokedSessions.at, sid)
		}
	}
	// Logging out an id that is already revoked changes nothing, and this
	// route is public: replaying one captured cookie must not force a rewrite
	// and fsync of the state file while every session check waits on this lock.
	if at, ok := revokedSessions.at[id]; ok && now.Sub(at) <= revocationRetention {
		return
	}
	revokedSessions.at[id] = now
	persistRevokedLocked()
}

// sessionRevoked reports whether this session was logged out.
func sessionRevoked(id string) bool {
	revokedSessions.mu.Lock()
	defer revokedSessions.mu.Unlock()
	return revokedLocked(id)
}

// revokedLocked is sessionRevoked for a caller already holding the lock.
func revokedLocked(id string) bool {
	if id == "" {
		return false
	}
	at, ok := revokedSessions.at[id]
	return ok && time.Since(at) <= revocationRetention
}

// sessionStore is the session cookie store with one rule added: a save never
// re-signs a revoked identity. The check runs inside Save, under the revocation
// lock, so a logout is either before the save — and the save drops `user` and
// `sid` — or after it, and then the cookie's stamp is no later than the logout.
//
// It was a rule at each call site, and the call sites behind RequireAuth were
// exempt on the ground that a revoked session never reaches them. One in flight
// does: RequireAuth authenticated at the start of the request, renewingWriter
// re-signed the same session when the response began, and a logout in between
// came back as a cookie with the same `user` and `sid` and its age at zero —
// alive one lifetime past the revocation record. The password and second-factor
// re-stamps and /apply/status's renewal had the same gap.
type sessionStore struct{ *sessions.CookieStore }

// Get goes through the request's registry with this store, not the embedded
// one, so the session it returns saves through Save below.
func (s *sessionStore) Get(r *http.Request, name string) (*sessions.Session, error) {
	return sessions.GetRegistry(r).Get(s, name)
}

// New decodes with the embedded store and re-homes the session on this one.
func (s *sessionStore) New(r *http.Request, name string) (*sessions.Session, error) {
	inner, err := s.CookieStore.New(r, name)
	sess := sessions.NewSession(s, name)
	sess.Values, sess.Options, sess.IsNew = inner.Values, inner.Options, inner.IsNew
	return sess, err
}

// Save signs the session, minus a revoked identity.
func (s *sessionStore) Save(r *http.Request, w http.ResponseWriter, sess *sessions.Session) error {
	revokedSessions.mu.Lock()
	defer revokedSessions.mu.Unlock()
	if id, _ := sess.Values[SessionIDKey].(string); revokedLocked(id) {
		delete(sess.Values, SessionUserKey)
		delete(sess.Values, SessionIDKey)
	}
	return s.CookieStore.Save(r, w, sess)
}

// sessionForWrite returns the request's session with a revoked identity removed
// from it, for the paths that save a session without having authenticated it.
//
// Saving re-signs the cookie with a fresh timestamp, and the three public paths
// that save one — setting a flash, setting a flash with a number, and clearing
// a flash in render — kept every value the presented cookie carried. A
// logged-out cookie replayed against POST /login with a wrong password
// therefore came back re-signed: same `user`, same `sid`, age reset to zero.
// One such request every few minutes stayed inside the login rate limit, and
// once the revocation record aged out one SessionLifetime after the logout,
// the refreshed cookie was a working session again.
//
// Keeping the revocation record longer does not close it: the refresh resets
// the cookie's own age too, so there is no finite retention the same loop
// cannot outlast. Dropping the identity before the save does — a flash for an
// anonymous visitor is still a flash. sessionStore.Save now drops it too, at
// the moment of signing; this earlier strip remains so render sees no user in
// a revoked session it reads.
//
// An identity stamped under earlier credentials goes too. The stamp depends on
// the password and the factors alone, so removing a factor again restores the
// old one: a stolen cookie kept fresh in the meantime was a session once more.
func (s *Server) sessionForWrite(r *http.Request) *sessions.Session {
	sess, _ := s.store.Get(r, SessionName)
	if sessionUser(sess, s.currentCredential()) == "" {
		delete(sess.Values, SessionUserKey)
		delete(sess.Values, SessionIDKey)
	}
	return sess
}
