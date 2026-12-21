package web

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jp1337/easywall/internal/shared"
)

// firstRunData is what the wizard renders. Defaults are the answers most hosts
// want, so an operator who reads nothing and presses the button still ends up
// somewhere sensible.
//
// It doubles as what a rejected submission comes back as. Everything except the
// two password fields survives being sent back: an operator who mistypes the
// confirmation and retypes only the passwords must not silently re-stage port
// 22 because their answer of 2222 was thrown away.
type firstRunData struct {
	Username  string
	SSHPort   string
	OpenWeb   bool
	IPv6Mode  shared.IPv6Mode
	Telemetry bool

	// WebPort is the port this page is being served on. It is staged as open,
	// and the wizard says so rather than doing it quietly.
	WebPort string

	// CloseWebPort is the operator switching that off. Phrased as the
	// exception, so an answer that never arrived leaves the port open.
	CloseWebPort bool
}

// firstRunHash is HashPassword, named so a test can count the calls: an
// anonymous POST /firstrun cost a 64 MiB Argon2id run before anything proved
// who was asking, and "the token is checked first" is only true if a refused
// request never reaches this.
var firstRunHash = HashPassword

// defaultSSHPort is what the wizard offers when the operator has not moved SSH.
const defaultSSHPort = "22"

// firstRunKey holds a rejected submission between the POST and the GET that
// re-renders it. Passwords are never put in it.
const firstRunKey = "firstrun"

func (s *Server) handleFirstRunGET(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.IsFirstRun() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, "firstrun.html", "firstrun", &firstRunPage{Form: s.firstRunForm(w, r)})
}

// firstRunForm returns the answers to re-display: the ones just rejected if
// there are any, the defaults otherwise.
func (s *Server) firstRunForm(w http.ResponseWriter, r *http.Request) *firstRunData {
	data := &firstRunData{
		SSHPort:  defaultSSHPort,
		IPv6Mode: shared.IPv6Filter,
		WebPort:  s.webPort(),
	}

	sess, _ := s.store.Get(r, SessionName)
	if raw, ok := sess.Values[firstRunKey].(string); ok && raw != "" {
		delete(sess.Values, firstRunKey)
		_ = sess.Save(r, w)
		var prev firstRunData
		if err := json.Unmarshal([]byte(raw), &prev); err == nil {
			prev.WebPort = data.WebPort
			return &prev
		}
	}
	return data
}

// webPort returns the port easywall-web listens on, or "" if bind_addr cannot
// be read as host:port.
func (s *Server) webPort() string {
	_, port, err := net.SplitHostPort(s.cfg.BindAddr)
	if err != nil {
		slog.Warn("cannot read the listening port from bind_addr", "bind_addr", s.cfg.BindAddr, "error", err)
		return ""
	}
	return port
}

// publicOrigin returns the origin passkeys are bound to: the configured
// hostname over https, plus the port bind_addr names when it is not the
// default for https. WebAuthn treats the origin's port as part of the origin
// but never part of the Relying Party ID, so an installation on :12227 has
// origin https://host:12227 and RP ID host — the two are computed
// separately for exactly that reason.
//
// Built beside webPort, which already parses bind_addr, rather than a second
// time.
//
// This is the port easywall itself listens on, which is not the same thing
// as the port a browser used when a reverse proxy sits in front — see
// docs/_docs/installation/reverse-proxy.md's "Passkeys do not work through
// this". Reading X-Forwarded-Host to close that gap is deliberately not done
// here, for the same reason X-Forwarded-For is only ever believed from a
// listed trusted_proxies entry: there is no equivalent scoping for *which*
// proxy's X-Forwarded-Host to believe, so accepting it from anyone would let
// any client claim any origin. Documented as a limitation instead of worked
// around.
func (s *Server) publicOrigin() string {
	origin := "https://" + s.cfg.Hostname()
	if port := s.webPort(); port != "" && port != "443" {
		origin += ":" + port
	}
	return origin
}

