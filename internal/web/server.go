package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/gorilla/sessions"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/time/rate"

	"github.com/jp1337/easywall/internal/shared"
)

// PageData is passed to every template render call.
type PageData struct {
	Flash string
	User  string
	Page  string // current page for nav active state
	Nonce string // CSP nonce for the theme-init inline script
	Demo  bool   // true when running with the in-memory mock (banner)
	Lang  string // language actually served, for <html lang>

	// Langs lists the languages on offer, with the current one marked. Empty when
	// only one locale file is installed, in which case the switcher is not drawn.
	Langs []languageOption

	// Path is where the language switcher returns to, query included: on /ports the
	// open tab is ?type=, and losing it moves the operator to a different tab.
	Path string

	// Strings carries the translations app.js needs. It builds some text in the
	// browser — toast bodies, the polled apply state, the placeholders on a row
	// added client-side — which is not in the rendered HTML to read back out.
	Strings map[string]string

	// Asset is appended to every versioned static URL — the stylesheet and both
	// scripts. Without it an operator who upgrades easywall keeps the cached
	// copy from the previous version and sees a broken interface until they
	// force-reload. It was on the stylesheet alone for a while, which was the
	// worse of the two states: the new stylesheet arrived and app.js did not,
	// so the upgraded page ran the previous release's JavaScript.
	Asset string

	// Version is the release this binary is, for the operator to read. Asset
	// above holds the same value today and is not the same field: Asset hangs
	// off asset URLs and may become a build hash tomorrow without anyone
	// thinking about it, and displaying the version through it is the coupling
	// that produces "easywall v3f9a1c" on the first build hash.
	Version string

	// ReleaseVersion is Version with the `git describe` suffix removed — the
	// release a build belongs to, and what the topbar chip shows. The chip is
	// capped at 18ch and rendered `v2.14.0-44-g5…` for every build off a tag,
	// which reads as broken data rather than as a build detail. Version still
	// reaches the chip's `title`, so nothing is lost.
	ReleaseVersion string

	Data interface{}

	// FlashN is the one number a flash may carry: how many recovery codes are
	// left. A flash is a message id, not a sentence, so the count travels beside
	// it rather than inside it.
	FlashN int

	// FlashName is the one name a flash may carry: the country /apply waits
	// for (2.26), already in the request's language.
	FlashName string

	// Panic is true while the core reports that this installation is
	// deliberately unfiltered. It is on PageData rather than on one handler's
	// data because the banner it drives belongs on every page: a warning only
	// the dashboard carries is one an operator does not see, and not seeing it
	// is the whole problem with panic mode.
	Panic bool

	// AcceptancePending and AcceptanceRemaining drive the topbar chip. On
	// PageData rather than on one handler's data for the same reason Panic is:
	// an operator who opens /ports during the window must not lose the clock,
	// and a countdown only the apply page carries is one they navigate away from.
	AcceptancePending   bool
	AcceptanceRemaining int
}

// Server is the easywall web frontend.
type Server struct {
	cfg    *Config
	client *CoreClient
	store  sessions.Store
	// pending holds the login's intermediate state. Separate from store on
	// purpose — see newPendingStore.
	pending sessions.Store
	// replay remembers the last accepted TOTP step, so a code cannot be used
	// twice inside its own thirty-second validity window.
	replay *totpReplay

	// totpBudget bounds authenticator codes for the account, whatever address
	// they come from. The per-address limit alone left somebody who knows the
	// password 65,536 /64s in one /48, and 1,680 codes were checked in 20
	// seconds. Every code counts, a right one too: one is returned every ten
	// minutes. Passkeys and recovery codes stay open, so whoever empties this
	// does not lock the operator out.
	totpBudget *rate.Limiter
	// totpPaused spaces the notification about that.
	totpPaused rate.Sometimes
	// passkeys holds every enrolled passkey; see passkeystore.go. passkeyCount
	// below reads its count, and Task 12/13 add and verify against it.
	passkeys *passkeyStore
	// passkeyPending carries the challenge between a registration ceremony's
	// Begin and Finish steps; see handler_passkey.go. Separate from pending
	// above for the same reason pending is separate from store: a different
	// cookie path (/password, not /login) and a different lifetime, and mixing
	// an unrelated ceremony's state into either existing cookie is exactly the
	// kind of cross-purpose store newPendingStore's own comment warns against.
	passkeyPending sessions.Store
	// loginPasskeyPending carries the challenge between a login ceremony's Begin
	// and Finish steps — the same shape as passkeyPending above, at a different
	// path: Path /login, so it reaches /login/passkey/begin and /finish, and a
	// different cookie name so a request is never ambiguous about which of the
	// three in-progress states (this one, a half-finished enrolment, or the
	// pendingLogin state itself) it is in the middle of.
	loginPasskeyPending sessions.Store
	bundle              *i18n.Bundle
	// localeStatus is loaded once here, beside the bundle, rather than per
	// request: whether a language has been reviewed cannot change without a
	// restart, so reading status.json on every render would be waste. A code
	// absent from it — including every code when the file itself is absent —
	// counts as not reviewed.
	localeStatus map[string]LocaleStatus
	tmpl         *template.Template
	router       chi.Router
	httpSrv      *http.Server
	version      *shared.Checker
	certs        *certManager

	// acmeSrv is the HTTP-01 challenge listener on port 80, non-nil only while
	// tls.acme is on and Start has run. See acme.go.
	//
	// atomic.Pointer, not a plain field: cmd/easywall-web runs Start() in its
	// own goroutine and calls Stop() from the one that caught the signal —
	// exactly the shape TestStartWithACMEConfiguredDoesNotPanic exercises —
	// so the write in startACMEChallengeListener and the read in
	// stopACMEChallengeListener are genuinely concurrent. -race found this
	// one; a plain *http.Server did not fail in the wild only because the
	// window between "Start assigns it" and "a signal arrives" is narrow, not
	// because it was safe.
	acmeSrv atomic.Pointer[http.Server]

	// passkeyCount counts enrolled passkeys for factorCount. A function and
	// not a *Config method, so newFactorTestServer's fixture can still set it
	// directly to a fixed count without a passkey store behind it; NewServer
	// points it at s.passkeys below.
	passkeyCount func() int

	// telemetry is nil in demo mode. The public demo is reset every few hours,
	// which would give it a fresh identifier each time and manufacture several
	// installations a day — in a count whose whole value is being small enough
	// to mean something.
	telemetry     *shared.Reporter
	telemetryStop chan struct{}
	telemetryOnce sync.Once

	// feedStore is the feeds' web state — validators, failures, own feeds —
	// read by the blocklist page in every mode. feeds fetches them: nil in
	// demo mode, which makes no outbound request (spec §3).
	feedStore *feedStore
	feeds     *feedRunner
	feedStop  chan struct{}
	feedOnce  sync.Once
	// feedDone closes when the runner has returned; Stop waits for it once
	// Start has launched it, so no refresh still writes into data_dir/web after
	// Stop returns (a country download finishing late did, in CI).
	feedDone    chan struct{}
	feedStarted atomic.Bool

	// lookup names each /blocked row's country (2.27). nil when web.toml
	// says country_lookup = false — on by default. The feed runner loads and
	// refreshes it.
	lookup *countryLookup

	// events carries login events to the core without a request waiting on one.
	events     *auditEvents
	eventsStop chan struct{}
	eventsOnce sync.Once

	// notify posts to the operator's webhook or ntfy topic. nil when no kind is
	// configured and in demo mode — the public demo makes no outbound request.
	//
	// Guarded by notifyMu, and never read directly: rebuildNotifier writes it on
	// a request goroutine (the settings page saves, then rebuilds) while
	// runNotifier and the login tap read it on theirs. Use currentNotifier().
	notifyMu   sync.RWMutex
	notify     *notifier
	notifyStop chan struct{}
	notifyOnce sync.Once
	// notifySeen, not notifyState: a field with the same name as its type
	// compiles but reads badly at every use site. Touched only by runNotifier's
	// goroutine, so it needs no lock of its own.
	notifySeen  notifyState
	notifyBurst *loginBurst
	// notifyLast records the outcome of the most recent delivery, for the page
	// to show. A notification that fails silently is worse than none.
	//
	// In memory, so it resets on restart — this answers spec § 10.3. A file in
	// data_dir would survive, and would then show an operator a delivery that
	// happened under a configuration that may no longer exist. What the line is
	// for is "is my endpoint working right now", and a process that has just
	// started has not tried yet and should say so.
	notifyLastMu  sync.Mutex
	notifyLastAt  time.Time
	notifyLastErr string

	// statusMu, statusCached and statusAt hold one GET_STATUS for a moment, so
	// the panic banner and the acceptance chip — which every authenticated
	// render draws — do not each pay a socket round trip.
	//
	// carried-forward recorded the cost before the chip made it a requirement:
	// Enforcing() can block behind a whole apply cycle, up to 30 s, during which
	// every page stalls for the 5 s client deadline and render swallows the
	// error, so the banner disappears exactly when the core is busiest. With a
	// countdown on every page that stall would eat the countdown too.
	//
	// Only render reads this. Handlers that act on the status — the apply page,
	// the /apply/status poll — ask the core directly, because a two-second-old
	// answer is fine for a chip that ticks locally and is not fine for a page
	// deciding which button to draw.
	statusMu     sync.Mutex
	statusCached *shared.FirewallStatus
	statusAt     time.Time

	// setupToken is what /firstrun asks for before it creates the account:
	// proof that the claimant can read this host's log. Set only when the
	// process starts with no account, printed once, held nowhere else — a
	// restart prints a new one, which is also the way back from a lost line.
	setupToken string
}

// statusTTL is how long one GET_STATUS answer serves the per-render banner and
// chip. Two seconds, matching the apply page's own poll interval: the chip ticks
// locally between polls and takes the server's number as the correction, so a
// number up to two seconds stale is corrected before it can drift further.
//
// A var, not a const: a test driving the notifier through statusForRender()
// would otherwise wait two seconds per transition, and this cache exists for
// render latency rather than as a contract anything depends on.
var statusTTL = 2 * time.Second

