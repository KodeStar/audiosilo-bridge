// Package pipeline wires the real stage executors into the scheduler. It provides a
// composite scheduler.Executor that routes each pipeline stage to its implementation.
// As of M7 EVERY pipeline stage is real (contributing publishes the sidecars to
// KodeStar/audiosilo-meta). The mechanical stages are inspecting -> internal/audio.Inspect,
// splitting -> internal/audio.Split, asr -> the per-chapter internal/asr loop,
// sanitizing -> internal/transcript normalization, qa_sweep -> the internal/qa
// degeneration sweep, retranscribing -> internal/repair (tail-clip + adoption),
// correcting -> the internal/spelling engine, and validating -> canonicalize +
// audiosilo-meta n-gram. The AGENT stages (markers_normalizing, qa_adjudicating,
// spelling_research, fact_pass, synthesizing, auditing, fixing) run internal/agent
// through the shared runAgent driver. The scheduler API is unchanged: it sees one
// Executor.
//
// A stage that cannot proceed on a human-fixable precondition (media tools or an agent
// backend unavailable, a not-confident marker verdict, a spelling gate failure, a
// non-converging QA/fix loop) PARKS the book needs_attention (Retry re-admits it)
// rather than failing; only a genuine error fails a book.
//
// Each real stage writes its _done/<stage>.json sentinel as its final durable action
// (the crash-resume contract) and returns the branch decision the state machine
// consults. The composite lives here, not in the scheduler, so the scheduler stays
// free of audio/ASR/agent/tool concerns; server.go constructs it with the resolved
// ffmpeg/ffprobe paths, the selected ASR backend, and the selected agent runner.
package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/agent"
	"github.com/kodestar/audiosilo-bridge/internal/asr"
	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/eta"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/pricing"
	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/repair"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/scratch"
	"github.com/kodestar/audiosilo-bridge/internal/secrets"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
	"github.com/kodestar/audiosilo-bridge/internal/toolfetch"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// ASRSetup carries the ASR backend the composite executor runs the asr stage on,
// its capability (so a book fails with a clear message when ASR is unavailable),
// and the resolved model/language recorded as transcript provenance.
type ASRSetup struct {
	Backend  asr.Backend
	Cap      asr.Capability
	Model    string
	Language string
}

// onCPU reports whether a segment would decode now on this machine's CPU. The backend
// is asked, not Cap: the engine's routes each segment (workers.Router), so where one
// goes changes as workers come and go.
func (s ASRSetup) onCPU(ctx context.Context) bool {
	if s.Backend == nil {
		return false
	}
	c, err := s.Backend.Detect(ctx)
	return err == nil && c.Device == asr.DeviceCPU
}

// ToolConfig carries the explicit ffmpeg/ffprobe config paths so the executor can
// re-resolve a tool LOCALLY after startup (an operator who named a binary meant
// that one). Empty fields fall back to the beside-the-binary / $PATH lookup.
type ToolConfig struct {
	FFmpegPath  string
	FFprobePath string
}

// AgentModels routes each agent stage to a model per backend. Claude keys the claude
// backend, OpenAI the codex backend, Compatible an OpenAI-compatible endpoint
// (bridge#84: every stage named, as an endpoint has no default model); a missing
// key means the backend CLI's default model. It is a plain-map view of
// config.AgentConfig so the pipeline package never imports internal/config.
type AgentModels struct {
	Claude     map[string]string
	OpenAI     map[string]string
	Compatible map[string]string
}

// AgentEfforts routes optional reasoning-effort overrides independently from
// model selection. Production currently leaves both maps empty, preserving the
// backend defaults; the benchmark harness uses them to make effort a controlled
// experimental variable rather than ambient CLI configuration.
type AgentEfforts struct {
	Claude map[string]string
	OpenAI map[string]string
}

// Config configures a composite Executor. FFmpeg/FFprobe are the tool paths
// resolved at startup ("" when unresolved); Tools carries the explicit config
// paths honored on a later re-resolution. ASR is the backend chosen at startup and
// ASRSelect lets a stage re-run asr.Select when that backend was unavailable.
//
// The Agent* fields drive the agent stages. Agent is the runner chosen at startup
// (nil when no CLI was available); AgentAvail is its availability (surfaced on
// /system); AgentSelect lets a stage re-run agent.Select when the runner was
// unavailable at startup (the operator installs a CLI, then Retry); AgentModels is
// the per-stage model routing; AgentTimeout bounds one invocation; Secrets is
// threaded so a lazy re-Select can inject an API key into the child env.
type Config struct {
	DB        *store.DB
	FFmpeg    string
	FFprobe   string
	Tools     ToolConfig
	DataDir   string
	ASR       ASRSetup
	ASRSelect asr.SelectConfig
	Log       *slog.Logger
	Fallback  scheduler.Executor

	Agent        agent.Runner
	AgentAvail   agent.Availability
	AgentSelect  agent.SelectConfig
	AgentModels  AgentModels
	AgentEfforts AgentEfforts
	AgentTimeout time.Duration
	// AgentConcurrency is the effective global invocation cap inside the executor.
	// MaxAgentsPerBook independently bounds safe fan-out within one book. Keeping
	// AgentConcurrency's field name here avoids breaking test/embedding callers; the
	// user-facing config calls it the effective global invocation limit.
	AgentConcurrency int
	MaxAgentsPerBook int
	// BookBudgetUSD caps the total agent spend for one book: an agent stage parks the
	// book budget_exceeded (with everything already recorded) once its summed cost reaches
	// this, before spending more. 0 disables the guard (config seeds a large default; set
	// a very large value to effectively disable). From config.agent.book_budget_usd.
	BookBudgetUSD float64
	// MonthlyBudgetUSD caps the agent spend of a calendar month (UTC) across every
	// book, checked beside BookBudgetUSD before each agent run: a run over it parks
	// budget_exceeded until the 1st of the next month (0 = no monthly cap). From
	// config.agent.monthly_budget_usd.
	MonthlyBudgetUSD float64
	// MonthlyBudget, when set, is read at every check instead of MonthlyBudgetUSD
	// (the Bridge's page edits the budget while the engine runs).
	MonthlyBudget func() float64
	// AgentRedetect, when set, replaces agent.Select as the way an unavailable
	// runner is looked for again: the Bridge re-detects its agent container and
	// never a CLI of its own (decision 15).
	AgentRedetect func(context.Context) (agent.Runner, agent.Availability)
	Pricing       pricing.Table
	Secrets       secrets.Store

	// Contribution (M7) drives the contributing stage. Meta resolves a book's work
	// slug and reads sidecar coverage (nil = metadata disabled); TokenSource resolves a
	// GitHub credential for issue mode (nil = no credential); ContribMode is
	// issue|local; ContribCommunityRepo is the owner/name of the metadata
	// database's COMMUNITY repository, which takes the characters/recaps sidecars
	// (add-work proposals go to the core repository through contrib.Service, not
	// through this stage); ContribBaseURL overrides the GitHub REST base for tests
	// (empty = api.github.com); an explicit ExportRoot also copies local sidecars there.
	Meta                 MetaCoverage
	TokenSource          TokenResolver
	ContribMode          string
	ContribCommunityRepo string
	ContribBaseURL       string
	ExportRoot           string
	// ShareOff, when set, answers the contributing stage for an engine book in
	// issue mode why it is to stay local: "" while a sidecars.generate job that
	// shares the book still shares it, store.ShareSkippedContributionsOff when
	// one has its share turned off, store.ShareSkippedNoShareJob when no open
	// generate-and-share job follows the book (nothing can say the share still
	// stands). The stage keeps a book with a reason local and records it
	// (store.DB.KeepBookLocal). An error when the server couldn't be asked (the
	// stage then parks and looks again; nothing is filed). With ask the server
	// is asked now (just before the stage files): a job hears share_off only in
	// an answer to a report, which can be a keepalive away. Without, only what
	// is known here answers, with no request, and an error for a job that can't
	// be asked at all (the stage asks so before its lookups).
	// generate.Handler.ShareOff; nil asks nothing (tests).
	ShareOff func(ctx context.Context, bookID int64, ask bool) (why string, err error)
}

