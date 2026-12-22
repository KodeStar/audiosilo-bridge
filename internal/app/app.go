// Package app wires the Bridge (BRIDGE-PLAN.md Phase 0): config, store, the
// sealed secrets, the pairing and server link, the heartbeat that carries the
// library mapping checks, the job runner with its handlers, and the Bridge's
// own page. It is the backend the page's API (internal/api) calls.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/accounts"
	"github.com/kodestar/audiosilo-bridge/internal/agentbox"
	"github.com/kodestar/audiosilo-bridge/internal/api"
	"github.com/kodestar/audiosilo-bridge/internal/audibleacct"
	"github.com/kodestar/audiosilo-bridge/internal/audiblejob"
	"github.com/kodestar/audiosilo-bridge/internal/audiblesync"
	"github.com/kodestar/audiosilo-bridge/internal/auth"
	"github.com/kodestar/audiosilo-bridge/internal/config"
	"github.com/kodestar/audiosilo-bridge/internal/contrib"
	"github.com/kodestar/audiosilo-bridge/internal/correct"
	"github.com/kodestar/audiosilo-bridge/internal/endpoint"
	"github.com/kodestar/audiosilo-bridge/internal/generate"
	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/librivoxjob"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/logring"
	"github.com/kodestar/audiosilo-bridge/internal/mapping"
	"github.com/kodestar/audiosilo-bridge/internal/metaops"
	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcastjob"
	"github.com/kodestar/audiosilo-bridge/internal/secrets"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/verify"
	"github.com/kodestar/audiosilo-bridge/internal/web"
	"github.com/kodestar/audiosilo-bridge/internal/workers"
)

// HeartbeatEvery is how often the Bridge reports to the server; the server
// counts it online for two minutes after a report.
const HeartbeatEvery = 30 * time.Second

// Options start the Bridge.
type Options struct {
	DataDir string
	Version string
	// Listen overrides config's listen ("" keeps it).
	Listen string
	// Logger, wrapped so the page can show recent lines.
	Logger *slog.Logger
	// Ring keeps the recent lines (logring.Handler around Logger's handler).
	Ring *logring.Ring
}