// statusForRender returns the status for the banner and the chip, from cache
// when it is fresh. nil when the core could not be reached — render treats that
// as "draw neither", which is what it already did with the error it swallowed.
func (s *Server) statusForRender() *shared.FirewallStatus {
	s.statusMu.Lock()
	if s.statusCached != nil && time.Since(s.statusAt) < statusTTL {
		cached := s.statusCached
		s.statusMu.Unlock()
		return cached
	}
	s.statusMu.Unlock()

	// Asked for outside the lock, deliberately. SendCommand dials a fresh
	// connection and can block for as long as the core is busy — up to the
	// client deadline — and holding statusMu across it would queue every
	// concurrent render behind one slow round trip. That is the stall this
	// cache exists to remove, reintroduced at a narrower point. Several
	// renders arriving on a cold cache each pay their own GetStatus, which is
	// exactly what happened before the cache and is bounded by the TTL.
	status, err := s.client.GetStatus()
	if err != nil {
		// Not cached: a blip must not be served to everyone for the whole TTL.
		return nil
	}

	s.statusMu.Lock()
	s.statusCached, s.statusAt = status, time.Now()
	s.statusMu.Unlock()
	return status
}

// NewServer initialises the web server with all dependencies.
func NewServer(cfg *Config) (*Server, error) {
	if err := os.MkdirAll(cfg.SSLDir, 0750); err != nil {
		return nil, fmt.Errorf("create ssl dir: %w", err)
	}

	// TLS certificate — generated on first start, and kept current from here on
	// by the manager rather than only at process start.
	certs, err := newCertManager(cfg)
	if err != nil {
		return nil, fmt.Errorf("configure TLS certificate: %w", err)
	}
	if err := certs.ensure(); err != nil {
		return nil, fmt.Errorf("generate TLS cert: %w", err)
	}

	var client *CoreClient
	if cfg.DemoMode {
		slog.Info("demo mode active — using in-memory mock instead of core socket")
		client = NewDemoClient()
	} else {
		client = NewCoreClient(cfg.SocketPath)
	}

	store := newSessionStore(cfg.SessionKey)
	pending := newPendingStore(cfg.SessionKey)

	bundle := NewBundle(cfg.LocalesDir())

	// A missing status.json yields an empty map rather than an error, and an
	// absent entry reads as not reviewed — see LoadLocaleStatus. A malformed
	// one is handled the same way NewBundle treats a broken locale file: it
	// names nothing load-bearing — no translated text, no routing, nothing
	// that touches nftables or authentication, only whether a human ticked a
	// review box — so it is logged and survived rather than refused. This is
	// the interface an operator reaches for when locked out of everything
	// else; a typo in review metadata must not add one more way to be locked
	// out. Every language then reports unreviewed, which is the same
	// understating direction the design already takes for an absent entry.
	localeStatus, err := LoadLocaleStatus(cfg.LocalesDir())
	if err != nil {
		slog.Warn("locale status not loaded; every language will show as unreviewed",
			"dir", cfg.LocalesDir(), "error", err)
		localeStatus = map[string]LocaleStatus{}
	}

	prepareStateDir(cfg.DataDir)
	configureRevokedSessions(cfg.RevokedSessionsPath())

	s := &Server{
		cfg:                 cfg,
		client:              client,
		store:               store,
		pending:             pending,
		replay:              newTOTPReplay(cfg.TOTPReplayPath()),
		totpBudget:          newTOTPBudget(),
		totpPaused:          rate.Sometimes{Interval: time.Hour},
		passkeys:            newPasskeyStore(cfg.PasskeysPath()),
		passkeyPending:      newPasskeyPendingStore(cfg.SessionKey),
		loginPasskeyPending: newLoginPasskeyPendingStore(cfg.SessionKey),
		bundle:              bundle,
		localeStatus:        localeStatus,
		version:             shared.NewChecker(cfg.VersionCachePath(), cfg.UpdateCheckEnabled()),
		certs:               certs,
	}
	s.passkeyCount = func() int { return len(s.passkeys.all()) }

	// Only while no account exists; automation that writes password directly
	// never sees one. Warn, so it survives any log filter an operator sets, and
	// the phrase "setup token" is what docs and CI grep for.
	if cfg.IsFirstRun() {
		raw, err := newTOTPSecret()
		if err != nil {
			return nil, fmt.Errorf("generate the setup token: %w", err)
		}
		s.setupToken = formatTOTPSecret(raw)
		slog.Warn("first run: enter this setup token at /firstrun to create the account", "token", s.setupToken)
	}

	if !cfg.DemoMode {
		s.telemetry = shared.NewReporter(cfg.TelemetryStatePath(), cfg.TelemetryEnabled)
		s.telemetryStop = make(chan struct{})
	}

	s.feedStore = newFeedStore(cfg.FeedStatePath())
	if cfg.DemoMode {
		// In memory and never written: the demo's rows show every status a
		// card can show, and nothing a visitor does changes them.
		s.feedStore = newDemoFeedStore(time.Now())
	} else {
		s.feeds = newFeedRunner(client, s.feedStore)
		s.feedStop = make(chan struct{})
		s.feedDone = make(chan struct{})
	}
	switch {
	case cfg.CountryLookup && cfg.DemoMode:
		s.lookup = newDemoCountryLookup(s.feedStore)
	case cfg.CountryLookup:
		s.lookup = newCountryLookup(cfg.CountryTablePath(), s.feedStore)
		s.feeds.lookup = s.lookup
	}

	s.events = newAuditEvents(client, cfg.DemoMode)
	s.eventsStop = make(chan struct{})

	s.notifyBurst = newLoginBurst()
	s.events.onBurst = s.notifyLoginFailure
	s.rebuildNotifier()
	s.notifyStop = make(chan struct{})

	// Non-fatal here so tests can build a Server without the asset tree; Start()
	// refuses to serve without it.
	tmpl, err := loadTemplates(cfg.TemplatesDir())
	if err != nil {
		slog.Warn("templates not loaded", "dir", cfg.TemplatesDir(), "error", err)
	} else {
		s.tmpl = tmpl
	}

	s.router = s.buildRouter(cfg)
	s.httpSrv = &http.Server{
		Addr:    cfg.BindAddr,
		Handler: s.router,
		// A request that waits on the core synchronously — POST /import and
		// POST /validate — cannot be cut off before shared.CommandTimeout gives
		// up on the same command, or a reply the core finishes writing never
		// gets written: the client would report a dropped connection for an
		// import that had already succeeded. 10s of margin on top covers this
		// handler's own work assembling the response.
		ReadTimeout:  15 * time.Second,
		WriteTimeout: writeTimeout(),
		IdleTimeout:  60 * time.Second,
		// Read before anybody has signed in; Go's default is 1 MB.
		MaxHeaderBytes: maxHeaderBytes,
		// The certificate comes from the manager on every handshake instead of
		// being read once from disk, so a renewed or replaced certificate takes
		// effect without restarting the service.
		TLSConfig: &tls.Config{
			GetCertificate: certs.GetCertificate,
			MinVersion:     tls.VersionTLS12,
		},
	}

	return s, nil
}

// newTOTPBudget allows 20 authenticator codes at once and one more every ten
// minutes: more than the fifteen one address gets, and about 150 a day for an
// attacker with every address there is, against one chance in 333,333 each.
func newTOTPBudget() *rate.Limiter { return rate.NewLimiter(rate.Every(10*time.Minute), 20) }

// maxHeaderBytes bounds a request's headers on both listeners. The session
// cookie, the largest thing easywall puts there, stays under 4 KB.
const maxHeaderBytes = 32 << 10

// writeTimeout is the HTTP server's WriteTimeout: long enough to outlast the
// slowest command a handler can be waiting on when it writes its reply.
//
// POST /import and POST /validate call the core synchronously, and both carry
// shared.CommandTimeout's longest budget — CmdImportRules and CmdValidateCustom
// both wait out shared.NftTimeout plus a margin. The two are equal today; the
// max is taken anyway so this does not silently fall behind if one of them
// changes without the other. 10s on top of that is this handler's own room to
// marshal the response and write it out.
func writeTimeout() time.Duration {
	longest := shared.CommandTimeout(shared.CmdImportRules)
	if v := shared.CommandTimeout(shared.CmdValidateCustom); v > longest {
		longest = v
	}
	return longest + 10*time.Second
}

// Start begins serving HTTPS traffic. Blocks until Stop() is called.
func (s *Server) Start() error {
	// Templates before binding, for the same reason as the certificate below.
	// Without them the process started, systemd reported the unit active, the
	// port answered, and every page returned 503 "Web interface not ready
	// (templates missing — run Phase 4)" — a phase number from this project's
	// own development that means nothing to whoever is reading it. The only
	// other signal was one WARN line at startup.
	//
	// The directories are resolved relative to the working directory, so this
	// is what a wrong or missing WorkingDirectory= looks like, and it is worth
	// naming both in the message.
	if s.tmpl == nil {
		wd, _ := os.Getwd()
		return fmt.Errorf("no templates in %s (working directory %s): easywall-web "+
			"serves its interface from files installed beside it, and cannot serve "+
			"anything without them", s.cfg.TemplatesDir(), wd)
	}

	// Load the certificate before binding. Serving the port and failing every
	// handshake looks, from the outside, like a broken network rather than a
	// missing file; refusing to start says which.
	//
	// Skipped when ACME is on: this checks a file easywall owns, and ACME owns
	// none — autocert fetches per handshake, lazily, against the SNI a real
	// client sends, from its own cache or the CA. Calling this with a nil
	// *tls.ClientHelloInfo (there is no handshake yet to take one from) is not
	// "no file to check", it is a nil pointer straight into
	// autocert.Manager.GetCertificate, whose first statement reads
	// hello.ServerName — a panic before startACMEChallengeListener below ever
	// runs, on every host that turns ACME on.
	if !s.certs.usesACME() {
		if _, err := s.certs.GetCertificate(nil); err != nil {
			return fmt.Errorf("TLS certificate: %w", err)
		}
	}

	// Before the HTTPS listener: a certificate that needs ACME cannot be
	// fetched at all without this, and refusing to start says so plainly
	// instead of leaving renewal to fail silently sixty days from now.
	if err := s.startACMEChallengeListener(); err != nil {
		return err
	}

	slog.Info("easywall-web listening", "addr", s.cfg.BindAddr)
	go s.certs.maintain()
	if s.telemetry != nil {
		go s.telemetry.Run(s.telemetryStop)
	}
	if s.feeds != nil {
		s.feedStarted.Store(true)
		go func() {
			defer close(s.feedDone)
			s.feeds.run(s.feedStop)
		}()
	}
	go s.events.run(s.eventsStop)
	go s.runNotifier(s.notifyStop)
	// Empty paths: the certificate is supplied by TLSConfig.GetCertificate.
	if err := s.httpSrv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("HTTPS server: %w", err)
	}
	return nil
}