// Executor is the composite stage executor. ffmpeg/ffprobe are the resolved tool
// paths ("" when unavailable, in which case the audio stages PARK their book
// needs_attention with a clear, human-fixable message while the rest of the daemon
// keeps working - a missing tool is a startup precondition a person can fix and
// retry, not a hard failure). Because a tool or ASR backend can appear AFTER
// startup (the operator installs it, then hits Retry), the asr/inspect/split stages
// lazily re-detect on entry under mu; Lane A (cap 1) makes ASR contention trivial,
// but Lane C (cap 2) can re-resolve tools concurrently, so mu guards the mutable
// ffmpeg/ffprobe/asr fields. dataDir is the daemon data dir the ASR backend derives
// its venv/model cache from. fallback runs every stage the real executors don't yet
// implement. db is used to account a book's scratch size once a stage has written
// durable artifacts.
type Executor struct {
	db *store.DB

	mu         sync.Mutex // guards ffmpeg, ffprobe, asr, agentRunner, agentAvail
	ffmpeg     string
	ffprobe    string
	asr        ASRSetup
	agentRun   agent.Runner
	agentAvail agent.Availability

	ffmpegCfg             string
	ffprobeCfg            string
	dataDir               string
	asrSelect             asr.SelectConfig
	agentSelect           agent.SelectConfig
	agentModels           AgentModels
	agentEfforts          AgentEfforts
	agentTimeout          time.Duration
	agentWorkers          atomic.Int64 // per-book fan-out ceiling
	agentSlots            *slotPool
	invocationMu          sync.Mutex
	activeInvocations     map[int64]int
	globalInvocationLimit int
	bookBudgetUSD         float64
	monthlyBudget         func() float64
	pricing               pricing.Table
	secrets               secrets.Store
	log                   *slog.Logger
	fallback              scheduler.Executor

	// Contribution-stage deps (M7); see Config.
	meta                 MetaCoverage
	tokenSource          TokenResolver
	contribMode          string
	contribCommunityRepo string
	contribBaseURL       string
	exportRoot           string
	shareOff             func(ctx context.Context, bookID int64, ask bool) (string, error)

	// redetectASR re-selects an ASR backend when the frozen one is unavailable. It is
	// a field so a test can inject a scripted result; NewExecutor sets it to
	// defaultRedetectASR (a real asr.Select).
	redetectASR func(context.Context) (asr.Backend, asr.Capability, string)
	// redetectAgent re-selects an agent runner when the frozen one is unavailable,
	// mirroring redetectASR. A test injects a scripted result; NewExecutor sets it to
	// defaultRedetectAgent (a real agent.Select).
	redetectAgent func(context.Context) (agent.Runner, agent.Availability)
	// clipCutter, when non-nil, overrides the ffmpeg-based tail-clip cutter (tests
	// inject a fake so the retranscribing tail-clip path needs no real ffmpeg). nil in
	// production - the retranscribing stage builds repair.FFmpegClipCutter.
	clipCutter repair.ClipCutter
	// adoptStep runs at each point an adoption can be stopped at (marked, raw, derived,
	// layers: adoptRaw), for a test to stop it there. A no-op in production.
	adoptStep func(step string) error
	// backoff, when non-nil, overrides the agent rate-limit backoff schedule runAgent
	// uses; nil uses agent.DefaultBackoff. A test injects a tiny schedule so a
	// rate-limit retry path does not sleep for real minutes.
	backoff []time.Duration
}

// NewExecutor builds a composite executor from cfg, delegating unimplemented stages
// to cfg.Fallback (the stub executor). cfg.DB may be nil in tests that don't assert
// scratch accounting; cfg.Log nil discards warnings.
func NewExecutor(cfg Config) *Executor {
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	globalWorkers := max(cfg.AgentConcurrency, 1)
	agentWorkers := cfg.MaxAgentsPerBook
	if agentWorkers < 1 {
		// Compatibility for existing constructors/tests: the old single value was
		// both the global semaphore and fact-pass worker count.
		agentWorkers = globalWorkers
	}
	if cfg.MonthlyBudget == nil {
		budget := cfg.MonthlyBudgetUSD
		cfg.MonthlyBudget = func() float64 { return budget }
	}
	e := &Executor{
		adoptStep:             func(string) error { return nil },
		db:                    cfg.DB,
		ffmpeg:                cfg.FFmpeg,
		ffprobe:               cfg.FFprobe,
		asr:                   cfg.ASR,
		agentRun:              cfg.Agent,
		agentAvail:            cfg.AgentAvail,
		ffmpegCfg:             cfg.Tools.FFmpegPath,
		ffprobeCfg:            cfg.Tools.FFprobePath,
		dataDir:               cfg.DataDir,
		asrSelect:             cfg.ASRSelect,
		agentSelect:           cfg.AgentSelect,
		agentModels:           cfg.AgentModels,
		agentEfforts:          cfg.AgentEfforts,
		agentTimeout:          cfg.AgentTimeout,
		agentSlots:            newSlotPool(globalWorkers),
		activeInvocations:     make(map[int64]int),
		globalInvocationLimit: globalWorkers,
		bookBudgetUSD:         cfg.BookBudgetUSD,
		monthlyBudget:         cfg.MonthlyBudget,
		pricing:               cfg.Pricing,
		secrets:               cfg.Secrets,
		log:                   log,
		fallback:              cfg.Fallback,

		meta:                 cfg.Meta,
		tokenSource:          cfg.TokenSource,
		contribMode:          cfg.ContribMode,
		contribCommunityRepo: cfg.ContribCommunityRepo,
		contribBaseURL:       cfg.ContribBaseURL,
		exportRoot:           cfg.ExportRoot,
		shareOff:             cfg.ShareOff,
	}
	e.agentWorkers.Store(int64(agentWorkers))
	e.redetectASR = e.defaultRedetectASR
	e.redetectAgent = e.defaultRedetectAgent
	if cfg.AgentRedetect != nil {
		e.redetectAgent = cfg.AgentRedetect
	}
	return e
}

// AgentInvocationRuntime exposes live executor occupancy without coupling the
// scheduler to pipeline implementation details.
func (e *Executor) AgentInvocationRuntime() (total int, byBook map[int64]int, capacity int) {
	e.invocationMu.Lock()
	defer e.invocationMu.Unlock()
	byBook = make(map[int64]int, len(e.activeInvocations))
	for id, n := range e.activeInvocations {
		byBook[id], total = n, total+n
	}
	return total, byBook, e.globalInvocationLimit
}

func (e *Executor) AgentMaxPerBook() int { return int(e.agentWorkers.Load()) }

// SetAgentConcurrency changes the agent concurrency the executor was built with
// (the global invocation cap and the per-book fan-out, both n) while it runs: the
// Bridge follows its agent container's slots. Invocations running past a lower cap
// finish; new ones wait until the count is under it.
func (e *Executor) SetAgentConcurrency(n int) {
	n = max(n, 1)
	e.agentWorkers.Store(int64(n))
	e.invocationMu.Lock()
	e.globalInvocationLimit = n
	e.invocationMu.Unlock()
	e.agentSlots.setCap(n)
}

// slotPool is a counting semaphore whose size can change while it is held.
type slotPool struct {
	mu   sync.Mutex
	cap  int
	used int
	// wake is closed (and replaced) whenever a slot frees or the size changes.
	wake chan struct{}
}

func newSlotPool(n int) *slotPool { return &slotPool{cap: max(n, 1), wake: make(chan struct{})} }