// handleFirstRunPOST validates step 1 and moves the wizard to the TOTP setup
// step — or, with require_second_factor = false, writes the account at once.
// Otherwise nothing is written here: an account with a password and no factor is
// exactly the state 2.18 exists to make unreachable, so the only way to reach
// completeFirstRun's one write is through a confirmed code — see
// beginFirstRunTOTP and handleFirstRunConfirm.
func (s *Server) handleFirstRunPOST(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.IsFirstRun() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.firstRunError(w, r, "internal_error", nil)
		return
	}

	sshPort := strings.TrimSpace(r.FormValue("ssh_port"))
	if sshPort == "" {
		sshPort = defaultSSHPort
	}
	answers := &firstRunData{
		Username:  strings.TrimSpace(r.FormValue("username")),
		SSHPort:   sshPort,
		OpenWeb:   r.FormValue("open_web") != "",
		IPv6Mode:  ipv6ModeFromForm(r.FormValue("ipv6_mode")),
		Telemetry: r.FormValue("telemetry") != "",
		// The hidden "off" is always sent and the switch adds "on".
		CloseWebPort: slices.Equal(r.PostForm["keep_web_port"], []string{"off"}),
	}

	// The setup token before any answer is judged and before the password is
	// hashed. Whoever finished this page first used to own the firewall; the
	// token proves the claimant can read this host's log, where easywall-web
	// printed it at start. First, too, because a refused request must not cost
	// an Argon2id run. PostFormValue and not FormValue: a token in the query
	// string would land in proxy logs and browser history.
	if !s.setupTokenMatches(r.PostFormValue("setup_token")) {
		addr, _ := s.clientAddr(r)
		slog.Warn("first run: refused a submission with a missing or wrong token", "client", addr)
		s.firstRunError(w, r, "firstrun_token_wrong", answers)
		return
	}

	password := r.FormValue("password")
	confirm := r.FormValue("password_confirm")

	switch {
	case answers.Username == "":
		s.firstRunError(w, r, "username_required", answers)
		return
	case password != confirm:
		s.firstRunError(w, r, "password_mismatch", answers)
		return
	}
	if key := passwordPolicyError(password); key != "" {
		s.firstRunError(w, r, key, answers)
		return
	}

	// The port is checked before the account is created: it is the one answer
	// that can lock the operator out of the machine, and it is the one they can
	// still correct while this page is in front of them.
	if _, err := shared.ParsePortNumber(answers.SSHPort); err != nil {
		s.firstRunError(w, r, "firstrun_ssh_port_invalid", answers)
		return
	}

	hash, err := firstRunHash(password)
	if err != nil {
		slog.Error("hash password error", "error", err)
		s.firstRunError(w, r, "internal_error", answers)
		return
	}

	if !s.cfg.RequireSecondFactor {
		s.finishFirstRunWithoutFactor(w, r, answers, hash)
		return
	}

	// Nothing is written yet. The answers and the hash go into memory, the
	// secret is generated, and step 2 is rendered as this POST's own response —
	// not a GET with a URL, so a reload cannot mint a second secret. The
	// account is created only once a code confirms it; see
	// handleFirstRunConfirm and completeFirstRun.
	s.beginFirstRunTOTP(w, r, answers, hash)
}