// Stop gracefully shuts down the server.
func (s *Server) Stop() {
	s.certs.close()
	s.stopACMEChallengeListener()
	if s.telemetryStop != nil {
		s.telemetryOnce.Do(func() { close(s.telemetryStop) })
	}
	if s.feedStop != nil {
		s.feedOnce.Do(func() { close(s.feedStop) })
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.httpSrv.Shutdown(ctx)
	if s.feedStarted.Load() {
		select {
		case <-s.feedDone:
		case <-ctx.Done():
			slog.Warn("feeds: the refresh in progress did not finish before shutdown")
		}
	}

	// Closed only after Shutdown returns, not before. auditEvents.run exits the
	// instant eventsStop closes, and Record only warns when its buffer is full —
	// so closing this first meant every login and logout in flight during the
	// shutdown's up-to-ten-second grace period queued into a channel nobody was
	// draining anymore, and the loss was silent on both ends. Handlers still
	// running have finished writing to the channel by the time Shutdown
	// returns, so nothing more is enqueued after this point.
	if s.eventsStop != nil {
		s.eventsOnce.Do(func() { close(s.eventsStop) })
	}

	// After Shutdown for the same reason as eventsStop above: a rollback that
	// happens while the grace period is running is exactly the event an
	// operator wants, and stopping the poller first would drop it.
	if s.notifyStop != nil {
		s.notifyOnce.Do(func() { close(s.notifyStop) })
	}
}

// legacyListPaths are the pre-2.23 list addresses and the page each became.
// One table for the alias routes and their body limit, so the two cannot
// disagree about which paths are aliases.
var legacyListPaths = map[string]string{"/blacklist": "/blocklist", "/whitelist": "/allowlist"}

func (s *Server) buildRouter(cfg *Config) chi.Router {
	r := chi.NewRouter()

	// Global middleware
	//
	// Deliberately NOT using middleware.RealIP. Whether a forwarding header is
	// believed is decided per request by resolveClient against the configured
	// trusted-proxy list, which is empty by default: with no list, r.RemoteAddr
	// (the actual TCP peer) is authoritative everywhere, exactly as before 2.13.
	// RealIP has no such condition — it rewrites RemoteAddr from the header for
	// every request, which is what lets a client spoof its address and bypass
	// the per-client login rate limiter.
	// See GHSA-3fxj-6jh8-hvhx, GHSA-rjr7-jggh-pgcp, GHSA-9g5q-2w5x-hmxf, and
	// docs-tech/threat-model.md for why the setting is a list and never a flag.
	r.Use(middleware.Recoverer)
	r.Use(SecurityHeaders(cfg.CloudflareWebAnalytics))
	bodyLimits := map[string]int64{
		"/import": maxImportBytes,
		// Every editor an imported list lands in, so what /import accepts can
		// be saved back — see maxListFormBytes.
		"/ports":           maxListFormBytes,
		"/forwarding":      maxListFormBytes,
		"/blocklist":       maxListFormBytes,
		"/allowlist":       maxListFormBytes,
		"/iplist/validate": maxListFormBytes,
		"/custom":          maxListFormBytes,
		"/custom/validate": maxListFormBytes,
	}
	// An alias takes its page's limit from here rather than an entry of its
	// own. Until this, /blacklist and /whitelist were missing from the map and
	// kept the site-wide 64 KiB, so the old tab the aliases exist for got a
	// 413 on any list over that size while /blocklist saved it.
	for old, now := range legacyListPaths {
		bodyLimits[old] = bodyLimits[now]
	}
	r.Use(MaxBodySize(64*1024, bodyLimits))

	// CSRF protection via Go 1.25 net/http.CrossOriginProtection (Origin/Sec-Fetch-Site header check)
	cop := http.NewCrossOriginProtection()
	cop.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Cross-origin request rejected", http.StatusForbidden)
	}))
	r.Use(func(next http.Handler) http.Handler { return cop.Handler(next) })

	// Static assets
	r.Handle("/static/*", staticCacheHeaders(
		http.StripPrefix("/static/", http.FileServer(http.Dir(cfg.StaticDir())))))

	// Here, beside the static files, and deliberately not in either group
	// below: an orchestrator asking whether this process is alive holds no
	// session, so /healthz must not be behind RequireAuth and must not create
	// one. What keeps it closed is health_allow — the peer address — and not a
	// cookie. See handleHealthz for the incident that produced it.
	//
	// CrossOriginProtection exempts safe methods, so a GET has no interaction
	// with it; that exemption is what made /logout a POST, and here it is what
	// the route needs.
	r.Get("/healthz", s.handleHealthz)

	// Public routes
	r.Group(func(r chi.Router) {
		r.Get("/login", s.handleLoginGET)
		r.With(LoginRateLimit(s.clientAddr, s.onLoginBlocked)).Post("/login", s.handleLoginPOST)
		// The demo's way in with no password — see handleLoginDemo. Not built
		// at all outside demo_mode.
		if cfg.DemoMode {
			r.Post("/login/demo", s.handleLoginDemo)
		}
		// The second step. Outside RequireAuth because nobody is signed in yet,
		// and with no rate limit of its own — see handleLoginVerifyPOST for the
		// arithmetic that makes the password step's limit cover it.
		r.Get("/login/verify", s.handleLoginVerifyGET)
		r.Post("/login/verify", s.handleLoginVerifyPOST)
		// The second step's other way in: a passkey instead of a typed code.
		// Both read pendingForRequest first, same guard as handleLoginVerifyPOST
		// above, and a failed assertion pays into the same p.Attempts budget — see
		// handleLoginPasskeyFinish.
		r.Post("/login/passkey/begin", s.handleLoginPasskeyBegin)
		r.Post("/login/passkey/finish", s.handleLoginPasskeyFinish)
		// POST, so CrossOriginProtection covers it. It was a GET, and that
		// middleware exempts safe methods by design — measured: a request
		// carrying Origin: https://evil.example and Sec-Fetch-Site: cross-site
		// answered 303 and ended the session, while the same request to a POST
		// route answered 403. Any page the operator had open could sign them out
		// of their firewall's interface with an <img> tag.
		r.Post("/logout", s.handleLogout)
		// Outside RequireAuth on purpose: someone who cannot read the login page
		// has no way to sign in and change the language afterwards.
		r.Post("/language", s.handleLanguage)

		if cfg.IsFirstRun() {
			r.Get("/firstrun", s.handleFirstRunGET)
			r.Post("/firstrun", s.handleFirstRunPOST)

			// Inside this block on purpose: both write credentials, and they
			// must stop existing the moment an account does. That is also why
			// they are not in credentialWritingRoutes — the demo ships with a
			// password set, so they are never registered there at all.
			r.Post("/firstrun/confirm", s.handleFirstRunConfirm)
			r.Post("/firstrun/recover", s.handleFirstRunRecover)
		}
	})

	// Protected routes
	r.Group(func(r chi.Router) {
		r.Use(RequireAuth(s.store, s.currentCredential()))
		r.Use(RequireSecondFactor(s.mandateMet, s.client.IsDemo))
		r.Use(RequireReadableForm)

		r.Get("/", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/dashboard", http.StatusSeeOther)
		})
		r.Get("/dashboard", s.handleDashboard)

		r.Get("/ports", s.handlePortsGET)
		r.Post("/ports", s.handlePortsPOST)

		r.Get("/blocklist", s.handleBlocklistGET)
		r.Post("/blocklist", s.handleBlocklistPOST)
		// The Feeds card and the own-feed slots, forms of their own on the
		// same page (handler_feeds.go).
		r.Post("/blocklist/feeds", s.handleFeedsPOST)
		r.Post("/blocklist/own-feeds", s.handleOwnFeedPOST)
		r.Post("/blocklist/countries", s.handleCountriesPOST)

		r.Get("/allowlist", s.handleAllowlistGET)
		r.Post("/allowlist", s.handleAllowlistPOST)

		// The pre-2.23 addresses: bookmarks, and links in anything written about
		// easywall before the rename. A GET moves permanently. A POST is saved,
		// not redirected — a tab left open across the upgrade still posts its
		// form here, and a 301 turns a POST into a GET that drops the list.
		listPOST := map[string]http.HandlerFunc{"/blocklist": s.handleBlocklistPOST, "/allowlist": s.handleAllowlistPOST}
		for old, now := range legacyListPaths {
			r.Get(old, http.RedirectHandler(now, http.StatusMovedPermanently).ServeHTTP)
			r.Post(old, listPOST[now])
		}

		// Shared HTMX validation endpoint for both blocklist and allowlist.
		r.Post("/iplist/validate", s.handleIPListValidate)

		r.Get("/forwarding", s.handleForwardingGET)
		r.Post("/forwarding", s.handleForwardingPOST)

		r.Get("/custom", s.handleCustomGET)
		r.Post("/custom", s.handleCustomPOST)
		r.Post("/custom/validate", s.handleCustomValidate)

		r.Get("/options", s.handleOptionsGET)
		r.Post("/options", s.handleOptionsPOST)

		r.Get("/settings", s.handleSettingsGET)
		r.Post("/settings", s.handleSettingsPOST)

		r.Get("/password", s.handlePasswordGET)
		r.Post("/password", s.handlePasswordPOST)

		// All five POST, all inside this group, and therefore all under the
		// existing http.NewCrossOriginProtection. begin, confirm, recover and
		// recovery render their result in place rather than redirecting to a
		// GET, so a reload cannot mint a second secret and the eight codes have
		// no URL.
		r.Post("/password/2fa/begin", s.handle2FABegin)
		r.Post("/password/2fa/confirm", s.handle2FAConfirm)
		r.Post("/password/2fa/enrol-unverified", s.handle2FAEnrolUnverified)
		r.Post("/password/2fa/disable", s.handle2FADisable)
		r.Post("/password/2fa/recovery", s.handle2FARecovery)

		// Passkeys, the stronger second factor 2.18 adds beside TOTP. begin and
		// finish are the two halves of one registration ceremony — see
		// handler_passkey.go — and both, like the 2fa/* routes above, render
		// their result in place rather than redirecting to a GET.
		r.Post("/password/passkey/begin", s.handlePasskeyBegin)
		r.Post("/password/passkey/finish", s.handlePasskeyFinish)
		r.Post("/password/passkey/remove", s.handlePasskeyRemove)

		r.Get("/system", s.handleSystemGET)
		r.Post("/system", s.handleSystemPOST)
		r.Post("/system/telemetry", s.handleTelemetryPOST)
		r.Post("/telemetry/prompt", s.handleTelemetryPromptPOST)

		r.Get("/notify", s.handleNotifyGET)
		r.Post("/notify", s.handleNotifyPOST)
		r.Post("/notify/test", s.handleNotifyTest)

		r.Get("/log", s.handleLog)
		r.Get("/log/filter", s.handleLogFilter)

		r.Get("/blocked", s.handleBlocked)
		r.Get("/blocked/rows", s.handleBlockedRows)
		r.Post("/blocked/stage", s.handleBlockedStage)

		r.Get("/apply", s.handleApplyGET)
		r.Post("/apply/start", s.handleApplyStart)
		r.Post("/apply/confirm", s.handleApplyConfirm)
		r.Post("/apply/rollback", s.handleApplyRollback)
		r.Get("/apply/status", s.handleApplyStatus)

		r.Get("/export", s.handleExport)
		r.Post("/import", s.handleImport)
	})

	return r
}