// acquire takes a slot, waiting for one; ctx ending first returns its error.
func (p *slotPool) acquire(ctx context.Context) error {
	for {
		p.mu.Lock()
		if p.used < p.cap {
			p.used++
			p.mu.Unlock()
			return nil
		}
		wake := p.wake
		p.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// release gives a slot back.
func (p *slotPool) release() {
	p.mu.Lock()
	p.used--
	p.broadcastLocked()
	p.mu.Unlock()
}

// setCap resizes the pool.
func (p *slotPool) setCap(n int) {
	p.mu.Lock()
	p.cap = max(n, 1)
	p.broadcastLocked()
	p.mu.Unlock()
}

func (p *slotPool) broadcastLocked() {
	close(p.wake)
	p.wake = make(chan struct{})
}

// ASRCapability returns the executor's current ASR capability (which a stage may
// have re-detected after a retry). Safe for concurrent use.
func (e *Executor) ASRCapability() asr.Capability {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.asr.Cap
}

// ToolPaths returns the executor's current resolved media-tool paths (which a stage
// may have re-detected after a retry). Safe for concurrent use.
func (e *Executor) ToolPaths() (ffmpeg, ffprobe string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ffmpeg, e.ffprobe
}

// ASRRoute is the route a new segment would take now.
func (e *Executor) ASRRoute(ctx context.Context) eta.ASRRoute {
	e.mu.Lock()
	setup := e.asr
	e.mu.Unlock()
	switch {
	case setup.Backend != nil && setup.Backend.ID() == asr.IDWorker:
		return eta.ASRRemote
	case setup.onCPU(ctx):
		return eta.ASRLocalCPU
	}
	return eta.ASRLocal
}

// ensureASR re-selects a backend when the frozen one is unavailable, adopting a
// now-available result for this and future runs. Detect is cheap (PATH/stat).
func (e *Executor) ensureASR(ctx context.Context) ASRSetup {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.asr.Backend != nil && e.asr.Cap.Available {
		return e.asr
	}
	if b, cap, model := e.redetectASR(ctx); b != nil && cap.Available {
		e.asr.Backend, e.asr.Cap, e.asr.Model = b, cap, model
	}
	return e.asr
}

// readyASR is the shared ensure-ASR-or-park preamble the asr and retranscribing
// stages both open with: re-select a backend (adopting one installed after startup),
// park needs_attention when none is available, then prepare it (fetch the binary/
// model, build the venv) - an EnsureReady failure is an environment precondition, so
// it parks (ctx cancellation propagates cleanly). The park strings are the exact ones
// tests assert; keep them byte-identical.
func (e *Executor) readyASR(ctx context.Context) (ASRSetup, error) {
	setup := e.ensureASR(ctx)
	if setup.Backend == nil || !setup.Cap.Available {
		return setup, scheduler.ParkWithCode(state.ParkASRUnavailable, "ASR unavailable: "+asrUnavailableDetail(setup.Cap)+" - fix this, then retry")
	}
	if err := setup.Backend.EnsureReady(ctx); err != nil {
		if ctx.Err() != nil {
			return setup, ctx.Err()
		}
		return setup, scheduler.ParkWithCode(state.ParkASRUnavailable, "ASR setup failed ("+setup.Backend.ID()+"): "+err.Error()+" - fix this, then retry")
	}
	return setup, nil
}

// defaultRedetectASR re-runs asr.Select and reports a usable backend, or nil when
// none is available. It is the production redetectASR.
func (e *Executor) defaultRedetectASR(ctx context.Context) (asr.Backend, asr.Capability, string) {
	b, cap, err := asr.Select(ctx, e.asrSelect)
	if err != nil || b == nil {
		return nil, asr.Capability{}, ""
	}
	model := e.asrSelect.Model
	if model == "" {
		model = asr.DefaultModelFor(cap.Backend)
	}
	return b, cap, model
}

// ensureTools re-resolves any unresolved media tool LOCALLY (explicit config path
// -> beside the binary -> PATH; no auto-download), adopting a now-present tool.
func (e *Executor) ensureTools() (ffmpeg, ffprobe string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ffmpeg == "" {
		e.ffmpeg = toolfetch.LocateBinary("ffmpeg", e.ffmpegCfg)
	}
	if e.ffprobe == "" {
		e.ffprobe = toolfetch.LocateBinary("ffprobe", e.ffprobeCfg)
	}
	return e.ffmpeg, e.ffprobe
}

// Execute routes a stage to its implementation. As of M7 every pipeline stage is
// handled here (contributing landed in M7); the fallback runs only an unrecognized
// state, which the state machine never produces.
func (e *Executor) Execute(ctx context.Context, book store.Book, stage state.State, r scheduler.StageReport) (scheduler.StageResult, error) {
	switch stage {
	case state.Inspecting:
		return e.inspect(ctx, book, r)
	case state.MarkersNormalizing:
		return e.markersNormalize(ctx, book, r)
	case state.Splitting:
		return e.split(ctx, book, r)
	case state.ASR:
		return e.asrStage(ctx, book, r)
	case state.ChapterDetecting:
		return e.chapterDetect(ctx, book, r)
	case state.Sanitizing:
		return e.sanitize(ctx, book, r)
	case state.QASweep:
		return e.qaSweep(ctx, book, r)
	case state.QAAdjudicating:
		return e.qaAdjudicate(ctx, book, r)
	case state.Retranscribing:
		return e.retranscribe(ctx, book, r)
	case state.ReadalongAligning:
		return e.readalongAlign(ctx, book, r)
	case state.SpellingResearch:
		return e.spellingResearch(ctx, book, r)
	case state.Correcting:
		return e.correcting(ctx, book, r)
	case state.Extracting:
		return e.extract(ctx, book, r)
	case state.ChapterMapping:
		return e.chapterMapping(ctx, book, r)
	case state.FactPass:
		return e.factPass(ctx, book, r)
	case state.Synthesizing:
		return e.synthesize(ctx, book, r)
	case state.Validating:
		return e.validateSidecarsStage(ctx, book, r)
	case state.Auditing:
		return e.audit(ctx, book, r)
	case state.Fixing:
		return e.fixSidecars(ctx, book, r)
	case state.Contributing:
		return e.contribute(ctx, book, r)
	default:
		return e.fallback.Execute(ctx, book, stage, r)
	}
}

// MediaToolsUnavailableMsg is the needs_attention reason the audio stages park a
// book with when ffmpeg/ffprobe could not be resolved at startup. It is a
// known-at-startup, human-fixable precondition (install the tools or enable
// auto-download), so parking - which Retry re-admits - fits better than a hard
// failure. Exported so a test (and the UI) can assert/label it exactly.
const MediaToolsUnavailableMsg = "media tools unavailable: ffmpeg/ffprobe not found - install them or enable auto-download, then retry"

// ManifestChangedMsg parks a book whose manifest fingerprint no longer matches the
// one recorded when transcription began - the existing raw transcripts belong to a
// different edition and must not be silently reused. Exported so tests/UI can assert it.
const ManifestChangedMsg = "source audio or chapter layout changed since transcription - the existing transcripts belong to a different edition; cancel the job, then generate the book again to re-transcribe"

// ErrHasMarkerChapters and ErrHasFileChapters fail a chapters-only book whose
// audio already has chapters (its inspect found markers, or a file per chapter);
// ErrPartialMarker and ErrUnknownLength one whose single file has none but can't be
// transcribed in windows either (the windows are for a file with no markers, or one
// over the whole of it, and are cut by its length). The chapters.detect job reports
// them as they are, so they are sentences. A stage error becomes the book's error
// verbatim, and the engine keeps no failure code beside it, so the job knows them by
// their text (ChaptersRefusals; generate reads the inspect run's error).
var (
	ErrHasMarkerChapters = errors.New("The book already has chapters: its audio file carries chapter markers") //nolint:staticcheck // ST1005: a sentence the console shows as it is
	ErrHasFileChapters   = errors.New("The book already has chapters: its chapters are its audio files")       //nolint:staticcheck // ST1005: likewise
)

var (
	ErrPartialMarker = errors.New("The book's audio file carries one chapter marker, covering only part of it, so its chapters can't be found in the narration: remove the marker from the file, then try again") //nolint:staticcheck // ST1005: likewise
	ErrUnknownLength = errors.New("The book's audio file doesn't say how long it is, so its chapters can't be found in the narration")                                                                            //nolint:staticcheck // ST1005: likewise
)

// ChaptersRefusals are the sentences a chapters-only book's inspect fails with.
var ChaptersRefusals = []error{ErrHasMarkerChapters, ErrHasFileChapters, ErrPartialMarker, ErrUnknownLength}

// ErrReadalongNoLength fails a read-along book whose one file has chapter markers
// that can't be used and no length to cut it into windows by.
var ErrReadalongNoLength = errors.New("The book's audio file doesn't say how long it is, so it can't be lined up with the ebook") //nolint:staticcheck // ST1005: a sentence the console shows as it is

// chaptersRefusal is why a chapters-only book's inspect made no windows (m is not a
// windows manifest): its chapters are its files or its markers, or its one file has
// a marker over only part of it, or no length to cut it by.
func chaptersRefusal(m audio.Manifest, markers audio.MarkerStats) error {
	switch {
	case m.Style == audio.StyleFiles:
		return ErrHasFileChapters
	case markers.Seen <= 1 && m.Duration <= 0:
		return ErrUnknownLength
	case markers.Seen == 1:
		return ErrPartialMarker
	}
	return ErrHasMarkerChapters
}

// asrInfoName is the provenance sidecar the asr stage writes (backend/model/
// language + the manifest fingerprint and any accepted-empty chapters) and the
// sanitize stage reads to stamp normalized transcripts.
const asrInfoName = "asr.json"

// asrProvenance is the persisted backend/model/language the asr stage used, plus
// the manifest fingerprint that gates a resume against a changed edition and the
// chapters an ASR run accepted as legitimately empty.
//
// Backend, Model and Language are the run's configured settings, the ones
// KeptTranscription compares with a new run's: a worker's decode never changes
// them. What decoded each segment is in Segments (Windows once chapter detection
// has renumbered them), and a reuse needs each segment's model to be one that
// would decode it now (ASRSettings.decodes).
type asrProvenance struct {
	Backend       string             `json:"backend"`
	Model         string             `json:"model"`
	Language      string             `json:"language"`
	ManifestSHA   string             `json:"manifest_sha,omitempty"`
	EmptyChapters []int              `json:"empty_chapters,omitempty"`
	Segments      map[int]asr.Decode `json:"segments,omitempty"`
	// Detection synthesizes new chapters from the original window decodes.
	Windows map[int]asr.Decode `json:"windows,omitempty"`
	// SettingsChanged: a resumed run decoded segments under a configured model or
	// language other than the one above (changed while the earlier raws were
	// kept), so no one setting describes the transcript and KeptTranscription
	// never reuses it.
	SettingsChanged bool `json:"settings_changed,omitempty"`
}

// inspect probes the book's source audio, writes probe.json + manifest.json, and
// records whether the chapter markers are contiguous (drives the
// markers_normalizing skip). It writes the stage sentinel as its final action.
func (e *Executor) inspect(ctx context.Context, book store.Book, r scheduler.StageReport) (scheduler.StageResult, error) {
	ffmpeg, ffprobe := e.ensureTools()
	if ffprobe == "" {
		return scheduler.StageResult{}, scheduler.ParkWithCode(state.ParkMediaToolsUnavailable, MediaToolsUnavailableMsg)
	}
	// Time only the productive body (after the tool-availability check) for the rate.
	start := time.Now()
	// ffmpeg places a markerless file's window cuts in silences (Phase 1d); without
	// it they fall at their targets, and split parks for the missing tool anyway. A
	// long markerless book is one short probe of the source per cut, so the stage
	// beats its heartbeat meanwhile (the supervisor's stale-heartbeat detector).
	var manifest audio.Manifest
	var markers audio.MarkerStats
	err := runWithStageHeartbeat(ctx, r, func(elapsed time.Duration) string {
		return fmt.Sprintf("inspecting: still placing the transcription windows (%s elapsed)", humanDuration(elapsed))
	}, func() error {
		var ierr error
		// A read-along never maps markers with an agent: a table that isn't usable
		// is transcribed in windows, as a markerless file is (decision 3).
		opts := audio.InspectOptions{WindowUnusable: book.Goal == state.GoalReadalong}
		manifest, markers, ierr = audio.InspectWith(ctx, book.AudioSource(), book.WorkDir, ffprobe, ffmpeg, opts)
		return ierr
	})
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("inspect: %w", err)
	}
	// A chapters-only book (goal chapters, the chapters.detect job) exists to find
	// chapters the book doesn't have. One that has them, or whose file can't be
	// transcribed in windows, fails here, in words the job hands the console as they
	// are.
	if book.Goal == state.GoalChapters && manifest.Style != audio.StyleWindows {
		return scheduler.StageResult{}, chaptersRefusal(manifest, markers)
	}
	// A read-along book goes straight to splitting, so its manifest must be one
	// split can cut: the files, a usable marker table or the windows.
	if book.Goal == state.GoalReadalong && manifest.Style == audio.StyleMarkers && !markers.Usable() {
		return scheduler.StageResult{}, ErrReadalongNoLength
	}
	if r.Note != nil {
		if manifest.Style == audio.StyleWindows {
			r.Note(fmt.Sprintf("no chapter markers: transcribing in %s of about 25 minutes, then finding the chapters in the narration",
				countNoun(manifest.ChapterCount, "window")))
		}
		// Name the vocabulary gap out loud. An empty manifest from a file that HAS a full
		// marker table is a one-line parser gap with a free deterministic recovery, but in
		// the log it used to be indistinguishable from a genuinely markerless file - so
		// every new marker dialect had to be rediscovered by hand from a parked book.
		if markers.NoneRecognized() && manifest.Style != audio.StyleWindows {
			r.Note(fmt.Sprintf(
				"%s present, but none in a chapter-marker format this build recognizes - "+
					"the draft manifest is empty and marker normalization will try to map them",
				countNoun(markers.Seen, "embedded chapter marker")))
		}
		if markers.Positional {
			r.Note(fmt.Sprintf(
				"%s state no chapter numbers, but they tile the recording - numbered by marker order",
				countNoun(markers.Seen, "embedded chapter marker")))
		}
		// Unmapped narration is the failure that used to be invisible: the numbering can
		// look perfect while an unnumbered interlude, prologue or epilogue is dropped from
		// the map entirely, never split and never transcribed. Name the spans and their
		// marker titles so the reason a book routed to marker normalization is on the log.
		if !markers.Complete {
			r.Note("audio not covered by the draft chapter map, so marker normalization must map it: " +
				audio.DescribeSpans(markers.Unmapped))
		}
	}
	// Record the manifest chapter count so the ETA engine has a real per-book total
	// for the per-chapter stages instead of its default. Best-effort bookkeeping (nil
	// db in tests, or a lost row); a failure never fails the stage.
	if e.db != nil {
		_ = e.db.SetBookChapters(context.WithoutCancel(ctx), book.ID, manifest.ChapterCount)
		_ = e.db.SetBookDuration(context.WithoutCancel(ctx), book.ID, manifest.Duration)
	}
	// MarkersContiguous is the persisted sentinel's routing flag; the verdict it carries
	// is now Usable() - numbering AND coverage - because a map can number perfectly while
	// losing hours of narration.
	result := scheduler.StageResult{
		MarkersContiguous: markers.Usable(),
		Metrics: metrics(map[string]any{
			"style":            manifest.Style,
			"chapter_count":    manifest.ChapterCount,
			"duration_sec":     manifest.Duration,
			"contiguous":       markers.Contiguous,
			"complete":         markers.Complete,
			"positional":       markers.Positional,
			"markers_seen":     markers.Seen,
			"unmapped_spans":   len(markers.Unmapped),
			"unmapped_summary": audio.DescribeSpans(markers.Unmapped),
			"windowed":         manifest.Style == audio.StyleWindows,
		}),
		RateSample: rateSample(1, time.Since(start).Seconds()),
	}
	if err := scheduler.WriteSentinel(book.WorkDir, string(state.Inspecting), result); err != nil {
		return scheduler.StageResult{}, err
	}
	return result, nil
}

const splitTransientMaxAttempts = 3

// splitTransientRetryDelay is a var so tests can exercise retry without production sleeps.
var splitTransientRetryDelay = 2 * time.Second

// splitWithRetries runs the resumable split, retrying in place when the source mount
// reports the transient interruption audio.IsTransientSourceErr classifies (the
// classifier lives beside the code that composes the error, so the two cannot drift).
// Re-calling Split is safe and cheap: completed chapter FLACs are skipped, and the
// staged local copy of the source survives the failed attempt.
//
// It returns the total time spent asleep between attempts so the caller can subtract it
// from the stage's productive seconds - the same contract the agent runner uses for
// rate-limit backoff. Backoff is waiting, not work; charging it to the learned
// chapters/sec rate would make every later book's ETA wrong.
func splitWithRetries(ctx context.Context, m audio.Manifest, book store.Book, ffmpeg string, r scheduler.StageReport, progress audio.ProgressFunc) (slept time.Duration, err error) {
	m, err = manifestAtBook(m, book.AudioSource())
	if err != nil {
		return 0, err
	}
	for attempt := 1; ; attempt++ {
		err = audio.Split(ctx, m, book.WorkDir, ffmpeg, progress)
		if err == nil || attempt == splitTransientMaxAttempts || !audio.IsTransientSourceErr(err) {
			return slept, err
		}
		if r.Note != nil {
			r.Note(fmt.Sprintf("splitting: source read was interrupted; retrying resumable split (%d/%d)", attempt+1, splitTransientMaxAttempts))
		}
		delay := time.Duration(attempt) * splitTransientRetryDelay
		if werr := timeutil.SleepCtx(ctx, delay); werr != nil {
			return slept, werr
		}
		slept += delay
	}
}

// split converts each manifest chapter into a mono/16 kHz FLAC, reporting progress
// per chapter, then writes the stage sentinel. A narrowly classified transient source-mount
// interruption is retried in-place; completed chapter FLACs are resumable and are skipped.
func (e *Executor) split(ctx context.Context, book store.Book, r scheduler.StageReport) (scheduler.StageResult, error) {
	ffmpeg, _ := e.ensureTools()
	if ffmpeg == "" {
		return scheduler.StageResult{}, scheduler.ParkWithCode(state.ParkMediaToolsUnavailable, MediaToolsUnavailableMsg)
	}
	manifest, err := audio.ReadManifest(book.WorkDir)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("split: read manifest (inspect must run first): %w", err)
	}
	// Fail closed: inspect now writes a draft manifest even for non-contiguous markers
	// (so markers_normalizing has something to correct), so a routing regression could
	// otherwise let split cut FLACs straight through a book at its credit/sample
	// boundaries. A non-contiguous manifest here means markers_normalizing did not run
	// (or did not replace the draft) - a loud error, never a silent bad split.
	if !audio.Contiguous(manifest.Chapters) {
		return scheduler.StageResult{}, fmt.Errorf("split: manifest is not contiguous - markers_normalizing must run first")
	}
	// Capture the resume baseline (first report) and final done so the rate counts only
	// chapters split THIS run, not any a prior interrupted run already produced.
	//
	// The productive clock starts at the FIRST progress report, not here, and the retry
	// backoff is subtracted below - the two exclusions StageResult.RateSample requires.
	// audio.Split emits that first report AFTER staging the source locally, so a copy of
	// a multi-GB book off a slow mount (minutes) is setup, not split throughput; the
	// transient-retry sleeps are waiting, not work. Charging either to the learned
	// chapters/sec would skew every later book's ETA.
	firstDone, lastDone := 0, 0
	haveFirst := false
	var splitStart time.Time
	progress := func(done, total int) {
		if !haveFirst {
			firstDone, haveFirst = done, true
			splitStart = time.Now()
		}
		lastDone = done
		if r.Progress != nil {
			r.Progress(done, total)
		}
	}
	var slept time.Duration
	err = runWithStageHeartbeat(ctx, r, func(elapsed time.Duration) string {
		return fmt.Sprintf("splitting: ffmpeg still running (%s elapsed)", humanDuration(elapsed))
	}, func() error {
		var serr error
		slept, serr = splitWithRetries(ctx, manifest, book, ffmpeg, r, progress)
		return serr
	})
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("split: %w", err)
	}
	e.accountScratch(ctx, book)
	productiveSeconds := 0.0
	if haveFirst {
		productiveSeconds = (time.Since(splitStart) - slept).Seconds()
	}
	result := scheduler.StageResult{
		Metrics: metrics(map[string]any{
			"style":         manifest.Style,
			"chapter_count": manifest.ChapterCount,
		}),
		RateSample: rateSample(lastDone-firstDone, productiveSeconds),
	}
	if err := scheduler.WriteSentinel(book.WorkDir, string(state.Splitting), result); err != nil {
		return scheduler.StageResult{}, err
	}
	return result, nil
}