// Bridge is the running Bridge.
type Bridge struct {
	dataDir     string
	version     string
	log         *slog.Logger
	ring        *logring.Ring
	cfg         atomic.Pointer[config.Config]
	db          *store.DB
	keySrc      secrets.KeySource
	vault       secrets.Store
	conn        *Conn
	libs        *mapping.Registry
	runner      *jobs.Runner
	auth        *auth.Manager
	internet    internetConnectivity
	podcastHTTP *netguard.Client
	// librivoxHTTP is librivox.fetch's guarded client: public addresses only
	// (never the podcasts' allow_networks), archive.org hosts only per request.
	librivoxHTTP *netguard.Client
	// librivox is librivox.fetch's handler (its sweep runs after a mapping check).
	librivox *librivoxjob.Handler
	// podcasts is the podcast jobs' handler (its sweep of unrecorded partials
	// runs after a mapping check).
	podcasts *podcastjob.Subscribe
	// box is the agent container runner (decision 15), gen the sidecars.generate
	// job, engine the sidecars engine once it has started.
	box *agentbox.Runner
	gen *generate.Handler
	// endpointClient is Settings > Agent's Test connection's HTTP client
	// (endpoint.NewClient: bounded, no redirects).
	endpointClient *http.Client
	engine         engineState
	// wakeParked wakes the jobs parked in their own loop with a code a change
	// answers (gen.WakeParked: describe jobs, a generate job's owed share; a
	// test watches it).
	wakeParked func(state.ParkCode) int
	// hub is the ASR workers' queue and registry (Phase 1b); router the
	// engine's ASR backend over it, once the engine has started.
	hub    *workers.Hub
	router atomic.Pointer[workers.Router]
	// tokens resolves the GitHub token a contribution files issues with
	// (AUDIOSILO_BRIDGE_GITHUB_TOKEN, else the Accounts tab's sign-in, else gh);
	// github is that sign-in and agentCreds the agent's credential the agent
	// box hands to the agent container (Phase 2b).
	tokens     *contrib.TokenSource
	github     *accounts.GitHub
	agentCreds *accounts.Agent
	// audible is the Audible accounts (Phase 4a): sign-ins sealed in the vault;
	// audiblePush the position sync's push loop (Phase 4c).
	audible     *audibleacct.Manager
	audiblePush *audiblesync.Pusher
	// audibleImport is audible.import's handler (its temp folder is swept at
	// the start and daily: sweepAudibleLoop).
	audibleImport *audiblejob.Importer
	// audibleFolders are the placement folders the temp sweeps found (every
	// round's, records since expired included), under audibleMu; audibleSwept
	// the libraries the round's library sweep has done (cleared each round).
	audibleMu         sync.Mutex
	audibleFolders    []audiblejob.PlacementFolder
	audibleSwept      sync.Map
	audibleSweepEvery time.Duration
	// est caches the heartbeat's estimates (estimates.go of the engine wiring).
	est estimatesCache
	// bg runs the tasks a change starts in the background (the re-admits after a
	// credential change or the engine's start, an abandoned generate job's wait
	// for the engine): Run ends their context and waits for them before the store
	// closes (bridge#80).
	bg bgTasks
	// transcripts reports the kept transcripts to the server (Phase 3d);
	// transcriptsWait overrides its settle time (tests).
	transcripts     transcriptsReport
	transcriptsWait time.Duration

	kick chan struct{}
	// waitKick asks for a look at the books waiting for a worker now.
	waitKick chan struct{}

	// saveMu serializes the page's config edits: each is a load, an edit and a
	// write of config.yaml, so two at once would lose one.
	saveMu sync.Mutex

	mu       sync.Mutex
	lastBeat time.Time
	beatErr  string
	// beatGen counts pairings, so a heartbeat answer from before an unpair or
	// a new pairing isn't recorded as the current one.
	beatGen int
	// acceptsSetup and acceptsInternet: the paired server's last reply listed
	// "setup" or "internet_reachable" in accepts, so the heartbeat carries the
	// checklist or the connectivity report (decision D1: the server's decoder
	// refuses an unknown field, so each is sent only once the server says it
	// takes it). Reset by every pair and unpair.
	acceptsSetup    bool
	acceptsInternet bool
	// acceptsNarration: the last reply listed "readalong_narration", so the
	// heartbeat says this Bridge makes read-alongs from the narration (Phase 3d).
	acceptsNarration bool
	// acceptsFlags: the last reply listed "flags", so the heartbeat carries the
	// flags list (heartbeatFlags).
	acceptsFlags bool
	// setupRefusedAt and internetRefusedAt: when the server last refused a beat
	// for that optional field (dropOptional). Each stays off for
	// statusRetryAfter after, on its own: a refused setup block never stops the
	// connectivity report the server's outage pause reads (bridge#170).
	setupRefusedAt     time.Time
	internetRefusedAt  time.Time
	narrationRefusedAt time.Time
	flagsRefusedAt     time.Time
	// libsFitAt is when the server last refused the heartbeat's library list
	// for its size and took it cut to fit (link.FitLibraries): for
	// statusRetryAfter after, beats send the cut list at once, then the whole
	// list is tried again (the server may have been upgraded). libsFitLogged:
	// the cut was logged on this link, so it is logged once, not every hour.
	libsFitAt     time.Time
	libsFitLogged bool
}

// statusRetryAfter is how long refused optional fields stay off, and how long a
// library list cut to fit is sent cut before the whole list is tried again.
const statusRetryAfter = time.Hour