// staticCacheHeaders says how long a static file may be reused, instead of
// leaving it to the browser to guess.
//
// http.FileServer sends Last-Modified and nothing else, and a response with no
// freshness information is cached heuristically: browsers reuse it for roughly
// a tenth of its age without asking the server. dpkg preserves the build mtime,
// so on a packaged installation "its age" is however long ago the release was
// built — days to weeks of serving a file the server has already replaced.
//
// A URL carrying ?v= names one release's copy of the file and can be kept for
// as long as the browser likes; the upgrade changes the URL. Everything else —
// fonts, icons, the manifest — must be revalidated, which costs one conditional
// request answered with 304.
func staticCacheHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		next.ServeHTTP(w, r)
	})
}

// currentCredential returns the fingerprint of the password in force now, as a
// function so callers see the value at the moment they ask rather than at wiring
// time.
func (s *Server) currentCredential() func() string {
	return func() string {
		return credentialFingerprint(s.cfg.PasswordHash(), s.cfg.TOTPSecret(), s.passkeys.fingerprintInput())
	}
}

// clientAddr is who this request is from and whether that address stands in for
// somebody it cannot name, resolved against the configured trusted-proxy list.
//
// One method, three surfaces — the audit log, the apply screen's verdict and
// the login limiter's bucket key — because the three disagreeing about who a
// request is from is how a limiter comes to count the wrong thing.
//
// The list is read from cfg directly rather than through an accessor: it is not
// a managed key, nothing in the interface writes it, and it does not change
// while the process runs.
func (s *Server) clientAddr(r *http.Request) (string, bool) {
	return resolveClient(r, s.cfg.TrustedProxies)
}

// recordLoginEvent is the shape every handler calls: it takes the address off
// the request and hands the event to the buffered dispatcher.
func (s *Server) recordLoginEvent(r *http.Request, ev shared.LoginEvent, left int) {
	if s.events == nil {
		return // a Server built by a test that does not care about events
	}
	addr, proxied := s.clientAddr(r)
	s.events.Record(ev, addr, left, proxied)
}

// onLoginBlocked is what LoginRateLimit calls when it refuses a request. It is
// supplied by the server when it builds the router, so middleware.go stays free
// of the client.
func (s *Server) onLoginBlocked(ip string, proxied bool) {
	// The demo is public and keeps no visitor's address — its audit log records
	// none, and docs/privacy.md promises the same of its log. This line went to
	// stdout, and from there into the host's journal and log server.
	if s.cfg.DemoMode {
		slog.Warn("login rate limit exceeded")
	} else {
		slog.Warn("login rate limit exceeded", "ip", ip)
	}
	if s.events == nil {
		return
	}
	s.events.Record(shared.EvRateLimited, ip, 0, proxied)
}