// asrStage transcribes each chapter FLAC to a raw transcript under transcripts-raw/.
// It is RESUMABLE: a chapter whose raw output already parses complete is skipped, a
// malformed/partial one is deleted and re-transcribed, and ctx cancellation returns
// cleanly with completed chapters intact. Each completed raw file is frozen 0444
// (durable evidence, never rewritten by a later stage). The backend runs one
// chapter at a time here, and the scheduler's capacity-1 ASR lane guarantees only
// one book transcribes at a time (Metal-contention constraint). Normalization is a
// separate stage (sanitizing) so the raw layer stays untouched.
//
// Between chapters it gives its turn up (scheduler.ErrYield) to the short work waiting
// for the lane, once it has published a chapter in this run: a long book is never
// held back for good, nor a correction or a read-along for hours. It goes on as any
// resume does, transcribing nothing twice.
//
// It re-detects the ASR backend on entry (ensureASR) so an operator who installs a
// backend after startup can Retry into it, and it fingerprints the manifest: if the
// recorded fingerprint no longer matches (the source/chapter layout changed since
// transcription began) it parks rather than silently reusing raws for a different
// edition.
func (e *Executor) asrStage(ctx context.Context, book store.Book, r scheduler.StageReport) (scheduler.StageResult, error) {
	// Ensure the backend is selected AND prepared (or park needs_attention). A missing
	// backend is a known, human-fixable precondition (install python3+mlx-whisper or a
	// whisper-cli binary); the fetch/venv build behind EnsureReady is likewise an
	// environment precondition, never a book-content error - Retry re-admits the book
	// once the human fixes it.
	setup, err := e.readyASR(ctx)
	if err != nil {
		return scheduler.StageResult{}, err
	}
	manifest, err := audio.ReadManifest(book.WorkDir)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("asr: read manifest (inspect must run first): %w", err)
	}
	if len(manifest.Chapters) == 0 {
		return scheduler.StageResult{}, fmt.Errorf("asr: manifest has no chapters")
	}
	// Guard against reusing raws that belong to a different edition: if the manifest
	// fingerprint changed since transcription began, park (do NOT delete the raws -
	// they are 0444 evidence). An empty prior fingerprint (a work dir from before
	// this guard existed) is treated as unknown, not a mismatch.
	fp, err := manifestFingerprint(book.WorkDir)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("asr: fingerprint manifest: %w", err)
	}
	prior := readASRProvenance(book.WorkDir)
	if prior.ManifestSHA != "" && prior.ManifestSHA != fp {
		return scheduler.StageResult{}, scheduler.ParkWithCode(state.ParkManifestChanged, ManifestChangedMsg)
	}
	rawDir := filepath.Join(book.WorkDir, transcript.RawDir)
	if err := os.MkdirAll(rawDir, 0o750); err != nil {
		return scheduler.StageResult{}, err
	}
	total := len(manifest.Chapters)
	// Progress baseline: count the chapters already transcribed on entry (a resume) so
	// the FIRST report reflects prior work and an already-complete chapter never ticks
	// the counter. This keeps the scheduler's EWMA unit span (first..last reported done)
	// measuring only what THIS run actually transcribed - a resume that did 3 of 84
	// records 3 units, not 84. The predicate matches the loop's skip test (rawComplete).
	completed := 0
	for _, ch := range manifest.Chapters {
		if rawComplete(filepath.Join(rawDir, transcript.RawName(ch.Chapter))) {
			completed++
		}
	}
	// Record the fingerprint at stage START so a crash mid-loop still lets a later
	// resume detect a subsequent manifest change. With no raw kept (a first run, or
	// the transcript tier purged, which keeps asr.json) nothing recorded describes
	// the transcript this run makes: its settings are the configured ones.
	prov := prior
	if prov.Backend == "" || completed == 0 {
		prov.Backend, prov.Model, prov.Language = setup.Backend.ID(), setup.Model, setup.Language
	}
	if completed == 0 {
		prov.SettingsChanged, prov.Segments, prov.EmptyChapters = false, nil, nil
	}
	prov.ManifestSHA = fp
	if prov.Segments == nil {
		prov.Segments = make(map[int]asr.Decode)
	}
	if err := writeASRProvenance(book.WorkDir, prov); err != nil {
		return scheduler.StageResult{}, fmt.Errorf("asr: write provenance: %w", err)
	}
	// Publish a completed raw only after its provenance is durable. A crash
	// between the two writes leaves a segment to decode again on resume.
	pending := filepath.Join(rawDir, ".pending")
	if err := os.MkdirAll(pending, 0o750); err != nil {
		return scheduler.StageResult{}, err
	}
	done := completed
	if r.Progress != nil {
		r.Progress(done, total)
	}
	for _, ch := range manifest.Chapters {
		if err := ctx.Err(); err != nil {
			return scheduler.StageResult{}, err // clean pause/cancel/shutdown; completed chapters remain
		}
		rawPath := filepath.Join(rawDir, transcript.RawName(ch.Chapter))
		if rawComplete(rawPath) {
			// Resume: this chapter is already done (counted in the baseline above). Re-freeze
			// it if a crash landed between the write and the chmod, so the immutability guard
			// always holds, but do NOT re-tick progress - it was not processed this run.
			if info, serr := os.Stat(rawPath); serr == nil && info.Mode().Perm() != 0o444 {
				if err := os.Chmod(rawPath, 0o444); err != nil { //nolint:gosec // immutability guard on a non-secret artifact
					e.log.Warn("asr: could not re-freeze completed raw", "path", rawPath, "err", err)
				}
			}
			continue
		}
		if done > completed && r.YieldWanted != nil && r.YieldWanted() {
			if r.Note != nil {
				r.Note(fmt.Sprintf("asr: %d of %d chapters transcribed; letting shorter work waiting for speech recognition go first", done, total))
			}
			return scheduler.StageResult{}, scheduler.ErrYield
		}
		_ = os.Remove(rawPath) // clear any malformed/partial output before retrying
		flac := filepath.Join(book.WorkDir, audio.ChaptersDir, audio.ChapterFileName(ch.Chapter))
		if !fsutil.IsFile(flac) {
			return scheduler.StageResult{}, fmt.Errorf("asr: chapter %d FLAC missing (%s); split must run first", ch.Chapter, flac)
		}
		var decoded asr.Decode
		pendingRaw := filepath.Join(pending, transcript.RawName(ch.Chapter))
		empty, err := e.transcribeChapter(ctx, r, setup, flac, pending, pendingRaw, ch, &decoded)
		if err != nil {
			return scheduler.StageResult{}, err
		}
		// The configured settings changed since the kept raws were made (the stage
		// start took the configured ones when none were kept): the transcript is
		// mixed (a worker decodes with its own model, but the configured language).
		if settingDiffers(prov.Language, setup.Language) || (!decoded.Remote && settingDiffers(prov.Model, setup.Model)) {
			prov.SettingsChanged = true
		}
		prov.Segments[ch.Chapter] = decoded
		prov.EmptyChapters = slices.DeleteFunc(prov.EmptyChapters, func(n int) bool { return n == ch.Chapter })
		if empty {
			prov.EmptyChapters = append(prov.EmptyChapters, ch.Chapter)
		}
		if err := writeASRProvenance(book.WorkDir, prov); err != nil {
			return scheduler.StageResult{}, err
		}
		if err := os.Rename(pendingRaw, rawPath); err != nil {
			return scheduler.StageResult{}, err
		}
		if r.ASRDecoded != nil {
			r.ASRDecoded(decoded.Remote, ch.Duration, decoded.Seconds)
		}
		// Freeze the raw output: it is durable audit evidence the sanitize stage only
		// reads, so make it read-only (immutability guard). It is a non-secret
		// transcript, so a world-readable read-only mode is intended. A chmod failure
		// is logged, not fatal - the transcript itself is complete.
		if err := os.Chmod(rawPath, 0o444); err != nil { //nolint:gosec // immutability guard on a non-secret artifact
			e.log.Warn("asr: could not freeze raw transcript", "path", rawPath, "err", err)
		}
		done++
		if r.Progress != nil {
			r.Progress(done, total)
		}
	}
	// Every raw is published: what is left in .pending is a backend's side output,
	// or an attempt a crash cut short.
	_ = os.RemoveAll(pending)
	e.accountScratch(ctx, book)

	result := scheduler.StageResult{
		// A windows manifest's transcripts are windows, not chapters: the chapters
		// are found in them next (chapter_detecting).
		Windowed: manifest.Style == audio.StyleWindows,
		Metrics: metrics(map[string]any{
			"backend":       prov.Backend,
			"model":         prov.Model,
			"chapter_count": total,
		}),
	}
	if err := scheduler.WriteSentinel(book.WorkDir, string(state.ASR), result); err != nil {
		return scheduler.StageResult{}, err
	}
	return result, nil
}