// New opens the Bridge's state in opts.DataDir.
func New(ctx context.Context, opts Options) (*Bridge, string, error) {
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return nil, "", fmt.Errorf("create data dir: %w", err)
	}
	cfg, err := config.Load(opts.DataDir)
	if err != nil {
		return nil, "", err
	}
	if opts.Listen != "" {
		cfg.Listen = opts.Listen
	}
	for _, d := range append(cfg.Deprecations(), cfg.Ignored()...) {
		opts.Logger.Warn("config: " + d)
	}
	db, err := store.Open(ctx, filepath.Join(opts.DataDir, store.FileName))
	if err != nil {
		return nil, "", err
	}
	vault, keySrc, err := secrets.Open(opts.DataDir, os.Getenv(secrets.KeyEnv))
	if err != nil {
		_ = db.Close()
		return nil, "", err
	}
	forgetSealedGitHubPAT(vault, opts.Logger)
	conn, err := openConn(ctx, db, vault, opts.Version, opts.Logger)
	if err != nil {
		_ = db.Close()
		if errors.Is(err, secrets.ErrWrongKey) {
			return nil, "", fmt.Errorf("the stored server token can't be opened: %s changed or %s was replaced (%w)",
				secrets.KeyEnv, secrets.KeyFileName, err)
		}
		return nil, "", err
	}
	am := auth.New(db.AuthStore())
	oneTime, err := am.EnsureAdmin()
	if err != nil {
		_ = db.Close()
		return nil, "", err
	}
	b := &Bridge{dataDir: opts.DataDir, version: opts.Version, log: opts.Logger, ring: opts.Ring, db: db, keySrc: keySrc,
		vault: vault, conn: conn, libs: mapping.NewRegistry(), auth: am, kick: make(chan struct{}, 1), waitKick: make(chan struct{}, 1),
	}
	b.cfg.Store(&cfg)
	b.bg.init()
	b.newAccounts(cfg)
	b.box = newAgentBox(cfg, opts.DataDir, opts.Logger, b.agentCredential, b.endpointAddress)
	b.endpointClient = endpoint.NewClient()
	b.hub = workers.New(workers.Options{DB: db, BridgeVersion: opts.Version, Log: opts.Logger})
	verifier := verify.New(b.libs, b.mount, func() mapping.BookSource {
		if cl := b.conn.Client(); cl != nil {
			return cl
		}
		return nil
	}, opts.Logger)
	b.gen = generate.New(generate.Options{DB: db, Engine: b.engine.generateEngine, Describer: b.engine.describer,
		Sharer:    b.engine.sharer,
		Libraries: b.libs, Mount: b.mount,
		Server: func() generate.Server {
			if cl := b.conn.Client(); cl != nil {
				return cl
			}
			return nil
		},
		WorkRoot: filepath.Join(opts.DataDir, "work"), Version: opts.Version, RetentionDays: cfg.Transcripts.RetentionDays,
		ASR: b.asrSettings, TranscriptsChanged: b.reportTranscripts, ReadalongNarration: b.narrationAccepted,
		ContribCredential: b.contribCredential, Background: b.bg.run, Log: opts.Logger})
	b.wakeParked = b.gen.WakeParked
	serverID := func() string { return b.conn.Pairing().ServerID }
	networks, err := cfg.Podcasts.Networks()
	if err != nil {
		_ = db.Close()
		return nil, "", err
	}
	b.internet.check = internetCheck(cfg.Metadata.BaseURL)
	b.podcastHTTP = netguard.New(netguard.Options{OnInternetDial: b.internetDial, AllowNetworks: networks, Version: opts.Version})
	if len(networks) > 0 {
		opts.Logger.Warn("podcast feeds may reach explicitly allowed non-public networks", "allow_networks", cfg.Podcasts.AllowNetworks)
	}
	b.podcasts = podcastjob.New(podcastjob.Options{DB: db, Libraries: b.libs, Mount: b.mount, Vault: vault, Fetcher: b.podcastHTTP, MaxFeedBytes: int64(cfg.Podcasts.MaxFeedMB) << 20, MaxEpisodeBytes: int64(cfg.Podcasts.MaxEpisodeMB) << 20, DataDir: opts.DataDir, Probe: func(ctx context.Context, f *os.File) (podcastjob.ProbeResult, error) {
		program := cfg.Tools.FFprobePath
		if e := b.engine.get(); e != nil {
			program = e.ffprobe
		}
		return podcastjob.LocalProbe(program)(ctx, f)
	}, Version: opts.Version, ServerID: serverID, Server: func() podcastjob.Server {
		if cl := b.conn.Client(); cl != nil {
			return cl
		}
		return nil
	}})
	meta := metaops.NewClient(cfg.Metadata.BaseURL)
	corrector := correct.New(correct.Options{Meta: meta, Tokens: b.tokens,
		BaseURL: cfg.Contribution.APIBaseURL, CoreRepo: cfg.Contribution.CoreRepo, KV: db, ServerID: serverID, Log: opts.Logger})
	var audiblePoll *audiblejob.Handler
	b.audible, audiblePoll, b.audibleImport = b.newAudible(vault, db, opts.Logger, b.conn.Client, serverID)
	var audibleSync *audiblesync.Handler
	audibleSync, b.audiblePush = b.newAudibleSync(db, opts.Logger, serverID)
	b.runner = jobs.New(db, b.server, b.tokenRefused, jobs.Options{Log: opts.Logger, Pairing: conn.jobsPairing},
		verifier, b.gen, b.gen.DescribeJob(), b.gen.ChaptersJob(), b.gen.ReadalongJob(), b.gen.ContributeJob(), corrector, b.podcasts, b.podcasts.PollJob(), b.podcasts.FetchJob(), b.podcasts.RetainJob(),
		audiblePoll, b.audibleImport, audibleSync, b.newLibrivox(meta, opts.Logger, serverID))
	// The contributing stage asks a share job's run about its share through the
	// runner, which finds a job still waiting for its lane slot too.
	b.gen.AskThrough(b.runner)
	conn.onChange = b.linkChanged
	// An unpair on the page stops the pairing's jobs: cancelled here, with
	// nothing more sent to that server (its leases lapse them).
	conn.onUnpair = func(cl *link.Client) { b.runner.Unpaired(cl) }
	return b, oneTime, nil
}