// render executes a named template with common page data.
func (s *Server) render(w http.ResponseWriter, r *http.Request, name, page string, data interface{}) {
	if s.tmpl == nil {
		http.Error(w, "Web interface not ready: its templates are not installed", http.StatusServiceUnavailable)
		return
	}

	// sessionForWrite, not store.Get: this saves the session when it clears a
	// flash, and that save re-signs the cookie. See its own comment.
	sess := s.sessionForWrite(r)
	flash, _ := sess.Values["flash"].(string)
	flashN, _ := sess.Values["flash_n"].(int)
	flashName, _ := sess.Values["flash_name"].(string)
	if flash != "" {
		delete(sess.Values, "flash")
		delete(sess.Values, "flash_n")
		delete(sess.Values, "flash_name")
		_ = sess.Save(r, w)
	}

	user, _ := sess.Values[SessionUserKey].(string)

	// At most one GET_STATUS every statusTTL, over a local Unix socket — see
	// statusForRender. The socket round trip is deliberate and the alternative
	// was worse: reading the marker file from here would mean guessing where
	// the core's data directory is, and the two processes may be configured
	// apart.
	//
	// Never for a signed-out visitor. /login and /firstrun are served before
	// there is a session and have to work with no core at all.
	panicMode := false
	acceptancePending := false
	acceptanceRemaining := 0
	if user != "" {
		if status := s.statusForRender(); status != nil {
			panicMode = status.Panic
			acceptancePending = status.Acceptance == shared.AcceptancePending
			acceptanceRemaining = status.AcceptanceRemaining
		}
	}

	loc := NewLocalizer(s.bundle, r, s.cfg.Language)
	tFunc := func(id string, args ...interface{}) string { return T(loc, id, args...) }

	// Clone template and inject the per-request T function.
	// The clone shares the parsed AST but gets its own FuncMap entry for T.
	tmpl, err := s.tmpl.Clone()
	if err != nil {
		slog.Error("template clone error", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	tmpl.Funcs(template.FuncMap{
		"T": tFunc,
		"actionLabel": func(action string) string {
			return actionLabel(tFunc, action)
		},
		"detailLabel": func(detail string) template.HTML {
			return detailLabel(tFunc, detail)
		},
		"lastUsed": func(id string, usage map[string]shared.RuleUsage, known bool) string {
			return lastUsed(tFunc, id, usage, known)
		},
	})

	nonce, _ := r.Context().Value(nonceCtxKey).(string)
	lang := ResolveLang(s.bundle, r, s.cfg.Language)
	pd := PageData{
		Flash:   flash,
		User:    user,
		Page:    page,
		Nonce:   nonce,
		Demo:    s.client.IsDemo(),
		Lang:    lang,
		Langs:   s.languageOptions(r, lang),
		Path:    r.URL.RequestURI(),
		Strings: clientStrings(tFunc),
		Asset:   shared.CurrentVersion,
		Version: shared.CurrentVersion,
		// The release, without the `git describe` suffix the Makefile bakes in.
		// The chip shows this and its title carries .Version — see
		// shared.ReleaseVersion for what the chip used to render instead.
		ReleaseVersion: shared.ReleaseVersion(shared.CurrentVersion),
		Data:           data,
		Panic:          panicMode,
		FlashN:         flashN,
		FlashName:      flashName,

		AcceptancePending:   acceptancePending,
		AcceptanceRemaining: acceptanceRemaining,
	}

	// Render into a buffer first. Executing straight into the ResponseWriter
	// commits a 200 and whatever was produced before the error — for a template
	// that does not exist at all, that is an empty page reported as success, and
	// for one that fails halfway, half a form. Neither is something an operator
	// should have to recognise as a failure.
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, pd); err != nil {
		slog.Error("template render error", "template", name, "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := buf.WriteTo(w); err != nil {
		slog.Warn("could not write rendered page", "template", name, "error", err)
	}
}

// renderPartial executes a defined template block with raw data (no PageData
// wrapper). Used for HTMX fragment endpoints — the response is just the
// inner HTML the client will swap into the target. The per-request T func
// is injected the same way render() does it.
func (s *Server) renderPartial(w http.ResponseWriter, r *http.Request, name string, data interface{}) {
	if s.tmpl == nil {
		http.Error(w, "templates missing", http.StatusServiceUnavailable)
		return
	}
	loc := NewLocalizer(s.bundle, r, s.cfg.Language)
	tFunc := func(id string, args ...interface{}) string { return T(loc, id, args...) }
	tmpl, err := s.tmpl.Clone()
	if err != nil {
		slog.Error("template clone error", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	tmpl.Funcs(template.FuncMap{
		"T": tFunc,
		"actionLabel": func(action string) string {
			return actionLabel(tFunc, action)
		},
		"detailLabel": func(detail string) template.HTML {
			return detailLabel(tFunc, detail)
		},
		"lastUsed": func(id string, usage map[string]shared.RuleUsage, known bool) string {
			return lastUsed(tFunc, id, usage, known)
		},
	})
	// Buffered for the same reason as render: htmx swaps the response body into
	// the page, so a half-rendered fragment is swapped in as though it were the
	// finished one.
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		slog.Error("partial render error", "template", name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := buf.WriteTo(w); err != nil {
		slog.Warn("could not write rendered fragment", "template", name, "error", err)
	}
}

// setFlash stores a one-time flash message in the session.
func (s *Server) setFlash(w http.ResponseWriter, r *http.Request, msg string) {
	sess := s.sessionForWrite(r)
	sess.Values["flash"] = msg
	_ = sess.Save(r, w)
}

// setFlashN is setFlash with the one number a flash may carry.
func (s *Server) setFlashN(w http.ResponseWriter, r *http.Request, msg string, n int) {
	sess := s.sessionForWrite(r)
	sess.Values["flash"] = msg
	sess.Values["flash_n"] = n
	_ = sess.Save(r, w)
}

// setFlashName is setFlash with the one name a flash may carry.
func (s *Server) setFlashName(w http.ResponseWriter, r *http.Request, msg, name string) {
	sess := s.sessionForWrite(r)
	sess.Values["flash"] = msg
	sess.Values["flash_name"] = name
	_ = sess.Save(r, w)
}

// isHTMX reports whether the request was issued by HTMX.
// HTMX always sets the HX-Request header on AJAX requests.
func isHTMX(r *http.Request) bool {
	return r.Header.Get("HX-Request") == "true"
}

// respondPartialSave returns a 204 + HX-Trigger header for HTMX partial-save
// requests (so the client toast listener can react), or a flash + redirect
// for regular form POSTs. flashKey is the i18n message key (e.g. "options_saved").
func (s *Server) respondPartialSave(w http.ResponseWriter, r *http.Request, redirect, flashKey string) {
	if isHTMX(r) {
		w.Header().Set("HX-Trigger", `{"easywall:saved":"`+flashKey+`"}`)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.setFlash(w, r, flashKey)
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

// respondPartialError returns a 200 + HX-Trigger error event for HTMX,
// or a flash + redirect for regular form POSTs. We use 200 (not 5xx) so
// HTMX fires htmx:afterRequest cleanly; the client distinguishes via the
// custom event name.
func (s *Server) respondPartialError(w http.ResponseWriter, r *http.Request, redirect, flashKey string) {
	if isHTMX(r) {
		w.Header().Set("HX-Trigger", `{"easywall:error":"`+flashKey+`"}`)
		w.WriteHeader(http.StatusOK)
		return
	}
	s.setFlash(w, r, flashKey)
	http.Redirect(w, r, redirect, http.StatusSeeOther)
}

// loadTemplates parses all .html files in dir as a single template set.
// A stub T function is registered so that the HTML escape context is established at parse time;
// the actual per-request T is injected via a cloned template in render().
func loadTemplates(dir string) (*template.Template, error) {
	pattern := dir + "/*.html"
	stub := func(id string, args ...interface{}) string { return id }
	funcs := templateFuncs()
	funcs["T"] = stub
	tmpl := template.New("").Funcs(funcs)
	_, err := tmpl.ParseGlob(pattern)
	if err != nil {
		return nil, err
	}
	return tmpl, nil
}

// auditActionLabels maps the core's audit action identifiers to message ids. The
// keys are exactly the strings four files write — internal/core's firewall.go,
// daemon.go and restore.go, plus cmd/easywall-core/subcommands.go, which writes
// panic_engaged and panic_resumed itself on the path where there is no daemon to
// write them. Anything unknown falls back to a humanised form of the identifier
// itself, so a new action added in the core still renders sensibly before this
// map catches up.
var auditActionLabels = map[string]string{ // #nosec G101 -- message-id labels, not credentials; gosec's pattern matches "pass" inside the "passkey_*" keys
	"apply_started":    "audit_apply_started",
	"apply_accepted":   "audit_apply_accepted",
	"apply_rolledback": "audit_apply_rolledback",
	"apply_failed":     "audit_apply_failed",
	"rollback_failed":  "audit_rollback_failed",
	"rules_saved":      "audit_rules_saved",
	"rules_imported":   "audit_rules_imported",
	"options_saved":    "audit_options_saved",
	"settings_saved":   "audit_settings_saved",
	"system_saved":     "audit_system_saved",
	"audit_rotated":    "audit_audit_rotated",

	// Panic mode, and the boot-time enforcement it sits beside: the four from
	// the original panic-mode work plus three a later fix round added once the
	// edge cases around a pending apply and a contested resume turned up.
	//
	// Not all seven come from internal/core, which is what this note used to
	// claim. restore.go writes boot_enforced, boot_enforce_failed, panic_engaged,
	// panic_resumed and resume_restore_skipped; firewall.go writes
	// apply_refused_panic and rollback_skipped; daemon.go writes
	// boot_enforce_failed for a panic marker it cannot read at all; and
	// cmd/easywall-core/subcommands.go writes panic_engaged and panic_resumed
	// from the console when no daemon is running — the same actions from a
	// different process, distinguishable only by the user column.
	// Left unregistered, each one still renders — actionLabel humanises an
	// unknown identifier — but in whatever the raw snake_case says, in no
	// language a translator chose.
	"boot_enforced":          "audit_boot_enforced",
	"boot_not_configured":    "audit_boot_not_configured",
	"boot_enforce_failed":    "audit_boot_enforce_failed",
	"panic_engaged":          "audit_panic_engaged",
	"panic_resumed":          "audit_panic_resumed",
	"apply_refused_panic":    "audit_apply_refused_panic",
	"rollback_skipped":       "audit_rollback_skipped",
	"resume_restore_skipped": "audit_resume_restore_skipped",

	// Nine of these are login events new in 2.8. Where there were none at all
	// before: features/audit-log.md sent an operator to
	// `journalctl -u easywall-web` for a failed login, which is not where anybody
	// looks for "who has been at the door". None of them is in auditActionTones,
	// deliberately — see the note there.
	"login_ok":                   "audit_login_ok",
	"login_failed":               "audit_login_failed",
	"login_2fa_failed":           "audit_login_2fa_failed",
	"login_recovery_used":        "audit_login_recovery_used",
	"login_ratelimited":          "audit_login_ratelimited",
	"logout":                     "audit_logout",
	"totp_enabled":               "audit_totp_enabled",
	"totp_disabled":              "audit_totp_disabled",
	"recovery_codes_regenerated": "audit_recovery_codes_regenerated",

	// The four passkey events, new in 2.18. passkey_used is the login route's
	// own success, alongside login_ok and login_recovery_used; enrolled and
	// removed mirror totp_enabled/totp_disabled's own reasoning for a different
	// factor, and clone_suspected is a refusal, not a state change.
	"passkey_used":            "audit_passkey_used",
	"passkey_enrolled":        "audit_passkey_enrolled",
	"passkey_removed":         "audit_passkey_removed",
	"passkey_clone_suspected": "audit_passkey_clone_suspected",

	// The three 2.17 actions. selftest_passed and selftest_failed are written by
	// `easywall-core selftest` — the console and the oneshot unit in front of the
	// daemon — and carry the stamp's Detail, which is the only place that field
	// reaches an operator besides the console it was printed on: HealthResult
	// deliberately drops it, because /healthz is unauthenticated and the detail
	// names a port number and the claim that failed. A field written by
	// RunSelftest and read by nothing is a field the next maintainer deletes as
	// dead weight.
	//
	// health_degraded is written by an apply whose expression check found
	// something it cannot believe. checkBuilt never refuses the write, so
	// without this entry the finding existed only in the journal and in a
	// health reply nobody had asked for.
	"selftest_passed": "audit_selftest_passed",
	"selftest_failed": "audit_selftest_failed",
	"health_degraded": "audit_health_degraded",

	// 2.23's two feed events, written by the core's UpdateFeed: a new version
	// of a feed stored (and loaded, when the feed is live), and one refused by
	// its guards. Neutral — a refresh changes what a set holds, not whether
	// the firewall is doing what it says.
	"feed_updated":         "audit_feed_updated",
	"feed_refused":         "audit_feed_refused",
	"feed_shrink_accepted": "audit_feed_shrink_accepted",
}

// auditActionTones maps an action to a firewall state, and only to a firewall
// state. DESIGN.md reserves green, amber and red for what the firewall is
// doing; saving a rule stages it and changes nothing that is live, so it stays
// neutral however important it feels.
//
// This previously lived in the stylesheet, keyed on `rules_applied` and
// `rules_rolled_back` — action names only the demo client ever produced. In
// production the real names never matched, so a rolled-back apply, the single
// most consequential line in the log, rendered neutral grey.
var auditActionTones = map[string]string{
	"apply_accepted":   "ok",
	"apply_started":    "warn",
	"apply_rolledback": "crit",
	"apply_failed":     "crit",
	// The worst outcome there is: the new rules did not take and the old ones
	// did not come back either.
	"rollback_failed": "crit",

	// boot_enforced / boot_enforce_failed: whether the stored rules made it
	// back into the kernel at startup is exactly "is the firewall doing its
	// job", the same question apply_accepted/apply_failed answer for a live
	// apply. boot_enforce_failed is the one case on this whole list where
	// nothing is worse: the machine came up and is not filtering, with no
	// operator watching a page to notice.
	"boot_enforced":       "ok",
	"boot_enforce_failed": "crit",

	// boot_not_configured: the daemon started on a host where nothing has ever
	// been applied, and left it alone rather than enforcing the empty rule set
	// RulesStore initialises — or the acceptance window closed unconfirmed on
	// that host's first apply and took the table down for the same reason, which
	// is the second call site and lands an operator in the identical state.
	// Amber, not neutral and not red — the machine is not filtering, which is a
	// firewall state and not a staging step, but it is waiting on the operator
	// rather than reporting a fault. Red here would put
	// a fresh install's first audit line at the same weight as
	// boot_enforce_failed, which is a machine that was supposed to be filtering
	// and is not.
	"boot_not_configured": "warn",

	// panic_engaged / panic_resumed: deliberate does not make it neutral. The
	// rule is what the firewall is doing, not whether a human meant it —
	// engaging panic mode is the machine going unfiltered, same as any other
	// path that gets there, and resuming is it filtering again.
	"panic_engaged": "crit",
	"panic_resumed": "ok",

	// resume_restore_skipped: the marker says panic mode ended, but the
	// restore an apply was holding the slot for never ran — the machine is
	// left exactly as unfiltered as boot_enforce_failed describes, just
	// reached from Resume instead of startup. Same question, same answer.
	"resume_restore_skipped": "crit",

	// apply_refused_panic and rollback_skipped are deliberately absent, for
	// the same reason rules_saved and the other staging actions above have no
	// entry: neither one leaves the firewall doing something new. A refused
	// apply leaves the kernel as it was, and an apply whose write raced a
	// `panic` has that write taken down again, ending where the console's own
	// teardown had already put it. rollback_skipped covers a rollback that
	// reverted the rules file and skipped only the kernel, which is the same
	// answer: the file is not what this colour describes, and the table it did
	// not write to is one the console had already emptied. Coloured, either
	// would look like news about the firewall's state when the actual news —
	// panic_engaged is already crit, resume_restore_skipped already crit if
	// resume failed to undo it — is elsewhere in the same log.
	//
	// The one case that is *not* neutral goes elsewhere on purpose:
	// Firewall.panicLandedDuringWrite writes boot_enforce_failed instead of the
	// action the caller asked for when its teardown failed, because a machine
	// that is filtering while the marker, the banner and `easywall-core status`
	// all report panic mode is the same state boot_enforce_failed already
	// describes, and it must not be rendered in two colours depending on which
	// code path reached it.
	//
	// None of the thirteen login events is here either, and for the same reason as
	// apply_refused_panic and rollback_skipped above: a login does not change
	// what the firewall is doing. It is read, not signalled. That 2.13 will push
	// a notification on repeated login_failed is not a contradiction — a
	// notification is not a colour.

	// health_degraded: an apply wrote a rule the expression check cannot
	// believe. That is a statement about what the firewall is doing — a rule is
	// in the kernel and one of the four bytes in it may match nothing, which is
	// the class that let `ct state established,related accept` enforce nothing
	// for five releases. Amber and not red: the table was written and the rest
	// of the chain is filtering, so this is the boot_not_configured weight — the
	// machine is not doing everything it says, and somebody has to look — rather
	// than boot_enforce_failed's, which is a machine not filtering at all.
	"health_degraded": "warn",

	// selftest_passed and selftest_failed are deliberately absent, and the
	// second one is the entry a later reader will want to colour. A failed
	// self-test is not a firewall state: the proof builds its own network
	// namespace, disproves a claim about the *rule builder*, and the firewall on
	// this machine goes on filtering exactly as it did a second earlier. Nothing
	// live changed, which is the same test rules_saved and the login events fail.
	// The news that something is wrong reaches an operator as health_degraded,
	// which is amber a few lines above, and as a degraded state on the
	// dashboard; colouring the proof itself would put a red line in the log for
	// an event that changed nothing in the kernel, and rule 1 in DESIGN.md is
	// that colour means what the firewall is doing.
	//
	// TestOnlyFirewallStatesCarryATone holds the whole list, so adding one here
	// is a deliberate edit against a named expectation rather than a diff nobody
	// reads.
}

// actionLabel resolves an action to its translated label. tFunc is the
// per-request T; passing it in rather than reaching for a package-level
// localizer keeps the audit log in the same language as the page around it,
// including the filter, which searches the label an operator can actually see.
func actionLabel(tFunc func(string, ...interface{}) string, action string) string {
	if key, ok := auditActionLabels[action]; ok {
		return tFunc(key)
	}
	// An action the core has learned to write but this map has not caught up
	// with. Humanising the identifier beats printing a raw snake_case token,
	// and it is deliberately not translated: there is nothing to translate yet.
	s := strings.ReplaceAll(action, "_", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// wrapPairs renders text delimited by marker into element, escaping everything.
// An unterminated marker keeps its own character and the tail stays plain text:
// a typo in a translation must not blank the panel it sits in.
func wrapPairs(s, marker, element string, inner func(string) string) string {
	segs := strings.Split(s, marker)
	var b strings.Builder
	for i, seg := range segs {
		if i%2 == 1 && i < len(segs)-1 {
			b.WriteString("<" + element + ">")
			b.WriteString(template.HTMLEscapeString(seg))
			b.WriteString("</" + element + ">")
			continue
		}
		if i%2 == 1 {
			b.WriteString(marker)
		}
		b.WriteString(inner(seg))
	}
	return b.String()
}

// inlineMarkup renders the two inline forms a translation may carry: `literal`
// becomes <code>, *word* becomes <em>. Emphasis is not decoration here — "this
// list is evaluated *before* the allowlist" is the whole point of the sentence —
// so a translator needs to be able to move it.
func inlineMarkup(s string) string {
	return wrapPairs(s, "`", "code", func(seg string) string {
		return wrapPairs(seg, "*", "em", template.HTMLEscapeString)
	})
}

// richText renders a translated sentence that carries inline markup — `code`,
// *emphasis*, and "{}" for each link, filled from the href/label pairs that
// follow.
//
// Sentences like these used to be split into before/after fragments around the
// anchor, which does not survive translation: German writes "Die Blocklist wird
// zuerst ausgewertet" with the link first where English has it third. Keeping the
// sentence whole leaves word order to the translator.
//
// Everything from the locale is HTML-escaped; the only markup reaching the page
// is the <code> and <a> elements built here.
func richText(text string, hrefLabelPairs ...string) (template.HTML, error) {
	if len(hrefLabelPairs)%2 != 0 {
		return "", fmt.Errorf("richText: got %d arguments after the text, want href/label pairs",
			len(hrefLabelPairs))
	}
	parts := strings.Split(text, "{}")
	if want := len(parts) - 1; want != len(hrefLabelPairs)/2 {
		return "", fmt.Errorf("richText: %q has %d link slots but %d links were given",
			text, want, len(hrefLabelPairs)/2)
	}

	var b strings.Builder
	for i, part := range parts {
		b.WriteString(inlineMarkup(part))
		if i == len(parts)-1 {
			break
		}
		href, label := hrefLabelPairs[2*i], hrefLabelPairs[2*i+1]
		b.WriteString(`<a class="link" href="`)
		b.WriteString(template.HTMLEscapeString(href))
		b.WriteString(`">`)
		b.WriteString(inlineMarkup(label))
		b.WriteString(`</a>`)
	}
	// gosec G203: template.HTML bypasses auto-escaping, which is the point — this
	// function builds the markup. Everything that came from the locale went
	// through template.HTMLEscapeString above (inlineMarkup for the text and the
	// labels, explicitly for the href), so the only tags here are the <code>,
	// <em> and <a> written above. TestRichText_EscapesEverything guards it.
	// #nosec G203 -- every interpolated value is escaped above; this function is
	// the one that builds the markup. Covered by TestRichText_EscapesEverything.
	return template.HTML(b.String()), nil //nolint:gosec // G203 — see above
}

// auditDetailKeys maps the fixed detail strings the core writes to message ids.
//
// The comment here used to claim "almost every entry the core records carries an
// empty detail". DescribeRuleChange has filled it since 2.5 — the demo's log
// shows `6 ports removed (2 total)` and `+8443` — so what is true is narrower: a
// detail is either a token from this table, a summary the core composed from the
// rules themselves, or an nftables error, which is diagnostic output rather than
// a sentence and is shown verbatim.
var auditDetailKeys = map[string]string{
	"timeout":               "audit_detail_timeout",
	"cancelled by operator": "audit_detail_cancelled_by_operator",
	"panic mode":            "audit_detail_panic_mode",
	"core stopped":          "audit_detail_core_stopped",
}

// detailLabel translates a detail the core wrote from a known vocabulary, and
// leaves anything else exactly as stored. An audit record is evidence: what is
// not a recognised token is passed through rather than guessed at.
//
// One rule is not an exact-match lookup, and cannot be: a detail carrying an
// address can never be a map key. shared.ProxyToken can also sit *mid-string* —
// the debounced summary reads "from 1.2.3.4 via-proxy, 2 more within 60s" and
// login_recovery_used reads "from 1.2.3.4 via-proxy, 7 recovery codes left" —
// so this looks for the token anywhere rather than only at the end, splices the
// chip in at the position it found it, and keeps whatever came after. A
// suffix-only check rendered the chip for logins and lockouts but left the raw
// English token sitting untranslated in the other five event kinds.
//
// The chip is neutral — DESIGN.md assigns informational marks to neutral
// chips, and the Detail column is scanned, not read.
//
// This returns template.HTML, so everything that is not markup this function
// wrote is escaped here. TestDetailLabelEscapesWhatItPassesThrough guards it.
func detailLabel(tFunc func(string, ...interface{}) string, detail string) template.HTML {
	if key, ok := auditDetailKeys[detail]; ok {
		// #nosec G203 -- escaped on the line it is written
		return template.HTML(template.HTMLEscapeString(tFunc(key))) //nolint:gosec // G203 — see above
	}
	if i := strings.Index(detail, shared.ProxyToken); i >= 0 {
		before, after := detail[:i], detail[i+len(shared.ProxyToken):]
		// Everything is wrapped in one outer <span> rather than left as sibling
		// text/element nodes. log.html's mobile layout (.table-reflow at
		// max-width:720px) turns every direct child of a cell into its own flex
		// item — that is how a table row becomes a card — so an unwrapped chip
		// was a second flex item, and .cell-wide's align-items:stretch drew it as
		// a full-width bar under the address instead of sitting beside it.
		// Rendered and confirmed at 390px before this wrapper was added, and
		// again after.
		//
		// #nosec G203 -- before and after are both escaped here; the only markup
		// is the two spans this statement writes. gosec attaches the directive to
		// the statement the comment group sits immediately above, so nothing may
		// come between them — see the note on richText.
		return template.HTML(`<span>` + template.HTMLEscapeString(before) +
			` <span class="chip">` + template.HTMLEscapeString(tFunc("audit_detail_via_proxy")) +
			`</span>` + template.HTMLEscapeString(after) + `</span>`) //nolint:gosec // G203 — see above
	}
	// #nosec G203 -- escaped on the line it is written
	return template.HTML(template.HTMLEscapeString(detail)) //nolint:gosec // G203 — see above
}

// actionTone returns "ok", "warn", "crit" or "" for a neutral action.
func actionTone(action string) string { return auditActionTones[action] }

// shortTime renders a stored RFC 3339 timestamp the way someone reads a log:
// clock time for today, day and month before that. The full stored value stays
// in the element's title attribute where the templates use it, so the exact
// instant is never lost.
//
// Converted into the zone this process runs in, which is a correction. It used
// to preserve whatever offset the string carried, on the stated grounds that the
// offset "is the host's own local time, which is the frame an operator
// correlating this against syslog is working in". The reasoning was sound and
// the premise was not: the core writes UTC and nothing else — rules.go:319 for
// every audit entry, firewall.go:286 for the last apply — so preserving the
// offset meant displaying UTC to everybody. journalctl beside it shows local
// time, so the two disagreed by the host's whole offset, and
// features/audit-log.md told anyone who noticed to run `timedatectl
// set-timezone`, which could not affect it.
//
// Storage stays UTC. One unambiguous instant on disk is right for an audit log,
// and it is the only form that survives a daylight-saving boundary without
// argument. This is a display decision and it belongs here.
func shortTime(v string) string {
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return v // not a timestamp we recognise; show it untouched
	}
	t = t.Local()
	now := time.Now()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04:05")
	}
	if t.Year() == now.Year() {
		return t.Format("2 Jan 15:04")
	}
	return t.Format("2 Jan 2006 15:04")
}

// fullTime is the drill-down's timestamp: local, to the millisecond, with the
// zone named — shortTime's whole-second, relative precision loses exactly
// what a drill-down is for. Takes time.Time directly, unlike shortTime's RFC
// 3339 string: every caller here already holds one.
func fullTime(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04:05.000 MST")
}

// lastUsed renders one rule's Last used cell.
//
// Four states, and the difference between two of them is the whole reason this
// column can be trusted:
//
//   - the rule has no id, or the counters could not be read at all → an em dash.
//     Nothing has been measured, and the cell says so by not making a claim.
//   - the rule has an id and no recorded use → "never". Something *has* been
//     measured: this port has not carried a packet since easywall started
//     counting, which is precisely the finding the column exists to surface.
//   - a recent use → "just now", or a count of minutes, hours or days.
//
// Printing "never" for the first case would be a measurement nobody took, and it
// is the one an operator would act on. TestARuleWithoutAnIDRendersEmDash holds
// the distinction.
//
// tFunc is the per-request T, passed in rather than reached for, exactly as
// actionLabel takes it — so the column is in the language of the page around it.
func lastUsed(tFunc func(string, ...interface{}) string, id string, usage map[string]shared.RuleUsage, known bool) string {
	if id == "" || !known {
		return "—"
	}
	u, ok := usage[id]
	if !ok || u.LastSeen.IsZero() {
		return tFunc("used_never")
	}

	// A clock that stepped backwards — NTP, a resumed snapshot — must not print
	// a future date in a column headed Last used.
	since := time.Since(u.LastSeen)
	if since < time.Minute {
		return tFunc("used_just_now")
	}
	switch {
	case since < time.Hour:
		return countedAgo(tFunc, int(since.Minutes()), "used_minutes_one", "used_minutes_many")
	case since < 24*time.Hour:
		return countedAgo(tFunc, int(since.Hours()), "used_hours_one", "used_hours_many")
	default:
		return countedAgo(tFunc, int(since.Hours()/24), "used_days_one", "used_days_many")
	}
}

// countedAgo picks the singular or the plural sentence and fills the number in.
// Two whole messages rather than a number glued to a noun: "vor 1 Stunde" and
// "vor 3 Stunden" differ in more than the digit, and a translator needs both.
func countedAgo(tFunc func(string, ...interface{}) string, n int, one, many string) string {
	if n == 1 {
		return tFunc(one)
	}
	return tFunc(many, map[string]interface{}{"N": n})
}

func mmss(seconds int) string {
	if seconds < 0 {
		seconds = 0
	}
	return fmt.Sprintf("%02d:%02d", seconds/60, seconds%60)
}

// clientStringKeys are the message ids app.js needs. Kept as an explicit list
// rather than shipping every translation: the blob is inlined into every page.
// The column labels are not here: a row added in the browser reads them out of
// the table header, so it is labelled in the interface's own language without
// shipping them twice. Six of them were in this list anyway, inlined into every
// page and asked for by nothing — TestClientStringsCoverWhatAppJSAsksFor now
// checks both directions.
var clientStringKeys = []string{
	"saved", "options_saved", "settings_saved", "system_saved",
	"save_error", "system_invalid_duration", "settings_invalid_network",
	"options_invalid_limit", "provenance_reset_done",
	// The Notifications page saves itself over HTMX, so every one of its
	// outcomes arrives as a toast and has to be shipped to the browser. Without
	// these, show()'s `messages[key] || { text: key }` fallback printed the
	// literal "notify_saved" at the operator, in both languages, on every save.
	"notify_saved", "notify_kind_invalid", "notify_url_invalid", "notify_url_required",
	// The test button's five outcomes, same reason: htmx's toast falls back to
	// the literal key when a message id has no translation shipped to it.
	// notify_not_configured (no address) and notify_destination_required (an
	// address with no destination chosen) are two different mistakes, so two
	// different keys.
	"notify_test_sent", "notify_test_failed", "notify_not_configured",
	"notify_destination_required", "notify_demo_no_send",
	// The demo's refusal to save them. The same key handlePasswordPOST uses,
	// now also on a page that saves over HTMX — where a flash never renders and
	// an unshipped key would print itself into the toast.
	"demo_readonly",
	"state_idle", "state_pending", "state_accepted", "state_rolled_back",
	"state_unknown",
	"apply_rolled_back_toast", "apply_rolled_back_operator_toast", "apply_rolled_back_panic_toast",
	"apply_lead_rolled_back", "apply_lead_rolled_back_operator", "apply_lead_rolled_back_panic",
	"apply_chip_confirmed", "apply_chip_rolled_back",
	"ports_port_hint", "ports_desc_hint", "ports_sources_hint", "action_remove_rule", "port_range_hint",
	"count_entry_one", "count_entry_many", "count_rule_one", "count_rule_many",
	"count_filtered",
	"totp_copy", "totp_copied", "totp_copy_failed",
	// Reused from the server-side flash of the same name: the begin request
	// failing in the browser (a 500, a dropped connection) is the same "that
	// did not verify, try the same device again" situation the server's own
	// flash describes when the credential response fails to verify.
	"passkey_ceremony_failed",
	// Reused as the custom validity message reportValidity() shows when the
	// name field is empty — the same rule handlePasskeyFinish enforces on its
	// own, stated once and asked in both places.
	"passkey_name_required",
	// The dashboard's counting question answers over HTMX (2.28), so its three
	// outcomes arrive as toasts.
	"telemetry_prompt_saved_yes", "telemetry_prompt_saved_no", "telemetry_prompt_saved_never",
}

func clientStrings(tFunc func(string, ...interface{}) string) map[string]string {
	m := make(map[string]string, len(clientStringKeys))
	for _, k := range clientStringKeys {
		m[k] = tFunc(k)
	}
	return m
}

// templateFuncs returns the shared FuncMap used across all templates.
func templateFuncs() template.FuncMap {
	successKeys := map[string]bool{
		"saved": true, "rules_accepted": true, "import_success": true,
		"options_saved": true, "password_changed": true, "settings_saved": true,
		"system_saved": true,
		// The no-JavaScript path: notify.html carries method="POST" as its
		// fallback, so a save there is a flash rather than a toast. Without
		// this it renders alert-crit — red, with an error icon — for a message
		// that says everything worked. Same incident as firstrun_done below.
		"notify_saved": true,
		// The test button reached the endpoint — the same direction as
		// notify_saved, on the same no-JavaScript fallback path.
		"notify_test_sent": true,
		// A recovery code did exactly what it exists to do.
		"recovery_left": true,
		// The second factor is now doing what it was set up to do.
		"totp_enabled": true, "totp_disabled": true, "totp_recovery_renewed": true,
		// The account was created and the choices staged — nothing failed here.
		// Found by rendering the first-run flow for a screenshot: without this,
		// the one flash every install sees renders alert-crit, in red, for a
		// message that says everything worked.
		"firstrun_done": true,
		// A removal that worked, not a warning: the stored answer is gone and
		// the environment is back in force, exactly as asked.
		"provenance_reset_done": true,
		// The second factor is now doing what it was set up to do, the same
		// direction as the totp_enabled/totp_disabled pair above.
		"passkey_added": true, "passkey_removed": true,
		// A row action on /blocked staged its rule. Nothing is live yet, and
		// the flash says so; it is still the action working.
		"blocked_staged_allowlist": true, "blocked_staged_blocklist": true, "blocked_staged_port": true,
		"blocked_staged_country": true,
		// An own feed's address is stored; switching it on is the card's.
		"feeds_own_saved": true,
		// The counting question was answered — any answer is the page working.
		"telemetry_prompt_saved_yes": true, "telemetry_prompt_saved_no": true,
		"telemetry_prompt_saved_never": true,
	}
	warningKeys := map[string]bool{
		"password_too_short": true, "password_mismatch": true, "username_required": true,
		// Same policy, the other two missing character classes.
		"password_needs_digit": true, "password_needs_symbol": true,
		"system_invalid_duration": true,
		// A network the operator has to correct, not a failure of anything. Amber
		// here and amber in app.js's toast map, which is the path this one
		// actually takes: the Network page saves itself over HTMX.
		"settings_invalid_network": true,
		"options_invalid_limit":    true,
		// Three answers the operator can correct in the field in front of them,
		// not failures of anything — the same direction as the two above.
		"notify_kind_invalid": true, "notify_url_invalid": true,
		"notify_url_required": true,
		// The test button's four refusals: each names something the operator
		// can fix (set an address, choose a destination, wait for a real
		// endpoint, leave the demo), not a failure of the feature.
		"notify_test_failed": true, "notify_not_configured": true,
		"notify_destination_required": true,
		"notify_demo_no_send":         true,
		// Nothing went wrong here: the core declined a second apply while a
		// window was open or a feed refresh was loading, which is the safety
		// mechanism working.
		"apply_already_running": true,
		"demo_readonly":         true,
		// The Feeds card's refusals: each names what to tick or type, and
		// nothing was staged or stored.
		"feeds_refused_confirm": true, "feeds_refused_unconfigured": true,
		"feeds_own_err_name": true, "feeds_own_err_url": true, "feeds_own_err_login": true,
		"feeds_own_err_password_again": true, "feeds_own_err_demo": true,
		"feeds_own_err_in_use": true,
		// The thirty-first country: nothing was staged, and the card says
		// how many may be on (spec D5).
		"feeds_error_too_many_countries": true,
		// A country switched on and not fetched yet: nothing was applied, and
		// the wait is the remedy.
		"apply_country_not_loaded": true,
		// Neither is a failure of the system: the operator asked for the window
		// to end early, and either it did or it had already closed on its own.
		"rules_rolled_back": true, "rollback_too_late": true,
		"passkey_added_no_codes": true,
		// The important half worked: the account and the second factor exist,
		// and the codes below are shown. Only the ports/IPv6 staging failed —
		// amber, not red: red is for a failure with nothing to show for it,
		// and this page is about to show working recovery codes.
		"firstrun_done_choices_failed": true,
		// The same, for a wizard that asked for no second factor.
		"firstrun_account_choices_failed": true,
		// The code was accepted and let the operator in; the disk is what
		// failed. Amber, not red: signing in did work.
		"recovery_not_consumed": true,
		// The code is right; the fault is the server's clock, not an attack —
		// and the setup timing out is a wait, not a wrong answer. Two ids per
		// direction: clockSkewKey picks _one or _many so "1 minute" is never
		// "1 minutes".
		"totp_clock_behind_one": true, "totp_clock_behind_many": true,
		"totp_clock_ahead_one": true, "totp_clock_ahead_many": true,
		"totp_setup_expired": true,
		// Not a failure of anything: the operator's own account is fine as it
		// stands. It is a rule about what may happen next, the same shape as
		// password_mismatch and username_required above.
		"factor_last": true,
		// Same shape again: nothing is broken, there is just nothing yet to
		// reissue codes for.
		"totp_recovery_needs_factor": true,
		// The same three shapes handle2FAConfirm's own clock/expiry keys carry,
		// one level up: a ceremony that ran out the clock, or one whose
		// signature did not check out — a wrong device, a stale challenge —
		// is a rule about what may happen next, not a system failure. The
		// card being switched off is the same shape as demo_readonly above.
		"passkey_setup_expired": true, "passkey_ceremony_failed": true,
		"passkey_no_hostname": true, "passkey_self_signed": true, "passkey_demo": true,
		// Nothing was removed — the id named nothing this store still holds —
		// which is a rule about the request, not a system failure.
		"passkey_not_found": true,
		// The operator's own account is fine as it stands; a name is missing
		// or too long, the same shape as the password-policy messages above.
		"passkey_name_required": true,
		// The four refusals of a row action. The lockout guard doing its job is
		// not a failure, and neither is "it is already there".
		"blocked_refused_lockout": true, "blocked_refused_proxy": true,
		"blocked_refused_already": true, "blocked_refused_invalid": true,
		"blocked_refused_unknown": true,
	}

	checkSVG := template.HTML(`<svg viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zm3.857-9.809a.75.75 0 00-1.214-.882l-3.483 4.79-1.88-1.88a.75.75 0 10-1.06 1.061l2.5 2.5a.75.75 0 001.137-.089l4-5.5z" clip-rule="evenodd"/></svg>`)
	warnSVG := template.HTML(`<svg viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M8.485 2.495c.673-1.167 2.357-1.167 3.03 0l6.28 10.875c.673 1.167-.17 2.625-1.516 2.625H3.72c-1.347 0-2.189-1.458-1.515-2.625L8.485 2.495zM10 5a.75.75 0 01.75.75v3.5a.75.75 0 01-1.5 0v-3.5A.75.75 0 0110 5zm0 9a1 1 0 100-2 1 1 0 000 2z" clip-rule="evenodd"/></svg>`)
	errorSVG := template.HTML(`<svg viewBox="0 0 20 20" fill="currentColor"><path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zM8.28 7.22a.75.75 0 00-1.06 1.06L8.94 10l-1.72 1.72a.75.75 0 101.06 1.06L10 11.06l1.72 1.72a.75.75 0 101.06-1.06L11.06 10l1.72-1.72a.75.75 0 00-1.06-1.06L10 8.94 8.28 7.22z" clip-rule="evenodd"/></svg>`)

	return template.FuncMap{
		"add1": func(i int) int { return i + 1 },
		// mm:ss with a leading zero, always. tnum holds the column width; the
		// leading zero holds the character count, or the block reflows by one
		// glyph at 1:00 → 0:59. Carries to 60:00, which AcceptanceDurationMax =
		// 3600 makes the longest window there is.
		"mmss": mmss,
		// The list editors hold raw lines, comments and blanks included. A
		// counter that reports those as entries is simply wrong, and it is the
		// number an operator uses to sanity-check a paste.
		"countEntries": func(lines []string) int {
			n := 0
			for _, l := range lines {
				l = strings.TrimSpace(l)
				if l != "" && !strings.HasPrefix(l, "#") {
					n++
				}
			}
			return n
		},
		// "1 entry" / "12 entries", so the templates do not each carry an if.
		"plural": func(n int, one, many string) string {
			if n == 1 {
				return one
			}
			return many
		},
		// actionLabel is rebound per request in render()/renderPartial(), where the
		// localizer exists. This entry only keeps ParseGlob happy at startup.
		"actionLabel": func(action string) string { return action },
		// lastUsed is rebound per request in render()/renderPartial(), where the
		// localizer exists. This entry only keeps ParseGlob happy at startup.
		"lastUsed": func(id string, usage map[string]shared.RuleUsage, known bool) string { return id },
		"detailLabel": func(detail string) template.HTML {
			// #nosec G203 -- escaped on the line it is written
			return template.HTML(template.HTMLEscapeString(detail)) //nolint:gosec // G203 — see above
		},
		"actionTone": actionTone,
		"richText":   richText,
		"optHelp":    optionHelpFor, // the disclosure under each /options card; options_help.go
		"shortTime":  shortTime,
		"fullTime":   fullTime,
		// dict lets a template pass named values into a translation that carries
		// its own {{.Placeholder}} — the only way a sentence with an interpolated
		// value stays one message for the translator.
		"dict": func(pairs ...interface{}) (map[string]interface{}, error) {
			if len(pairs)%2 != 0 {
				return nil, fmt.Errorf("dict: got %d arguments, want key/value pairs", len(pairs))
			}
			m := make(map[string]interface{}, len(pairs)/2)
			for i := 0; i < len(pairs); i += 2 {
				k, ok := pairs[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict: key %d is %T, want string", i, pairs[i])
				}
				m[k] = pairs[i+1]
			}
			return m, nil
		},
		// countryFeed: a /blocked feed chip for a country names it as one and
		// leads to its row in the Countries card (2.26).
		"countryFeed": shared.IsCountryFeedID,
		// flagURL: country cc's flag (2.27.1), versioned as the stylesheet is —
		// a release that changes a flag changes its URL. Lower case, whichever
		// spelling the caller holds.
		"flagURL": func(cc string) string {
			return "/static/flags/" + strings.ToLower(cc) + ".svg?v=" + shared.CurrentVersion
		},
		// maxCountries: a string that states the cap takes it from here, never
		// from a digit in a locale file.
		"maxCountries": func() int { return shared.MaxCountries },
		// Class names come from DESIGN.md § Components — only the three firewall
		// states carry colour, so there is no informational variant here.
		"flashClass": func(key string) string {
			if successKeys[key] {
				return "alert-ok"
			}
			if warningKeys[key] {
				return "alert-warn"
			}
			return "alert-crit"
		},
		"flashIcon": func(key string) template.HTML {
			if successKeys[key] {
				return checkSVG
			}
			if warningKeys[key] {
				return warnSVG
			}
			return errorSVG
		},
		// The mark in the diff's mono column. Structural, never chromatic:
		// DESIGN.md reserves colour outside the blue family for firewall state,
		// and a green/red diff would break it twice over — a new blocklist entry
		// is not good news and a removed port is not a failure.
		"deltaMark": func(kind shared.DeltaKind) string {
			switch kind {
			case shared.DeltaAdded:
				return "+"
			case shared.DeltaRemoved:
				return "-"
			default:
				return "~"
			}
		},
		// The health state onto the three colours DESIGN.md allows, and nothing
		// else. It names the tone rather than a class so one call can drive both
		// the dot and the sentence under it: hero-dot-<tone> would have been a
		// fourth spelling of ok/warn/crit in a system that already has three.
		//
		// A state this build has no case for is warn, not ok. The reply comes
		// from a core that may be newer than this web process — the two are
		// separate binaries and a package upgrade can leave them a version apart
		// — and an unrecognised state rendering green is the same false green
		// this whole release exists to remove.
		"healthTone": func(s shared.HealthState) string {
			switch s {
			case shared.HealthOK:
				return "ok"
			case shared.HealthFail:
				return "crit"
			default:
				return "warn"
			}
		},
		// The verdict is a state, so it takes a state colour and the dot that goes
		// with it — the word is always beside it, which is what Status requires.
		"verdictDot": func(v shared.ReachVerdict) string {
			switch v {
			case shared.ReachOpen:
				return "active"
			case shared.ReachBlocked:
				return "error"
			default:
				return "pending"
			}
		},
		// The source list is one comma-separated field: an operator types a
		// list, and a repeated input per address would be a widget where a text
		// box does. strings.Join, in the template, so the split half stays in
		// one place — app.js — rather than being a second parser in Go.
		"join": strings.Join,
		// The destination address as shown beside the port that follows it.
		// RFC 3986 needs an IPv6 host bracketed once a port comes after it —
		// "2001:db8::1:23" reads as seven groups instead of six-plus-a-port —
		// the same rule net.JoinHostPort enforces for exactly that reason.
		// IPv4 has no colon to disambiguate, so it is untouched.
		"dstHost": func(a netip.Addr, port uint16) string {
			s := a.String()
			if port != 0 && strings.Contains(s, ":") {
				return "[" + s + "]"
			}
			return s
		},
		// The rows a catalogue entry would add, as JSON in a data attribute.
		// html/template escapes an attribute value, so this is a string the
		// browser un-escapes and JSON.parse reads — not a script, and nothing
		// the CSP has to allow.
		"jsonAttr": func(v interface{}) (string, error) {
			b, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			return string(b), nil
		},
		// The catalogue name for a stored id, or nothing. A rule whose id the
		// catalogue no longer knows shows no chip and is otherwise untouched —
		// the label is a label.
		"serviceName": func(id string) string {
			if id == "" {
				return ""
			}
			if s, ok := shared.ServiceByID(id); ok {
				return s.Name
			}
			return ""
		},
		// The /options card a /blocked rule chip leads to, or nothing.
		"blockedOption": func(rule string) string { return blockedRuleOption[rule] },
	}
}