// asrChapterDecodeFloor and the multiples bound a single chapter's decode. A whisper
// repetition-collapse decode can run many times the audio length; past this bound the
// decode is killed and retried ONCE with NoContext (context-conditioning off, which
// usually breaks a deterministic collapse), and if that also exceeds the bound the book
// parks. Bound = max(floor, multiple x audio-duration). A healthy decode on a small
// machine's CPU runs at about 2.8x the audio (an Intel N305), so the CPU has a multiple
// of its own, well clear of that. Vars so tests can shorten them.
var asrChapterDecodeFloor = 10 * time.Minute
var asrChapterDecodeMultiple = 3.0
var asrCPUChapterDecodeMultiple = 10.0

// asrChapterDecodeBound returns the per-chapter decode deadline for a chapter of the given
// audio duration, decoded on this machine's CPU or not (a worker or a GPU): max(floor,
// multiple x duration). A zero/negative/unknown duration yields the floor (the multiple
// term is non-positive, so the floor dominates).
func asrChapterDecodeBound(audioDurationSec float64, onCPU bool) time.Duration {
	multiple := asrChapterDecodeMultiple
	if onCPU {
		multiple = asrCPUChapterDecodeMultiple
	}
	return max(asrChapterDecodeFloor, time.Duration(multiple*audioDurationSec*float64(time.Second)))
}