// finishFirstRunWithoutFactor writes the account from step 1 alone, for a host
// that set require_second_factor = false. A factor can be added later on
// /password.
func (s *Server) finishFirstRunWithoutFactor(w http.ResponseWriter, r *http.Request, answers *firstRunData, hash string) {
	written, staged, saveErr := s.completeFirstRun(w, r, FirstRunAccount{
		Username:     answers.Username,
		PasswordHash: hash,
		Telemetry:    answers.Telemetry,
	}, answers)
	switch {
	case saveErr != nil:
		s.firstRunError(w, r, "save_error", answers)
		return
	case !written:
		return // completeFirstRun already answered: another setup won
	case staged:
		s.setFlash(w, r, "firstrun_done")
	default:
		s.setFlash(w, r, "firstrun_account_choices_failed")
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// setupTokenMatches compares what the claimant typed with the token this
// process printed at start. given is trimmed of surrounding quotes, quote
// marks and whitespace first — first-run.md says "paste the value after
// `"token":`", which a careless copy takes literally, quotes and all, and a
// paste can carry a trailing newline or tab. Both sides then go through
// decodeTOTPSecret, so a token pasted with its spaces, in lower case or with
// dashes still matches, and the comparison is on the decoded bytes, in
// constant time. No token held — the process started with an account —
// matches nothing.
func (s *Server) setupTokenMatches(given string) bool {
	if s.setupToken == "" {
		return false
	}
	want, err := decodeTOTPSecret(s.setupToken)
	if err != nil {
		return false
	}
	given = strings.Trim(given, "\"' \t\r\n")
	got, err := decodeTOTPSecret(given)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// completeFirstRun performs the one write and, best-effort, the staging that
// follows it. written is whether the account now exists; staged is whether
// applyFirstRunChoices also succeeded.
//
// finishFirstRunEnrolled calls it with a TOTP secret already shown to the
// operator — either confirmed against a code, or accepted as-is through the
// recovery-code escape when no code ever will verify.
// finishFirstRunWithoutFactor calls it with none, and only when the host set
// require_second_factor = false. The two-bool return matters because the first
// has eight recovery codes that must reach the operator
// regardless of what happened to the ports and the IPv6 mode — collapsing
// written and staged into one bool would silently discard codes already
// generated and hashed to disk.
//
// A staging failure does not redirect from here for exactly that reason: only
// the caller knows whether it still has something to show before the
// operator is sent to /login.
//
// The account is written first and the choices staged afterwards, because the
// wizard closes the moment a password exists: an operator with an account can
// still get in and set the rest by hand, whereas an operator without one
// cannot get in at all.
//
// The write failure returned as saveErr is deliberately *not* answered from
// here, unlike the ErrAlreadySetUp race just above it. That race ends the same
// way regardless of who called this — the account now belongs to whoever won
// it, so /login is right either way. A genuine write failure does not: the
// caller has a secret already shown to the operator, and sending it back to
// step 1 mints a fresh one and orphans that pairing — see
// finishFirstRunEnrolled for how it answers that case.
func (s *Server) completeFirstRun(w http.ResponseWriter, r *http.Request, a FirstRunAccount, answers *firstRunData) (written, staged bool, saveErr error) {
	if err := s.cfg.SaveFirstRun(a); err != nil {
		if errors.Is(err, ErrAlreadySetUp) {
			slog.Warn("first run: a second setup arrived after the account existed")
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return false, false, nil
		}
		slog.Error("save credentials error", "error", err)
		return false, false, err
	}
	// The wizard asked about counting, ticked or not: the dashboard must not ask
	// again on this minor version (spec 2.28 D4).
	s.recordTelemetryAnswer(false)

	if err := s.applyFirstRunChoices(answers); err != nil {
		slog.Warn("first run: could not stage the initial choices", "error", err)
		return true, false, nil
	}
	return true, true, nil
}

// applyFirstRunChoices stages the ports and saves the IPv6 mode.
//
// Staged, never applied. easywall's model is that rules go live only through a
// deliberate apply with a window to undo it, and the first run is the worst
// moment to make an exception: nobody has yet checked that they can still reach
// the machine.
func (s *Server) applyFirstRunChoices(a *firstRunData) error {
	tcp := []shared.PortRule{{Port: a.SSHPort, Description: "SSH", SSH: true}}

	// The port this page is being served on. Without it the first apply cuts
	// off the interface the operator is standing in: the input policy is drop,
	// nothing opens 12227 by itself, and the acceptance window then rolls the
	// whole apply back. The operator sees an apply that will not stick and no
	// stated reason for it. Behind a tunnel or a proxy on this host none of that
	// happens, and the operator may say so.
	if p := s.webPort(); p != "" && p != a.SSHPort && !a.CloseWebPort {
		tcp = append(tcp, shared.PortRule{Port: p, Description: "easywall web interface"})
	}

	if a.OpenWeb {
		tcp = append(tcp,
			shared.PortRule{Port: "80", Description: "HTTP"},
			shared.PortRule{Port: "443", Description: "HTTPS"},
		)
	}
	if err := s.client.SaveRules("tcp", tcp); err != nil {
		return err
	}

	// Read before write: SaveSettings replaces the whole section, and answering
	// one question is not a reason to reset the Docker settings with it.
	settings, err := s.client.GetSettings()
	if err != nil {
		return err
	}
	settings.IPv6.Mode = a.IPv6Mode
	return s.client.SaveSettings(*settings)
}

// firstRunError re-renders the wizard with a message, keeping every answer
// except the passwords.
func (s *Server) firstRunError(w http.ResponseWriter, r *http.Request, flash string, answers *firstRunData) {
	if answers != nil {
		if encoded, err := json.Marshal(answers); err == nil {
			sess, _ := s.store.Get(r, SessionName)
			sess.Values[firstRunKey] = string(encoded)
			_ = sess.Save(r, w)
		}
	}
	s.setFlash(w, r, flash)
	http.Redirect(w, r, "/firstrun", http.StatusSeeOther)
}

// firstRunSetup is the setup step's page data. Non-nil only on that step.
type firstRunSetup struct {
	QR         template.URL
	SecretText string
	ServerTime string

	// Failed mirrors pendingFirstRun.Failed: whether a submitted code has
	// already missed once against this pending entry. The template shows the
	// recovery-code escape only when this is true — see the doc comment on
	// pendingFirstRun.Failed for why it is not offered from the first render.
	Failed bool
}

// firstRunPage is what firstrun.html reads once the wizard has more than one
// state. Form is the answers to re-display; Setup and Codes are each non-nil on
// exactly one step.
type firstRunPage struct {
	Form  *firstRunData
	Setup *firstRunSetup
	Codes []string
}

// beginFirstRunTOTP generates a secret and shows it. Nothing is stored.
func (s *Server) beginFirstRunTOTP(w http.ResponseWriter, r *http.Request, answers *firstRunData, hash string) {
	secret, err := newTOTPSecret()
	if err != nil {
		slog.Error("could not generate a TOTP secret", "error", err)
		s.firstRunError(w, r, "internal_error", answers)
		return
	}

	// A fresh random id rather than the session's own: during the first run
	// there is no session id at all. SessionIDKey is only set at login, and the
	// wizard runs before an account — let alone a session — exists. This is why
	// the pending entry is keyed here rather than by s.sessionID(r) the way
	// pendingSecrets in handler_2fa.go keys its entries.
	id := newFirstRunPendingID()
	firstRunPendingStore(id, pendingFirstRun{
		Answers:      *answers,
		PasswordHash: hash,
		Secret:       secret,
		Issued:       time.Now(),
	})

	sess, _ := s.store.Get(r, SessionName)
	sess.Values[firstRunPendingKey] = id
	if err := sess.Save(r, w); err != nil {
		slog.Error("could not record the pending first run", "error", err)
		s.firstRunError(w, r, "internal_error", answers)
		return
	}

	s.renderFirstRunSetup(w, r, id, answers, secret)
}

// renderFirstRunSetup draws the setup step, with the same secret, so a wrong
// code or a failed write does not cost the operator their pairing.
//
// Every render refreshes the pending entry's Issued stamp, so the ten minutes
// it is held for measures inactivity on this step rather than total elapsed
// time since the QR code first appeared — see firstRunPendingRefresh for the
// guard against reviving one that had already timed out.
func (s *Server) renderFirstRunSetup(w http.ResponseWriter, r *http.Request, id string, answers *firstRunData, secret string) {
	firstRunPendingRefresh(id)
	// A second lookup rather than a parameter threaded through every caller:
	// beginFirstRunTOTP calls this the moment the entry is stored, when Failed
	// is always false, and handleFirstRunConfirm calls it after marking Failed
	// true on the very same entry — reading it back here is what keeps this
	// function from needing to know which of those two callers it is.
	p, _ := firstRunPendingLookup(id)
	qrURI, err := qrPNGDataURI(otpauthURI(answers.Username, secret))
	if err != nil {
		slog.Error("could not render the QR code", "error", err)
		s.firstRunError(w, r, "internal_error", answers)
		return
	}
	s.render(w, r, "firstrun.html", "firstrun", &firstRunPage{
		Form: answers,
		Setup: &firstRunSetup{
			// #nosec G203 -- qrURI is "data:image/png;base64," followed by base64
			// of PNG bytes this process just encoded; base64 output is
			// [A-Za-z0-9+/=], so nothing from the form can leave the attribute.
			// template.URL is the escaper's sanctioned bypass — a plain string is
			// silently defanged to #ZgotmplZ and the code never renders.
			QR:         template.URL(qrURI), //nolint:gosec // G203 — see above
			SecretText: formatTOTPSecret(secret),
			ServerTime: time.Now().UTC().Format("2 Jan 2006, 15:04:05 MST"),
			Failed:     p.Failed,
		},
	})
}

// pendingFirstRunFor returns the half-finished setup this request carries.
func (s *Server) pendingFirstRunFor(r *http.Request) (string, pendingFirstRun, bool) {
	sess, err := s.store.Get(r, SessionName)
	if err != nil {
		return "", pendingFirstRun{}, false
	}
	id, _ := sess.Values[firstRunPendingKey].(string)
	p, ok := firstRunPendingLookup(id)
	return id, p, ok
}

// firstRunExpired answers a request whose pending entry did not check out —
// gone entirely, or aged past firstRunPendingLifetime. Ten minutes is not
// generous for "install an authenticator app, scan, mistype twice, read the
// server time", and the escape hatch exists precisely so a clock cannot cost
// an account; it must not itself dead-end into a blank wizard with no
// explanation.
//
// The same totp_setup_expired handle2FAConfirm already uses for the
// equivalent case on the password page. The answers are restored when there
// are any to restore: firstRunPendingLookup returns a populated-but-expired
// entry when one exists, and the zero value when there was never anything to
// find, and stashing that zero value would blank the form's defaults rather
// than leave them alone.
func (s *Server) firstRunExpired(w http.ResponseWriter, r *http.Request, p pendingFirstRun) {
	var stash *firstRunData
	if !p.Issued.IsZero() {
		stash = &p.Answers
	}
	s.firstRunError(w, r, "totp_setup_expired", stash)
}

// handleFirstRunConfirm checks the code and, only then, writes.
func (s *Server) handleFirstRunConfirm(w http.ResponseWriter, r *http.Request) {
	id, p, ok := s.pendingFirstRunFor(r)
	if !ok {
		s.firstRunExpired(w, r, p)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.firstRunError(w, r, "internal_error", &p.Answers)
		return
	}

	raw, err := decodeTOTPSecret(p.Secret)
	if err != nil {
		slog.Error("a secret this process generated does not decode", "error", err)
		s.firstRunError(w, r, "internal_error", &p.Answers)
		return
	}

	// The wide window first, so a right code against a wrong clock is told the
	// truth rather than "wrong code".
	_, offset, hit := matchTOTP(raw, time.Now(), strings.TrimSpace(r.FormValue("code")), totpWindowEnrol)
	switch {
	case !hit:
		// firstrun_totp_code_wrong, not the shared totp_code_wrong: this page
		// points at the server time it is already showing, because the most
		// common cause here is a board with no RTC, still at the epoch until
		// NTP catches up — and unlike /password, there is no account yet to
		// fall back to a recovery code with. Marked failed before the
		// re-render: this is what turns on the recovery-code escape on the
		// step the operator is about to see again — see handleFirstRunRecover.
		firstRunPendingMarkFailed(id)
		s.setFlash(w, r, "firstrun_totp_code_wrong")
		s.renderFirstRunSetup(w, r, id, &p.Answers, p.Secret)
		return
	case offset < -totpWindowLogin || offset > totpWindowLogin:
		// Diagnosed here (±5 minutes), but only ±30 seconds is ever accepted —
		// see totpWindowLogin. Everything between those two is a right code
		// this handler will still never take, so it gets the same escape as
		// !hit for the same reason: there is no account yet to fall back to a
		// recovery code with, and a clock stuck in this band is otherwise a
		// dead end identical to the one !hit already fixed.
		firstRunPendingMarkFailed(id)
		s.setFlashN(w, r, clockSkewKey(offset), skewMinutes(offset))
		s.renderFirstRunSetup(w, r, id, &p.Answers, p.Secret)
		return
	}

	s.finishFirstRunEnrolled(w, r, id, p)
}

// finishFirstRunEnrolled writes the account with the secret already on
// screen and shows the recovery codes generated for it — the one ending both
// a confirmed code (handleFirstRunConfirm) and the recovery-code escape
// (handleFirstRunRecover) share. Either caller already knows p.Secret has
// been placed in front of the operator; this is only ever the point at which
// it also gets stored.
func (s *Server) finishFirstRunEnrolled(w http.ResponseWriter, r *http.Request, id string, p pendingFirstRun) {
	plain, hashes, err := newRecoveryCodes()
	if err != nil {
		slog.Error("could not generate recovery codes", "error", err)
		s.firstRunError(w, r, "internal_error", &p.Answers)
		return
	}

	written, staged, saveErr := s.completeFirstRun(w, r, FirstRunAccount{
		Username:       p.Answers.Username,
		PasswordHash:   p.PasswordHash,
		Telemetry:      p.Answers.Telemetry,
		TOTPSecret:     p.Secret,
		RecoveryHashes: hashes,
	}, &p.Answers)
	if !written {
		// The entry deliberately survives a failed write: otherwise the operator
		// retypes a password and re-pairs a phone because a disk was briefly full.
		//
		// saveErr is nil on the ErrAlreadySetUp race, which completeFirstRun has
		// already answered with a redirect to /login — nothing more to do here.
		// A real write failure gets a response of its own: the same secret shown
		// again, with the message that names what actually failed. Answering with
		// save_error's redirect to /firstrun instead — the shape this used to
		// take — would strand the pending entry: step 1 has no way back to step 2,
		// and the retyped submission that follows mints a fresh secret, orphaning
		// the pairing the operator just made.
		if saveErr != nil {
			s.setFlash(w, r, "totp_not_saved")
			s.renderFirstRunSetup(w, r, id, &p.Answers, p.Secret)
		}
		return
	}
	firstRunPendingClear(id)

	// The codes reach the operator whatever happened to staged: they were
	// generated and hashed into the account the moment it was written, and
	// there is no second chance to see them. A ports/IPv6 failure here must
	// not cost the operator their only look at a second factor's recovery
	// codes — see completeFirstRun.
	if staged {
		s.setFlash(w, r, "firstrun_done")
	} else {
		s.setFlash(w, r, "firstrun_done_choices_failed")
	}
	s.render(w, r, "firstrun.html", "firstrun", &firstRunPage{Form: &p.Answers, Codes: plain})
}

// handleFirstRunRecover finishes setup when handleFirstRunConfirm has already
// marked this pending entry Failed — a code outside the ±5-minute window it
// searches at all (most often a clock with no RTC, still wherever it booted
// to), or one it found but will never accept (the diagnosed-but-not-accepted
// band between ±30 seconds and ±5 minutes; see totpWindowLogin). It writes
// the account with the very secret already shown on this step, so the
// authenticator just paired starts working the moment the clock is fixed;
// nothing is re-enrolled. See finishFirstRunEnrolled for the write itself.
//
// Reachable only once this pending entry has failed at least one code
// (p.Failed) — offered from the first render, this would be the path of
// least resistance rather than the escape hatch it is, and a request that
// arrives here without that history is sent back to the setup step instead
// of being rewarded with an account. ack is the deliberate act the template's
// required checkbox provides; a request missing it is refused the same way.
func (s *Server) handleFirstRunRecover(w http.ResponseWriter, r *http.Request) {
	id, p, ok := s.pendingFirstRunFor(r)
	if !ok {
		s.firstRunExpired(w, r, p)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.firstRunError(w, r, "internal_error", &p.Answers)
		return
	}
	if !p.Failed || r.PostFormValue("ack") == "" {
		s.renderFirstRunSetup(w, r, id, &p.Answers, p.Secret)
		return
	}

	// The only record that will ever explain a stored TOTP secret nobody has
	// verified: without this line, the wizard writes an account through this
	// route and logs nothing at all. Neither the secret nor the recovery codes
	// belong in a log line.
	slog.Info("first run: account created via the recovery-code escape, without a verifying code", "username", p.Answers.Username)

	s.finishFirstRunEnrolled(w, r, id, p)
}