// config is the current configuration.
func (b *Bridge) config() config.Config { return *b.cfg.Load() }

// mount says where the Bridge sees a library (the current config's mapping).
func (b *Bridge) mount(id int64, root string) (string, bool) { return b.config().MountFor(id, root) }

// server is the runner's view of the link: nil while unpaired or refused, and
// until a heartbeat on the current link has gone through, so no job (a resumed
// one included) runs before the server's libraries are known.
func (b *Bridge) server() jobs.Server {
	b.mu.Lock()
	ready := !b.lastBeat.IsZero()
	b.mu.Unlock()
	if !ready {
		return nil
	}
	// A link whose server's id isn't known yet runs nothing: a job's server is
	// told by its id (jobs.Runner.linkFor). beat learns it first.
	if cl := b.conn.Client(); cl != nil && cl.ServerID() != "" {
		return cl
	}
	return nil
}

// refusedReason is what the page says while the server refuses the token.
const refusedReason = "the server refused the Bridge's token. If it was unpaired in the server's console or " +
	"another Bridge was paired, pair it again; if the admin who paired it lost the role for a while, it " +
	"comes back by itself (it tries again every 5 minutes)"

// tokenRefused handles a 401 the runner got on srv: only a refusal of the
// current link counts, never one of a link a re-pair has replaced (a job of
// the previous pairing still reporting with its revoked token).
func (b *Bridge) tokenRefused(srv jobs.Server) {
	if cl, ok := srv.(*link.Client); ok {
		b.conn.Refuse(context.Background(), cl, refusedReason)
	}
}

// linkChanged runs after a pair or an unpair, and when the server refuses the
// token or takes it again: a new link beats at once (so the console sees it and
// the mappings are checked), and the runner looks again once that heartbeat
// has listed the libraries (server).
func (b *Bridge) linkChanged() {
	b.mu.Lock()
	b.beatGen++
	b.lastBeat, b.beatErr = time.Time{}, ""
	b.acceptsSetup, b.acceptsInternet, b.acceptsNarration, b.acceptsFlags = false, false, false, false
	b.setupRefusedAt, b.internetRefusedAt, b.narrationRefusedAt, b.flagsRefusedAt = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	b.libsFitAt, b.libsFitLogged = time.Time{}, false
	b.libs.Forget()
	b.mu.Unlock()
	b.Kick()
	b.runner.Wake()
}