// decodeTimeout is the cause a decode's context ends with past its bound.
type decodeTimeout struct{ bound time.Duration }

func (e *decodeTimeout) Error() string {
	return "the decode exceeded its " + humanDuration(e.bound) + " bound"
}

// decodeBoundPoll is how often withDecodeBound asks whether the decode moved.
const decodeBoundPoll = 30 * time.Second

// withDecodeBound is ctx ended (cause decodeTimeout) once bound has passed. The routed
// backend moves a segment mid-decode, and starts it again there: to this machine's CPU
// when its worker goes, back to a worker that connects. So bound is asked as the decode
// runs, and a changed one counts from the change. The whole attempt still ends at the
// longest bound it had, counted from its start, however often it moves.
func withDecodeBound(ctx context.Context, bound func() time.Duration) (context.Context, context.CancelFunc) {
	dctx, cancel := context.WithCancelCause(ctx)
	started, limit := time.Now(), bound()
	go func() {
		moved, longest := started, limit
		left := func() time.Duration { return min(limit-time.Since(moved), longest-time.Since(started)) }
		timer := time.NewTimer(min(left(), decodeBoundPoll))
		defer timer.Stop()
		for {
			select {
			case <-dctx.Done():
				return
			case <-timer.C:
			}
			if now := bound(); now != limit {
				moved, limit, longest = time.Now(), now, max(longest, now)
			}
			rest := left()
			if rest <= 0 {
				over := limit
				if longest-time.Since(started) <= 0 {
					over = longest
				}
				cancel(&decodeTimeout{bound: over})
				return
			}
			timer.Reset(min(rest, decodeBoundPoll))
		}
	}()
	return dctx, func() { cancel(nil) }
}

// asrDecodeTimeoutMsg is the needs_attention reason a chapter parks with when its whisper
// decode blew past the per-chapter time bound even after the NoContext retry - a likely
// repetition-collapse decode running many times the audio length. It names the chapter and
// the bound and points a human at the fix (inspect the chapter audio, then Retry), mirroring
// the tone of the other park messages.
func asrDecodeTimeoutMsg(chapter int, bound time.Duration) string {
	return fmt.Sprintf("asr: chapter %d exceeded its %s decode time bound even after a no-context retry - the chapter audio may be pathological (a repetition-collapse decode); inspect it, then Retry", chapter, humanDuration(bound))
}

// transcribeChapter runs the backend for one chapter under a per-chapter decode deadline and
// guards against two known ASR failure modes.
//
//   - A pathologically slow decode (a whisper repetition collapse running many times the
//     audio length): each decode runs under a deadline of asrChapterDecodeBound for the
//     audio's length and where the attempt runs (withDecodeBound: a segment can move
//     mid-decode).
//     A first (context-conditioned) decode that times out is retried ONCE with NoContext
//     (which usually breaks a deterministic collapse); if the NoContext decode ALSO times out
//     the book parks (ParkASRDecodeTimeout) rather than running for hours. A parent-context
//     cancel (a clean pause/shutdown) is distinguished from a child decode timeout and
//     returned unchanged.
//   - An empty transcript (a silent/near-silent decode) that still passes the structural
//     Complete check: a zero-segment result is retried ONCE, then accepted (returning
//     empty=true so the caller records the chapter in provenance) rather than looping forever.
//
// The two retries are independent: an empty NoContext decode still gets its one empty-retry.
// Every decode attempt starts from a clean rawPath. A genuine transcription/completeness
// error is returned as-is.
func (e *Executor) transcribeChapter(ctx context.Context, r scheduler.StageReport, setup ASRSetup, flac, rawDir, rawPath string, ch audio.Chapter, decoded *asr.Decode) (empty bool, err error) {
	chapter := ch.Chapter
	bound := func() time.Duration { return asrChapterDecodeBound(ch.Duration, setup.onCPU(ctx)) }
	// noContext escalates on a decode timeout (context-conditioning drives the collapse we
	// are here to break); emptyRetried tracks the one allowed empty-transcript retry. Both
	// are independent one-shot state, so the two failure modes compose cleanly.
	noContext := false
	emptyRetried := false
	for {
		if err := ctx.Err(); err != nil {
			return false, err // clean pause/cancel/shutdown before a fresh attempt
		}
		_ = os.Remove(rawPath) // every attempt starts from a clean raw (partial/empty/timed-out output)
		// InitialPrompt is intentionally empty: verified spellings come from the spelling
		// stage. Seeding a guess would make a wrong spelling recur.
		job := asr.Job{Audio: flac, OutDir: rawDir, Chapter: chapter, Language: setup.Language, NoContext: noContext,
			Start: ch.Start, Duration: ch.Duration, Result: decoded}
		// Bound this decode: a repetition-collapse decode would otherwise run for hours. A
		// slow chapter has no mid-chapter progress to report, so the heartbeat ticker keeps
		// the supervisor's stale-heartbeat/no_progress detectors from killing a healthy decode
		// within the bound.
		*decoded = asr.Decode{Backend: setup.Backend.ID(), Device: setup.Cap.Device, Model: setup.Model}
		started := time.Now()
		dctx, cancel := withDecodeBound(ctx, bound)
		terr := transcribeWithHeartbeat(dctx, r, "asr", chapter, func() error {
			return setup.Backend.Transcribe(dctx, job)
		})
		cancel()
		if terr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err() // PARENT cancelled: a clean pause/shutdown, not a failure
			}
			if late, ok := errors.AsType[*decodeTimeout](context.Cause(dctx)); ok {
				// The CHILD deadline fired while the parent is alive: a decode timeout.
				if !noContext {
					e.log.Warn("asr: chapter decode exceeded its time bound; retrying without context-conditioning",
						"chapter", chapter, "bound", late.bound)
					if r.Note != nil {
						r.Note(fmt.Sprintf("asr: chapter %d exceeded its %s decode bound; retrying without context-conditioning", chapter, humanDuration(late.bound)))
					}
					noContext = true
					continue
				}
				// Already NoContext and it timed out AGAIN: stop and park for a human.
				return false, scheduler.ParkWithCode(state.ParkASRDecodeTimeout, asrDecodeTimeoutMsg(chapter, late.bound))
			}
			return false, fmt.Errorf("asr: transcribe chapter %d: %w", chapter, terr)
		}
		if !decoded.Remote && decoded.Seconds == 0 {
			decoded.Seconds = time.Since(started).Seconds()
		}
		raw, rerr := readChapterFile(ctx, rawPath)
		if readFailed(rerr) {
			return false, fmt.Errorf("asr: read chapter %d's transcript: %w", chapter, rerr)
		}
		if rerr != nil || !transcript.Complete(raw) {
			return false, fmt.Errorf("asr: chapter %d produced an incomplete transcript", chapter)
		}
		if !rawIsEmpty(raw) {
			return false, nil
		}
		if !emptyRetried {
			emptyRetried = true // one retry - a transient empty decode
			continue
		}
		e.log.Warn("asr: chapter produced an empty transcript; accepting", "chapter", chapter)
		return true, nil
	}
}

// writeChapterLayers writes a normalized chapter's JSON + plain-text layers; tr.Chapter
// selects the file names and the raw layer is never touched (it is the immutable
// source). With normalizeRaw it is sanitize's whole per-chapter derivation,
// shared by every writer of those layers so none can drift from sanitize's output
// (the retranscribe adopt path differs only in its stamp: the re-run's own backend
// and model). The JSON goes last: readChapterTranscript takes one it can read as the
// chapter's layers written, so a failure between the two is made good on a retry.
func writeChapterLayers(workDir string, tr transcript.Transcript) error {
	if err := transcript.WriteText(filepath.Join(workDir, transcript.TextDir), tr.Chapter, transcript.PlainText(tr)); err != nil {
		return fmt.Errorf("write text chapter %d: %w", tr.Chapter, err)
	}
	if err := transcript.WriteNormalized(filepath.Join(workDir, transcript.JSONDir), tr); err != nil {
		return fmt.Errorf("write normalized chapter %d: %w", tr.Chapter, err)
	}
	return nil
}

// sanitizedChapter is the transcript sanitize gives a chapter: its raw's (normalizeRaw),
// or the one it has where the raw isn't complete (cut short or damaged since asr, which
// leaves none). found is false for a chapter with no transcript whose raw is cut short
// past normalizing: it is lost, as readChapterTranscript has it, and qa_sweep names it.
// A read that keeps failing (retryRead) where the file would have decided is
// errReadChapter.
func sanitizedChapter(ctx context.Context, workDir string, prov asrProvenance, chapter int) (tr transcript.Transcript, found bool, err error) {
	raw, err := readChapterFile(ctx, filepath.Join(workDir, transcript.RawDir, transcript.RawName(chapter)))
	if cerr := ctx.Err(); cerr != nil && readFailed(err) {
		// A stop cut the tries short: the raw may be whole, so the transcript the
		// chapter has is never settled for on that.
		return transcript.Transcript{}, true, fmt.Errorf("%w %d: %w", errReadChapter, chapter, cerr)
	}
	complete := err == nil && transcript.Complete(raw)
	missing := false
	if !complete {
		tr, jerr := readTranscript(ctx, workDir, chapter)
		if jerr == nil {
			if tr.FromIncompleteRaw && readFailed(err) {
				// The whole raw may be back behind a read that failed: never settled
				// for part of the text on that.
				return transcript.Transcript{}, true, fmt.Errorf("%w %d: %w", errReadChapter, chapter, err)
			}
			return tr, true, nil
		}
		missing = errors.Is(jerr, os.ErrNotExist)
		if readFailed(jerr) {
			// A transcript the disk wouldn't hand over may be whole: never written
			// over with what is left of the raw.
			return transcript.Transcript{}, true, fmt.Errorf("%w %d transcript: %w", errReadChapter, chapter, jerr)
		}
	}
	if readFailed(err) {
		return transcript.Transcript{}, true, fmt.Errorf("%w %d: %w", errReadChapter, chapter, err)
	}
	if err != nil {
		return transcript.Transcript{}, true, fmt.Errorf("read chapter %d: %w", chapter, err)
	}
	tr, err = normalizeRaw(raw, prov, chapter)
	if err != nil {
		if missing {
			return transcript.Transcript{}, false, nil
		}
		return transcript.Transcript{}, true, err
	}
	tr.FromIncompleteRaw = !complete
	return tr, true, nil
}

// normalizeRaw normalizes a chapter's raw layer the way sanitize does: under the book's
// ASR provenance, with the chapter's own decode where a segment run recorded one.
func normalizeRaw(raw []byte, prov asrProvenance, chapter int) (transcript.Transcript, error) {
	meta := transcript.Meta{Chapter: chapter, Backend: prov.Backend, Model: prov.Model, Language: prov.Language}
	if segment, ok := prov.Segments[chapter]; ok {
		meta.Backend, meta.Model = segment.Backend, segment.Model
	}
	tr, err := transcript.Normalize(raw, meta)
	if err != nil {
		return transcript.Transcript{}, fmt.Errorf("normalize chapter %d: %w", chapter, err)
	}
	return tr, nil
}

// sanitize derives transcripts-json/ (normalized audiosilo-transcript/v1, NaN->null)
// and transcripts-text/ (concatenated segment text) from the immutable
// transcripts-raw/ layer. It respects ctx cancellation and never writes into
// transcripts-raw/. It deliberately re-derives EVERY chapter on each run (the
// derivation is cheap and idempotent) rather than tracking per-chapter freshness -
// the raw layer is the single source of truth, so a full re-derive is always
// correct and avoids a staleness-tracking bug class for no measurable cost
// (sanitizedChapter's exception aside).
func (e *Executor) sanitize(ctx context.Context, book store.Book, r scheduler.StageReport) (scheduler.StageResult, error) {
	rawDir := filepath.Join(book.WorkDir, transcript.RawDir)
	entries, err := os.ReadDir(rawDir)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("sanitize: read raw transcripts (asr must run first): %w", err)
	}
	var chapters []int
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		if n, ok := transcript.ParseChapter(ent.Name()); ok {
			chapters = append(chapters, n)
		}
	}
	if len(chapters) == 0 {
		return scheduler.StageResult{}, fmt.Errorf("sanitize: no raw transcripts found in %s", rawDir)
	}
	sort.Ints(chapters)

	prov := readASRProvenance(book.WorkDir)
	total := len(chapters)
	if r.Progress != nil {
		r.Progress(0, total)
	}
	// sanitize re-derives EVERY chapter each run, so its units are the whole chapter
	// count; time just the derive loop.
	deriveStart := time.Now()
	for i, chNum := range chapters {
		if err := ctx.Err(); err != nil {
			return scheduler.StageResult{}, err
		}
		tr, found, err := sanitizedChapter(ctx, book.WorkDir, prov, chNum)
		if err != nil {
			return scheduler.StageResult{}, fmt.Errorf("sanitize: %w", err)
		}
		if !found {
			e.log.Warn("sanitize: a chapter with no transcript has a raw cut short past reading; going on without it", "chapter", chNum)
		} else if err := writeChapterLayers(book.WorkDir, tr); err != nil {
			return scheduler.StageResult{}, fmt.Errorf("sanitize: %w", err)
		}
		if r.Progress != nil {
			r.Progress(i+1, total)
		}
	}
	deriveSeconds := time.Since(deriveStart).Seconds()
	e.accountScratch(ctx, book)

	result := scheduler.StageResult{
		Metrics:    metrics(map[string]any{"chapter_count": total}),
		RateSample: rateSample(total, deriveSeconds),
	}
	if err := scheduler.WriteSentinel(book.WorkDir, string(state.Sanitizing), result); err != nil {
		return scheduler.StageResult{}, err
	}
	return result, nil
}

// qaSweep runs the mechanical degeneration sweep (internal/qa) over the normalized
// transcripts the sanitize stage wrote, writes qa_report.json + qa_report.md into the
// work dir, and reports QAClean so the state machine branches to spelling_research
// (clean) or qa_adjudicating (dirty). It reads chapter durations from the manifest
// (a wph outlier is words-per-hour, so the sweep needs each chapter's length: its FLAC's
// where the manifest has none); a missing manifest or no transcripts at all (with no
// whole raw layer to rebuild them from) point at an out-of-order run, so they are loud
// errors naming the stage that must precede this one. A missing chapter transcript is
// rebuilt from the raw layer before the sweep, and a malformed one after it, then swept
// again (readChapterTranscript: a continued run reaches this stage without sanitizing
// first). The detectors are fast and fully in-memory, so only the rebuild of missing
// chapters and the measuring check ctx as they go.
// No scratch accounting: the two reports are tiny.
func (e *Executor) qaSweep(ctx context.Context, book store.Book, r scheduler.StageReport) (scheduler.StageResult, error) {
	if err := ctx.Err(); err != nil {
		return scheduler.StageResult{}, err
	}
	manifest, err := audio.ReadManifest(book.WorkDir)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("qa_sweep: read manifest (inspect must run first): %w", err)
	}
	if r.Progress != nil {
		r.Progress(0, 1)
	}
	start := time.Now()
	// qa.Run sweeps the chapters transcripts-json/ holds, so a missing one would go on
	// unswept (readalong_aligning would then rebuild and align it).
	var missing, lostText []int
	outcomes := loadRepairOutcomes(book.WorkDir)
	for _, ch := range manifest.Chapters {
		if err := ctx.Err(); err != nil {
			return scheduler.StageResult{}, err
		}
		if !fsutil.IsFile(filepath.Join(book.WorkDir, transcript.JSONDir, transcript.JSONName(ch.Chapter))) {
			missing = append(missing, ch.Chapter)
		} else if e.markLegacyPartial(book.WorkDir, ch.Chapter, outcomes[ch.Chapter]) {
			lostText = append(lostText, ch.Chapter)
		}
	}
	// With none left the raw layer rebuilds the book or nothing: what a half-done
	// purge left of it is no book to go on with. (asr leaves every chapter a complete
	// raw, an empty one included.)
	if len(missing) == len(manifest.Chapters) {
		var lost []int
		for _, ch := range missing {
			if err := ctx.Err(); err != nil {
				return scheduler.StageResult{}, err
			}
			if !rawComplete(filepath.Join(book.WorkDir, transcript.RawDir, transcript.RawName(ch))) {
				lost = append(lost, ch)
			}
		}
		if len(lost) > 0 {
			return scheduler.StageResult{}, fmt.Errorf("qa_sweep: no transcripts in %s, and no complete raw to rebuild %s from (asr and sanitizing must run first)", transcript.JSONDir, namedChapters(lost))
		}
	}
	// The chapters the book goes on without (no transcript and no complete raw), and
	// below those with only part of their text: the job's result names them.
	for _, ch := range missing {
		if err := ctx.Err(); err != nil {
			return scheduler.StageResult{}, err
		}
		_, found, err := e.readChapterTranscript(ctx, r, "qa_sweep", book.WorkDir, ch)
		if err != nil {
			return scheduler.StageResult{}, err
		}
		if !found {
			lostText = append(lostText, ch)
		}
	}
	durations := chapterDurations(manifest.Chapters)
	for ch, d := range durations {
		if d > 0 {
			continue
		}
		if durations[ch], err = e.flacLength(ctx, book.WorkDir, ch); err != nil {
			return scheduler.StageResult{}, err
		}
	}
	in := qa.Input{WorkDir: book.WorkDir, Durations: durations}
	rep, err := qa.Run(in)
	if err != nil {
		// A chapter transcript that is malformed is rebuilt from the raw layer
		// (readChapterTranscript, as the repair and aligning stages do) and the sweep
		// runs once more; one the raw can't rebuild fails naming both.
		for _, ch := range manifest.Chapters {
			if _, _, rerr := e.readChapterTranscript(ctx, r, "qa_sweep", book.WorkDir, ch.Chapter); rerr != nil {
				return scheduler.StageResult{}, rerr
			}
		}
		rep, err = qa.Run(in)
	}
	if err != nil {
		// The sweep reads transcripts-json/, which the sanitizing stage produces; a read
		// failure here means sanitizing has not run (or produced no output) yet.
		return scheduler.StageResult{}, fmt.Errorf("qa_sweep: degeneration sweep (sanitizing must run first): %w", err)
	}
	if err := qa.WriteReport(book.WorkDir, rep); err != nil {
		return scheduler.StageResult{}, fmt.Errorf("qa_sweep: write report: %w", err)
	}
	sweepSeconds := time.Since(start).Seconds()
	if r.Progress != nil {
		r.Progress(1, 1)
	}

	midChapterRuns := 0
	for _, run := range rep.RepeatedRuns {
		if run.Kind == qa.KindMidChapter {
			midChapterRuns++
		}
	}
	lostText = append(lostText, rep.Partial...)
	slices.Sort(lostText)
	lostText = slices.Compact(lostText)
	retranscribe := false
	if book.Goal == state.GoalReadalong {
		if retranscribe, err = e.readalongSweep(ctx, book, rep, r); err != nil {
			return scheduler.StageResult{}, err
		}
	}
	sweepMetrics := map[string]any{
		// chapter_count keeps the cross-stage meaning (the book's manifest
		// chapter count, like inspect/split/asr/sanitize) - NOT qa's internal
		// wph-stats count, which excludes chapter 0 and lives in qa_report.json.
		"chapter_count":      len(manifest.Chapters),
		"wph_outliers":       len(rep.WPHOutliers),
		"mid_chapter_runs":   midChapterRuns,
		"cross_segment":      len(rep.CrossSegment),
		"within_segment":     len(rep.WithinSegment),
		"multi_loop":         len(rep.MultiLoop),
		"tail_rate":          len(rep.TailRate),
		"retranscribe_queue": len(rep.RetranscribeQueue),
	}
	if len(lostText) > 0 {
		sweepMetrics[lostTextMetric] = lostText
	}
	result := scheduler.StageResult{
		QAClean:            rep.Clean(),
		RetranscribeNeeded: retranscribe,
		Metrics:            metrics(sweepMetrics),
		RateSample:         rateSample(1, sweepSeconds),
	}
	if err := scheduler.WriteSentinel(book.WorkDir, string(state.QASweep), result); err != nil {
		return scheduler.StageResult{}, err
	}
	return result, nil
}