// Kick asks for a heartbeat now.
func (b *Bridge) Kick() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// listen opens the page's listener (a test swaps in one that fails).
var listen = func(ctx context.Context, addr string) (net.Listener, error) {
	return (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
}

// Run serves the page and runs the heartbeat and the runner until ctx ends,
// or the page's server fails (its error is returned once everything stopped).
func (b *Bridge) Run(ctx context.Context) error {
	// A group probe the last heartbeat started (Probe) isn't one of the loops
	// below. Waited for last, once everything else is closed: cut short by ctx
	// it still removes its job dir from the staging volume, and one another
	// uid claimed and never finished takes the box's cancel wait to give up.
	defer b.box.Wait()
	defer b.podcastHTTP.Close()
	defer b.librivoxHTTP.Close()
	defer func() { _ = b.db.Close() }()
	// Before the store closes, on every return (a failed listen too): the
	// background tasks write to it. The stop below logs after them; a second
	// stop does nothing.
	defer b.bg.stop()
	// The heartbeat and the runner stop with ctx: a failing page server must
	// stop them too, or Run would wait for them for ever.
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cfg := b.config()
	// Listen before pairing: a start that can't serve must not use up the code.
	ln, err := listen(ctx, cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Listen, err)
	}
	if code := strings.TrimSpace(os.Getenv("AUDIOSILO_BRIDGE_PAIR_CODE")); code != "" && b.conn.Client() == nil {
		if cfg.Server.URL == "" {
			b.log.Warn("bridge: AUDIOSILO_BRIDGE_PAIR_CODE is set without AUDIOSILO_BRIDGE_SERVER_URL; pair from the Bridge's page")
		} else if err := b.conn.Pair(ctx, cfg.Server.URL, code); err != nil {
			b.log.Warn("bridge: pairing with the code from the environment failed", "server", cfg.Server.URL, "err", err)
		}
	}
	srv := &http.Server{
		Handler:           api.New(b, b.auth, b.hub, web.New(), b.log).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	b.log.Info("bridge: started", "version", b.version, "page", "http://"+ln.Addr().String(), "data", b.dataDir,
		"key_source", string(b.keySrc), "paired", b.conn.Client() != nil)

	var wg sync.WaitGroup
	wg.Add(6)
	go func() { defer wg.Done(); b.runEngine(ctx) }()
	go func() { defer wg.Done(); b.sweepAudibleLoop(ctx) }()
	go func() { defer wg.Done(); heartbeatLoop(ctx, b.kick, b.beat) }()
	go func() { defer wg.Done(); b.runner.Run(ctx) }()
	go func() { defer wg.Done(); b.audiblePush.Run(ctx) }()
	serveErr := make(chan error, 1)
	go func() {
		defer wg.Done()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()
	select {
	case <-ctx.Done():
	case err = <-serveErr:
		b.log.Error("bridge: the page's server failed", "err", err)
	}
	stop()
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shut)
	wg.Wait()
	// Before the store closes: an unpair whose forget failed leaves the jobs
	// the stop cut short to the next start, which must not read the pairing
	// back (Conn.finishUnpair).
	b.conn.finishUnpair(shut)
	b.bg.stop()
	b.log.Info("bridge: stopped")
	return err
}

// bgTasks are the Bridge's background tasks (Bridge.bg): each runs with the
// tasks' context, and stop ends that context and waits for every task started;
// none starts after stop.
type bgTasks struct {
	mu     sync.Mutex
	wg     sync.WaitGroup
	ctx    context.Context //nolint:containedctx // the tasks' lifetime, ended by stop
	cancel context.CancelFunc
}

func (t *bgTasks) init() { t.ctx, t.cancel = context.WithCancel(context.Background()) }

// run starts fn in the background with the tasks' context (nothing once stopped).
func (t *bgTasks) run(fn func(context.Context)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx.Err() == nil {
		t.wg.Go(func() { fn(t.ctx) })
	}
}

// stop ends the tasks' context and waits for the tasks started.
func (t *bgTasks) stop() {
	t.mu.Lock()
	t.cancel()
	t.mu.Unlock()
	t.wg.Wait()
}

// optionalFields names the heartbeat's optional fields: each is sent only once
// a reply accepts it (an older server refuses a field it doesn't know).
type optionalFields struct{ setup, internet, narration, flags bool }

func (o optionalFields) any() bool { return o.setup || o.internet || o.narration || o.flags }

// present are st's optional fields.
func present(st link.Status) optionalFields {
	return optionalFields{setup: st.Setup != nil, internet: st.InternetReachable != nil, narration: st.ReadalongNarration,
		flags: len(st.Flags) > 0}
}

// without is st with the fields drop names left out.
func (o optionalFields) without(st link.Status) link.Status {
	if o.setup {
		st.Setup = nil
	}
	if o.internet {
		st.InternetReachable = nil
	}
	if o.narration {
		st.ReadalongNarration = false
	}
	if o.flags {
		st.Flags = nil
	}
	return st
}

// dropOptional sends st again after the server refused it (a plain 400),
// without the optional field it refused, and reports which it left out. The
// server's 400 doesn't name the field (an unknown one, after a downgrade, is
// a bare "invalid request"), so with more than one present each is left out
// alone first, in order (setup, internet_reachable, readalong_narration, flags), and
// only when none alone helps do all go. A failure other than a 400 before the
// plain beat says nothing about the fields: none is reported refused, and the
// next beat sends them all again. The plain beat's failure, of any kind, still
// reports what it left out, so the next beat is plain too; but no beat went
// through to name a field (a bad core field, a fault), so beat holds none off
// for the hour.
func dropOptional(ctx context.Context, cl *link.Client, st link.Status) (reply *link.StatusReply, refused optionalFields, err error) {
	all := present(st)
	var singles []optionalFields
	if all.setup {
		singles = append(singles, optionalFields{setup: true})
	}
	if all.internet {
		singles = append(singles, optionalFields{internet: true})
	}
	if all.narration {
		singles = append(singles, optionalFields{narration: true})
	}
	if all.flags {
		singles = append(singles, optionalFields{flags: true})
	}
	var tries []optionalFields
	if len(singles) > 1 {
		tries = singles
	}
	tries = append(tries, all)
	for i, drop := range tries {
		if reply, err = cl.Heartbeat(ctx, drop.without(st)); err == nil || i == len(tries)-1 {
			return reply, drop, err
		}
		if !badRequest(err) {
			break
		}
	}
	return nil, optionalFields{}, err
}

// badRequest reports a server's 400.
func badRequest(err error) bool {
	var apiErr *link.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest
}

// refuseOptional holds off, for statusRetryAfter, each optional field a beat
// that went through had to leave out (dropOptional): the replies' accepts are
// ignored for it until then. Called with b.mu held.
func (b *Bridge) refuseOptional(refused optionalFields) {
	now := time.Now()
	if refused.setup {
		b.setupRefusedAt = now
	}
	if refused.internet {
		b.internetRefusedAt = now
	}
	if refused.narration {
		b.narrationRefusedAt = now
	}
	if refused.flags {
		b.flagsRefusedAt = now
	}
}

// heartbeatFlags are the flags this Bridge sends (link.Status.Flags) under cfg:
// carryover_community while the metadata client has a service to ask.
func heartbeatFlags(cfg config.Config) []string {
	var flags []string
	if strings.TrimSpace(cfg.Metadata.BaseURL) != "" {
		flags = append(flags, link.FlagCarryoverCommunity)
	}
	return flags
}

// heartbeatLoop reports every HeartbeatEvery, and at once when kicked.
func heartbeatLoop(ctx context.Context, kick <-chan struct{}, beat func(context.Context)) {
	for ctx.Err() == nil {
		beat(ctx)
		// A delayed heartbeat has just sent the status. Start the next
		// interval here so no tick accumulated during Retry-After.
		select {
		case <-ctx.Done():
			return
		case <-time.After(HeartbeatEvery):
		case <-kick:
		}
	}
}

// beat sends one heartbeat with the last mapping checks, records the server's
// libraries, and starts a mapping check when one is due or the libraries
// changed.
func (b *Bridge) beat(ctx context.Context) {
	cl := b.conn.Client()
	if cl == nil {
		b.conn.finishUnpair(ctx) // an unpair that couldn't forget the pairing
		b.retryRefused(ctx)
		return
	}
	if cl.ServerID() == "" {
		// A pairing stored without its server's id (or a pairing answer that
		// named none): the id is asked for before the link counts (server).
		cl = b.conn.learnServerID(ctx, cl)
	}
	// A hand-off's fallback from the Bridge's group ends without a restart once
	// the agent container takes the group's file again (bridge#79).
	b.box.Probe(ctx)
	b.mu.Lock()
	gen, withSetup, withInternet, withNarration, withFlags := b.beatGen, b.acceptsSetup, b.acceptsInternet, b.acceptsNarration, b.acceptsFlags
	fitting := !b.libsFitAt.IsZero() && time.Since(b.libsFitAt) < statusRetryAfter
	b.mu.Unlock()
	cfg := b.config()
	st := link.Status{Version: b.version, Kinds: b.runner.Kinds(), Libraries: b.libs.Statuses(), Workers: b.linkWorkers(ctx),
		UIURL: cfg.PublicURL, Estimates: b.estimates(ctx)}
	if withSetup {
		s := b.setup(ctx)
		st.Setup = &s
	}
	if withInternet {
		st.InternetReachable = b.internet.status(ctx)
	}
	st.ReadalongNarration = withNarration
	if withFlags {
		st.Flags = heartbeatFlags(cfg)
	}
	whole, cut := len(st.Libraries), 0
	if fitting {
		st, cut = link.FitLibraries(st, link.LegacyStatusBytes, link.LegacyStatusLibraries)
	}
	reply, err := cl.Heartbeat(ctx, st)
	// A list refused for its size (an older server's 64 KiB or 512 libraries,
	// a newer one's 2 MiB, a proxy's 413) would be refused on every beat: the
	// Bridge only learns the server's libraries from a reply. The beat goes
	// again at once with a list cut to fit (server#445). Only a refusal that
	// says it is the size's (link.SizeRefusal): any other 400 leaves the list
	// whole, and the optional fields are what go next.
	fitNow := false
	if err != nil && cut == 0 && link.SizeRefusal(err, st) {
		if fitted, n := link.FitLibraries(st, link.LegacyStatusBytes, link.LegacyStatusLibraries); n > 0 {
			st, cut, fitNow = fitted, n, true
			reply, err = cl.Heartbeat(ctx, st)
		}
	}
	var refused optionalFields
	var refusal error // the server's answer to the beat with every field, for the log
	if err != nil && present(st).any() && badRequest(err) {
		// After a downgrade or a malformed optional field, the beat goes again
		// without the field the server refused.
		refusal = err
		reply, refused, err = dropOptional(ctx, cl, st)
	}
	// Only a beat that went through without a field names it refused.
	dropped := err == nil && refused.any()
	if ctx.Err() != nil {
		return
	}
	b.mu.Lock()
	if gen != b.beatGen {
		b.mu.Unlock()
		return
	}
	changed, kick, logFit, narrationNow, narrationOn := false, false, false, false, false
	if err == nil {
		b.refuseOptional(refused)
		// The libraries are recorded before the link counts as ready (server),
		// and under the lock, so a reply from before a pair or an unpair can't
		// land after it.
		changed = b.libs.SetLibraries(reply.Libraries)
		b.lastBeat, b.beatErr = time.Now(), ""
		switch {
		case fitNow && dropped:
			// The cut list was refused too, until an optional field went: the
			// size isn't known to be why, so the next beat sends the whole
			// list (without that field) and a refusal of that is the size's.
		case fitNow:
			b.libsFitAt = time.Now()
			logFit, b.libsFitLogged = !b.libsFitLogged, true
		case !fitting:
			// The whole list went through: a later refusal is news again.
			b.libsFitAt, b.libsFitLogged = time.Time{}, false
		}
		// refuseOptional stamped what was refused; the fields still in their
		// hour stay off whatever the reply accepts.
		b.acceptsSetup = time.Since(b.setupRefusedAt) >= statusRetryAfter && reply.Accepting(link.AcceptSetup)
		b.acceptsInternet = time.Since(b.internetRefusedAt) >= statusRetryAfter && reply.Accepting(link.AcceptInternetReachable)
		b.acceptsNarration = time.Since(b.narrationRefusedAt) >= statusRetryAfter && reply.Accepting(link.AcceptReadalongNarration)
		b.acceptsFlags = time.Since(b.flagsRefusedAt) >= statusRetryAfter && reply.Accepting(link.AcceptFlags)
		narrationNow, narrationOn = b.acceptsNarration && !withNarration, b.acceptsNarration
		kick = b.acceptsSetup && !withSetup || b.acceptsInternet && !withInternet || narrationNow ||
			b.acceptsFlags && !withFlags && len(heartbeatFlags(cfg)) > 0
	} else {
		b.beatErr = err.Error()
		// When dropOptional's plain beat failed too (a bad core field, a
		// fault), nothing named a field, so none is held off for the hour, but
		// the beats go without them until a reply accepts them again: one
		// request a beat, not a refused one and dropOptional's retries every
		// time. Any other failure reports none refused and changes nothing.
		b.acceptsSetup = b.acceptsSetup && !refused.setup
		b.acceptsInternet = b.acceptsInternet && !refused.internet
		b.acceptsNarration = b.acceptsNarration && !refused.narration
		b.acceptsFlags = b.acceptsFlags && !refused.flags
	}
	b.mu.Unlock()
	if dropped {
		b.log.Warn("bridge: the server refused an optional heartbeat field; sending beats without it",
			"setup", refused.setup, "internet_reachable", refused.internet, "readalong_narration", refused.narration,
			"flags", refused.flags, "err", refusal)
	}
	if logFit {
		b.log.Warn("bridge: the server refused the heartbeat's library list for its size; sending the mappings that fit until it takes them all",
			"libraries", whole, "left_out", cut)
	}
	if kick {
		b.Kick() // send newly negotiated fields now
	}
	if narrationNow || narrationOn && (changed || b.transcriptsFailed()) {
		// A server that has the route hears the list now; one whose last send
		// failed (unreachable, a fault) hears it again once a beat goes through,
		// and a changed library list (the list holds only its books) sends it
		// again too.
		b.reportTranscripts()
	}
	// Due runs every beat, a changed list or not, and a failed heartbeat too: it
	// takes the interval that caps a kept mapping state, and ends the states
	// kept past it (a server rate-limiting the checks limits the heartbeat as
	// well, and those states must still end).
	interval := time.Duration(cfg.Mapping.CheckMinutes) * time.Minute
	switch {
	case errors.Is(err, link.ErrUnauthorized):
		b.conn.Refuse(ctx, cl, refusedReason)
		return
	case err != nil:
		b.log.Warn("bridge: heartbeat failed", "err", err)
		b.libs.Due(time.Now(), interval) // no check while the server fails it
		return
	}
	// The dispatcher compares eligibility, so an unchanged heartbeat leaves
	// outstanding claims alone while capability changes refresh them now.
	b.runner.Wake()
	// The server just answered: the time to send a removal it still owes
	// (only then, so a server that is down never slows the heartbeat). In the
	// background, so a DELETE the server is slow to answer never holds up the
	// beat or the mapping check, and only while cl is still the pairing's
	// link: a beat that raced an unpair and a pairing never drops the new
	// pairing's removals as an ended one's.
	b.bg.run(func(ctx context.Context) {
		if b.conn.Client() == cl {
			b.audible.RetryRemoval(ctx, cl)
		}
	})
	// A run due only for slow folders checks just those (DueIDs).
	if due, ids := b.libs.DueIDs(time.Now(), interval); changed || due {
		if changed {
			ids = nil
		}
		b.CheckMappings(ctx, ids...)
	}
}

// retryRefused tries a refused token again when its retry is due: a heartbeat
// that goes through ends the refusal.
func (b *Bridge) retryRefused(ctx context.Context) {
	cl := b.conn.retryClient()
	if cl == nil {
		return
	}
	cfg := b.config()
	_, err := cl.Heartbeat(ctx, link.Status{Version: b.version, Kinds: b.runner.Kinds(), Libraries: []link.LibraryStatus{},
		Workers: []link.Worker{}, UIURL: cfg.PublicURL})
	switch {
	case err == nil:
		b.conn.accept(ctx, cl)
	case errors.Is(err, link.ErrUnauthorized):
		b.conn.Refuse(ctx, cl, refusedReason) // still refused: the next retry in RefusedRetry
	default:
		b.log.Warn("bridge: retrying the refused token failed", "err", err)
	}
}

// sweepPodcasts removes the old podcast partials no checkpoint records
// (podcastjob's SweepPartials, which spaces its own sweeps). Like sweepLibrivox
// it runs after a mapping check, once the podcast libraries' mounts are known
// and checked.
func (b *Bridge) sweepPodcasts(ctx context.Context) {
	if b.podcasts == nil || ctx.Err() != nil {
		return
	}
	b.podcasts.SweepPartials(ctx)
}

// CheckMappings checks the libraries ids (every library with none) in the
// background and beats once the check is done. A check asked for while one runs
// follows it (mapping.Registry.Check).
func (b *Bridge) CheckMappings(ctx context.Context, ids ...int64) {
	cl := b.conn.Client()
	if cl == nil {
		return
	}
	go func() {
		// A check queued behind a running one is run (and beaten) by that one:
		// beating here too would ask for it again while it is still due.
		if b.libs.Check(ctx, cl, b.mount, time.Now, ids...) {
			// A check the server didn't answer keeps the last results: the
			// page says so per library, the log says why.
			if until, why := b.libs.Held(); why != "" && ctx.Err() == nil {
				b.log.Warn("bridge: the server didn't answer a mapping check; keeping the last results and checking again later",
					"err", why, "again_at", until.Format(time.RFC3339))
			}
			b.Kick()
			go b.sweepAudible(ctx, cl)
			b.sweepLibrivox(ctx)
			b.sweepPodcasts(ctx)
		}
	}()
}