// lostTextMetric is the qa_sweep metric naming the chapters the run goes on without
// all of their text: no transcript and no complete raw, or a transcript sanitizing
// derived from an incomplete raw. The last sweep's is the run's (LostTextWarning).
const lostTextMetric = "lost_text"

// lostTextWarning is the warning a job's result carries for chapters whose full
// transcript was unavailable, "" for none.
func lostTextWarning(chapters []int) string {
	if len(chapters) == 0 {
		return ""
	}
	return "The full transcript was unavailable for " + namedChapters(chapters) + "."
}

// LostTextWarning is the warning for the chapters a qa_sweep run's metrics name
// (store.StageRun.Metrics), "" for none: a whole run finishes with it on its result.
func LostTextWarning(sweepMetrics json.RawMessage) string {
	var m struct {
		Lost []int `json:"lost_text"`
	}
	if json.Unmarshal(sweepMetrics, &m) != nil {
		return ""
	}
	return lostTextWarning(m.Lost)
}

// flacLength is the length of a chapter's FLAC by ffprobe, 0 when it can't be had. A
// stop meanwhile is an error, never a FLAC that can't be measured: the stage would go on
// by the transcripts' lengths, and its sentinel keep it from measuring on the resume.
func (e *Executor) flacLength(ctx context.Context, workDir string, chapter int) (float64, error) {
	flac := filepath.Join(workDir, audio.ChaptersDir, audio.ChapterFileName(chapter))
	if !fsutil.IsFile(flac) {
		return 0, nil
	}
	_, ffprobe := e.ensureTools()
	return audio.ProbeLength(ctx, ffprobe, flac)
}

// accountScratch re-walks the work dir once and records its on-disk size, so the
// book list and the /system gauge serve scratch_bytes from the DB without walking
// on every read. It uses a non-cancellable context: the stage completed
// successfully, so a shutdown/cancel racing this final gauge write must not drop it
// and leave the column stale (the accounting is the last durable step). A nil db
// (tests) is a no-op.
func (e *Executor) accountScratch(ctx context.Context, book store.Book) {
	if e.db == nil {
		return
	}
	if n, derr := scratch.DirSize(book.WorkDir); derr == nil {
		_ = e.db.UpdateScratchBytes(context.WithoutCancel(ctx), book.ID, n)
	}
}

// rawComplete reports whether a raw transcript file exists and parses as a
// structurally complete transcript (either recognized format), the resume/skip
// test ported from audio_extract.py's transcript_is_complete.
func rawComplete(path string) bool {
	data, err := os.ReadFile(path) //nolint:gosec // path derives from the book's work dir
	if err != nil {
		return false
	}
	return transcript.Complete(data)
}

// rawIsEmpty reports whether a raw transcript normalizes to zero segments - an empty
// transcription that still passes the structural Complete check. A normalize error
// is NOT treated as empty (it is a different, non-empty failure); the caller only
// uses this to trigger the empty-retry path.
func rawIsEmpty(raw []byte) bool {
	tr, err := transcript.Normalize(raw, transcript.Meta{})
	return err == nil && len(tr.Segments) == 0
}

// hexSHA256 returns the hex-encoded sha256 over the concatenation of parts (one digest
// over all of them, in order). A nil part contributes nothing, so a missing optional
// input hashes as empty. It is the fingerprint primitive for manifestFingerprint.
func hexSHA256(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// manifestFingerprint returns the hex sha256 of the book's manifest.json bytes. The
// manifest is written canonically by audio.WriteManifest, so the digest is stable
// across reads and changes exactly when the inspected source/chapter layout changes.
func manifestFingerprint(workDir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(workDir, audio.ManifestName)) //nolint:gosec // path derives from the book's work dir
	if err != nil {
		return "", err
	}
	return hexSHA256(raw), nil
}

// writeASRProvenance records the backend/model/language (plus fingerprint + empty
// chapters) for the sanitize stage and the resume guard.
func writeASRProvenance(workDir string, p asrProvenance) error {
	out, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(workDir, asrInfoName), append(out, '\n'), 0o644)
}

// decodedModel names the model that decoded the transcripts: the one every
// recorded segment shares, "mixed" when they differ, else the configured model.
func (p asrProvenance) decodedModel() string {
	segs := p.Segments
	if len(segs) == 0 {
		segs = p.Windows
	}
	model := ""
	for _, seg := range segs {
		switch {
		case seg.Model == "" || seg.Model == model:
		case model == "":
			model = seg.Model
		default:
			return "mixed"
		}
	}
	if model == "" {
		return p.Model
	}
	return model
}

// readASRProvenance loads the asr.json provenance, returning a zero value (blank
// provenance) when it is absent - sanitize still produces valid transcripts, just
// without the backend/model stamp.
func readASRProvenance(workDir string) asrProvenance {
	var p asrProvenance
	raw, err := os.ReadFile(filepath.Join(workDir, asrInfoName)) //nolint:gosec // path derives from the book's work dir
	if err != nil {
		return p
	}
	_ = json.Unmarshal(raw, &p)
	return p
}

// asrUnavailableDetail returns a human reason an ASR backend is unavailable.
func asrUnavailableDetail(cap asr.Capability) string {
	if cap.Detail != "" {
		return cap.Detail
	}
	return "no backend configured"
}

// metrics marshals a stage's metrics map, tolerating a marshal failure (metrics
// are advisory - a failure here must not fail the stage).
func metrics(m map[string]any) json.RawMessage {
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return b
}

// rateSample builds the StageResult.RateSample a stage reports for the scheduler's EWMA
// rate: units of work processed THIS run and the productive seconds spent on them. It
// returns nil (no observation) for a non-positive units/seconds, so a resumed run that
// did nothing new, or a stage that measured no productive time, updates no rate.
func rateSample(units int, seconds float64) *scheduler.RateSample {
	if units <= 0 || seconds <= 0 {
		return nil
	}
	return &scheduler.RateSample{Units: units, Seconds: seconds}
}
