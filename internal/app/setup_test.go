package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/accounts"
	"github.com/kodestar/audiosilo-bridge/internal/agentbox"
	"github.com/kodestar/audiosilo-bridge/internal/api"
	"github.com/kodestar/audiosilo-bridge/internal/contrib"
	"github.com/kodestar/audiosilo-bridge/internal/events"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/setup"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

// setupServer answers the heartbeat as a server of one of three kinds: "old"
// (no accepts, and its decoder refuses the setup field it doesn't know), "new"
// (accepts setup), "refusing" (lists setup, then refuses a beat carrying it).
// internet adds internet_reachable to accepts; refuseInternet refuses a beat
// carrying it (a downgrade). failAt answers the beat at an index (counting
// from 0) with that status instead (a passing fault).
type setupServer struct {
	kind           string
	claimPriority  bool
	internet       bool
	refuseInternet bool
	// narration lists readalong_narration in accepts; refuseNarration answers
	// a beat carrying it 400 (a server that lists it but can't read it).
	narration, refuseNarration bool
	// flags lists "flags" in accepts; refuseFlags answers a beat carrying the
	// list 400.
	flags, refuseFlags bool
	failAt             map[int]int
	// transcripts are the PUT /bridge/transcripts bodies taken; failTranscripts
	// answers that many first ones transcriptsStatus (0: 503), and
	// transcriptTries counts every PUT.
	transcripts       []string
	failTranscripts   int
	transcriptsStatus int
	transcriptTries   int
	// libraries are the heartbeat reply's (none when nil).
	libraries []link.Library
	mu        sync.Mutex
	beats     []map[string]json.RawMessage
	codes     []int
}

func (f *setupServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v1/bridge/pair" {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"token":"tok","server_id":"srv-1","server_name":"Home"}`)
		return
	}
	if r.Method == http.MethodPut && r.URL.Path == "/api/v1/bridge/transcripts" {
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.transcriptTries++
		if f.failTranscripts > 0 {
			f.failTranscripts--
			w.WriteHeader(cmp.Or(f.transcriptsStatus, http.StatusServiceUnavailable))
			return
		}
		f.transcripts = append(f.transcripts, string(raw))
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.URL.Path != "/api/v1/bridge/status" {
		http.NotFound(w, r)
		return
	}
	var body map[string]json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&body)
	_, hasSetup := body["setup"]
	code := http.StatusOK
	if hasSetup && f.kind != "new" || body["internet_reachable"] != nil && f.refuseInternet ||
		body["readalong_narration"] != nil && f.refuseNarration || body["flags"] != nil && f.refuseFlags {
		code = http.StatusBadRequest
	}
	f.mu.Lock()
	if c, ok := f.failAt[len(f.beats)]; ok {
		code = c
	}
	f.beats = append(f.beats, body)
	f.codes = append(f.codes, code)
	claimPriority, libraries := f.claimPriority, f.libraries
	f.mu.Unlock()
	if code != http.StatusOK {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error":"invalid status body"}`)
		return
	}
	reply := link.StatusReply{ServerTime: "now", Libraries: []link.Library{}}
	if libraries != nil {
		reply.Libraries = libraries
	}
	if f.kind != "old" {
		reply.Accepts = []string{link.AcceptSetup}
	}
	if f.internet {
		reply.Accepts = append(reply.Accepts, link.AcceptInternetReachable)
	}
	if claimPriority {
		reply.Accepts = append(reply.Accepts, link.AcceptClaimMinPriority)
	}
	if f.narration {
		reply.Accepts = append(reply.Accepts, link.AcceptReadalongNarration)
	}
	if f.flags {
		reply.Accepts = append(reply.Accepts, link.AcceptFlags)
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// sent reports, per beat, whether it carried setup, and the statuses answered.
func (f *setupServer) sent() (withSetup []bool, codes []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.beats {
		_, ok := b["setup"]
		withSetup = append(withSetup, ok)
	}
	return withSetup, append([]int(nil), f.codes...)
}

// internetSent reports each beat's internet_reachable as sent ("" for none).
func (f *setupServer) internetSent() (got []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.beats {
		got = append(got, string(b["internet_reachable"]))
	}
	return got
}

func pairedBridge(t *testing.T, f *setupServer) (*Bridge, context.Context) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	b, _, err := New(ctx, Options{DataDir: t.TempDir(), Version: "0.1.0", Listen: "127.0.0.1:0",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.db.Close() })
	if err := b.Pair(ctx, srv.URL, "CODE"); err != nil {
		t.Fatal(err)
	}
	drainKick(b)
	return b, ctx
}

func drainKick(b *Bridge) bool {
	select {
	case <-b.kick:
		return true
	default:
		return false
	}
}

// D1: the checklist goes only to a server whose reply accepts it, the beat
// right after that reply is kicked, and an old server never sees the field.
func TestHeartbeatSendsSetupOnlyWhenAccepted(t *testing.T) {
	f := &setupServer{kind: "new"}
	b, ctx := pairedBridge(t, f)
	b.beat(ctx)
	if !drainKick(b) {
		t.Fatal("the first reply accepting setup didn't kick a beat")
	}
	b.beat(ctx)
	b.beat(ctx)
	if drainKick(b) {
		t.Fatal("a beat that already carried setup kicked again")
	}
	with, codes := f.sent()
	if len(with) != 3 || with[0] || !with[1] || !with[2] || codes[1] != http.StatusOK {
		t.Fatalf("setup sent = %v (%v), want [false true true]", with, codes)
	}
	var s link.Setup
	f.mu.Lock()
	err := json.Unmarshal(f.beats[1]["setup"], &s)
	f.mu.Unlock()
	if err != nil || len(s.Items) != 7 || s.Items[0].ID != setup.ItemPaired || !s.Items[0].Done {
		t.Fatalf("setup = %+v (%v)", s, err)
	}

	// A new pairing starts over: nothing is sent until the server says again.
	b.linkChanged()
	drainKick(b)
	b.beat(ctx)
	if with, _ := f.sent(); with[3] {
		t.Fatal("the first beat after a re-pair carried setup")
	}
}

func TestHeartbeatOldServerNeverGetsSetup(t *testing.T) {
	f := &setupServer{kind: "old"}
	b, ctx := pairedBridge(t, f)
	for range 3 {
		b.beat(ctx)
	}
	with, codes := f.sent()
	for i := range with {
		if with[i] || codes[i] != http.StatusOK {
			t.Fatalf("beat %d: setup %v, code %d", i, with[i], codes[i])
		}
	}
	if drainKick(b) {
		t.Fatal("an old server's reply kicked a beat")
	}
}

// A 400 on a beat carrying setup sends it again without at once, and the block
// stays off (the server's accepts ignored) rather than doubling every beat.
func TestHeartbeatRefusedSetupIsDropped(t *testing.T) {
	f := &setupServer{kind: "refusing"}
	b, ctx := pairedBridge(t, f)
	b.beat(ctx) // accepts listed
	drainKick(b)
	b.beat(ctx) // with setup: 400, then again without
	b.beat(ctx) // without
	with, codes := f.sent()
	want := []bool{false, true, false, false}
	if len(with) != len(want) {
		t.Fatalf("beats = %v, want %v", with, want)
	}
	for i := range want {
		if with[i] != want[i] {
			t.Fatalf("setup sent = %v, want %v (codes %v)", with, want, codes)
		}
	}
	if codes[1] != http.StatusBadRequest || codes[2] != http.StatusOK {
		t.Fatalf("codes = %v", codes)
	}
	b.mu.Lock()
	beatErr := b.beatErr
	b.mu.Unlock()
	if beatErr != "" {
		t.Fatalf("the resent beat went through, yet beatErr = %q", beatErr)
	}
}

// Saving the monthly budget on the page marks it reviewed (the checklist's
// budget item), even unchanged; one the environment sets is locked and counts
// as reviewed already.
func TestSaveBudgetMarksItReviewed(t *testing.T) {
	ctx := context.Background()
	b, _, err := New(ctx, Options{DataDir: t.TempDir(), Version: "0.1.0", Listen: "127.0.0.1:0",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.db.Close() }()
	s := b.Settings()
	if s.BudgetReviewed || s.MonthlyBudgetUSD == nil || *s.MonthlyBudgetUSD != 100 {
		t.Fatalf("settings = %+v", s)
	}
	if b.Status().SetupComplete {
		t.Fatal("an unpaired, unreviewed Bridge is set up")
	}
	s.MonthlyBudgetUSD = nil // a save without it keeps it, unreviewed
	if err := b.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if b.Settings().BudgetReviewed {
		t.Fatal("a save without the budget reviewed it")
	}
	same := 100.0
	s.MonthlyBudgetUSD = &same
	if err := b.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got := b.Settings(); !got.BudgetReviewed || *got.MonthlyBudgetUSD != 100 {
		t.Fatalf("after saving = %+v", got)
	}
	for _, it := range b.Status().Setup.Items {
		if it.ID == setup.ItemBudget && !it.Done {
			t.Fatalf("budget item = %+v", it)
		}
	}
	bad := -1.0
	s.MonthlyBudgetUSD = &bad
	if err := b.SaveSettings(ctx, s); err == nil {
		t.Fatal("a negative budget saved")
	}

	t.Setenv("AUDIOSILO_BRIDGE_AGENT_MONTHLY_BUDGET_USD", "25")
	b2, _, err := New(ctx, Options{DataDir: t.TempDir(), Version: "0.1.0", Listen: "127.0.0.1:0",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b2.db.Close() }()
	s2 := b2.Settings()
	if !s2.BudgetReviewed || *s2.MonthlyBudgetUSD != 25 {
		t.Fatalf("env settings = %+v", s2)
	}
	other := 30.0
	s2.MonthlyBudgetUSD = &other
	if err := b2.SaveSettings(ctx, s2); err == nil || !strings.Contains(err.Error(), "AGENT_MONTHLY_BUDGET_USD") {
		t.Fatalf("a locked budget = %v", err)
	}
}

// A budget changed on the page wakes the describe jobs parked on the budget (they
// wait in their own loop, not as engine books); a save that keeps it doesn't. A
// changed agent credential wakes the ones parked on a refused or missing one,
// and a GitHub sign-in a generate job's owed share parked waiting for one.
func TestBudgetAndCredentialChangesWakeParkedDescribeJobs(t *testing.T) {
	ctx := context.Background()
	b := newTestBridge(t)
	var mu sync.Mutex
	var woke []state.ParkCode
	b.wakeParked = func(code state.ParkCode) int {
		mu.Lock()
		defer mu.Unlock()
		woke = append(woke, code)
		return 0
	}
	got := func() []state.ParkCode {
		mu.Lock()
		defer mu.Unlock()
		out := woke
		woke = nil
		return out
	}
	s := b.Settings()
	same := *s.MonthlyBudgetUSD
	s.MonthlyBudgetUSD = &same
	if err := b.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if w := got(); len(w) != 0 {
		t.Fatalf("an unchanged budget woke %v", w)
	}
	raised := same + 50
	s.MonthlyBudgetUSD = &raised
	if err := b.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if w := got(); !slices.Equal(w, []state.ParkCode{state.ParkBudgetExceeded}) {
		t.Fatalf("a raised budget woke %v", w)
	}
	b.agentCredentialChanged()
	if w := got(); !slices.Equal(w, []state.ParkCode{state.ParkAgentCredentialRefused, state.ParkAgentUnavailable}) {
		t.Fatalf("a changed credential woke %v", w)
	}
	// A GitHub sign-in wakes a generate job's owed share waiting for one.
	b.githubChanged()
	if w := got(); !slices.Equal(w, []state.ParkCode{state.ParkContribUnavailable}) {
		t.Fatalf("a GitHub sign-in woke %v", w)
	}
}

// The Accounts tab's agent credential: sealed, reported by kind only, handed
// to the agent box, and a malformed one refused without its value.
func TestAgentCredentialOnTheAccountsTab(t *testing.T) {
	ctx := context.Background()
	b, _, err := New(ctx, Options{DataDir: t.TempDir(), Version: "0.1.0", Listen: "127.0.0.1:0",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.db.Close() }()
	err = b.SetAgentCredential(ctx, "claude_oauth_token", "sk-ant oat-secret", "")
	if err == nil || strings.Contains(err.Error(), "secret") || !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("a value with a space = %v", err)
	}
	if err := b.SetAgentCredential(ctx, "nope", "x", ""); !errors.Is(err, api.ErrInvalid) {
		t.Fatalf("an unknown kind = %v", err)
	}
	if err := b.SetAgentCredential(ctx, "claude_oauth_token", " sk-ant-oat01-secret\n", ""); err != nil {
		t.Fatal(err)
	}
	acc := b.Accounts(ctx)
	raw, _ := json.Marshal(acc)
	if !acc.Agent.Set["claude_oauth_token"] || acc.Agent.SetAt == "" || acc.Agent.SetAtByKind["claude_oauth_token"] == "" ||
		len(acc.Agent.SetAtByKind) != 1 || strings.Contains(string(raw), "secret") {
		t.Fatalf("accounts = %s", raw)
	}
	if kind, value, _, ok := b.agentCredential("claude", ""); !ok || kind != "oauth_token" || value != "sk-ant-oat01-secret" {
		t.Fatalf("hand-off = %q %v", kind, ok)
	}
	if _, _, _, ok := b.agentCredential("codex", ""); ok {
		t.Fatal("codex got claude's credential")
	}
	if err := b.DeleteAgentCredential(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := b.agentCredential("claude", ""); ok || b.Accounts(ctx).Agent.Set["claude_oauth_token"] {
		t.Fatal("the credential survived its removal")
	}
	// The default App client ID: the sign-in is available, and none is stored.
	if gh := b.Accounts(ctx).GitHub; !gh.Available || gh.SignedIn || gh.ManageURL == "" {
		t.Fatalf("github = %+v", gh)
	}
}

// A GitHub sign-in (any change githubChanged hears) resumes what waits for one:
// the only job parked contrib_unavailable is sidecars.generate's, whose engine
// book parks in the contributing stage, so the books parked with it are
// re-admitted once a token resolves, and the job carries on with its book
// (sidecars.contribute never parks: it fails asking for a sign-in, then a share
// again). Without a token they wait.
func TestGitHubSignInResumesContributionParks(t *testing.T) {
	ctx := context.Background()
	t.Setenv("PATH", t.TempDir()) // no `gh` to fall back to
	t.Setenv(contrib.GitHubTokenEnv, "")
	b := newTestBridge(t)
	sched := scheduler.New(b.db, events.NewHub(64), scheduler.NewStubExecutor(0, 0), 1, t.TempDir(), false)
	b.engine.cur.Store(&engine{sched: sched})
	park := func(name string, code state.ParkCode) int64 {
		bk, err := b.db.CreateBook(ctx, store.NewBook{SourcePath: "/books/" + name + ".m4b", WorkDir: t.TempDir(), Title: name})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.db.SetBookState(ctx, bk.ID, string(state.Contributing), string(state.StatusNeedsAttention), "parked",
			string(code)); err != nil {
			t.Fatal(err)
		}
		return bk.ID
	}
	contributing := park("contributing", state.ParkContribUnavailable)
	other := park("other", state.ParkCoreNeeded)
	status := func(id int64) string {
		bk, err := b.db.GetBook(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return bk.Status
	}

	// A sign-out, say: no token resolves (what githubChanged runs, waited for).
	if n := b.readmitContributions(ctx); n != 0 || status(contributing) != string(state.StatusNeedsAttention) {
		t.Fatalf("with no GitHub token %d books were re-admitted (status %q)", n, status(contributing))
	}

	t.Setenv(contrib.GitHubTokenEnv, "ghp_signed_in")
	b.githubChanged()
	waitFor(t, "the contribution park re-admitted", func() bool { return status(contributing) == "" })
	if s := status(other); s != string(state.StatusNeedsAttention) {
		t.Fatalf("another park was re-admitted (status %q)", s)
	}
}

// The re-admits a credential or budget change starts run in the Bridge's background tasks,
// which Run stops (bgTasks.stop: their context ends, and it waits for them) before
// the store closes (bridge#80): a change after the stop starts nothing, where a
// bare goroutine re-admitted the book with the store closing under it.
func TestCredentialReadmitsStopWithTheBridge(t *testing.T) {
	ctx := context.Background()
	t.Setenv("PATH", t.TempDir()) // no `gh` to fall back to
	t.Setenv(contrib.GitHubTokenEnv, "ghp_signed_in")
	b := newTestBridge(t)
	sched := scheduler.New(b.db, events.NewHub(64), scheduler.NewStubExecutor(0, 0), 1, t.TempDir(), false)
	b.engine.cur.Store(&engine{sched: sched})
	bk, err := b.db.CreateBook(ctx, store.NewBook{SourcePath: "/books/parked.m4b", WorkDir: t.TempDir(), Title: "parked"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.db.SetBookState(ctx, bk.ID, string(state.Contributing), string(state.StatusNeedsAttention), "parked",
		string(state.ParkContribUnavailable)); err != nil {
		t.Fatal(err)
	}
	overBudget, err := b.db.CreateBook(ctx, store.NewBook{SourcePath: "/books/budget.m4b", WorkDir: t.TempDir(), Title: "budget"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.db.SetBookState(ctx, overBudget.ID, string(state.Auditing), string(state.StatusNeedsAttention), "over budget",
		string(state.ParkBudgetExceeded)); err != nil {
		t.Fatal(err)
	}
	b.bg.stop()
	b.githubChanged()
	b.agentCredentialChanged()
	// A changed monthly budget re-admits among the same tasks.
	settings := b.Settings()
	raised := *settings.MonthlyBudgetUSD + 50
	settings.MonthlyBudgetUSD = &raised
	if err := b.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	for _, id := range []int64{bk.ID, overBudget.ID} {
		if got, err := b.db.GetBook(ctx, id); err != nil || got.Status != string(state.StatusNeedsAttention) {
			t.Fatalf("a re-admit of book %d ran after the Bridge stopped: status %q, %v", id, got.Status, err)
		}
	}
}

// bgTasks.stop ends the tasks' context and returns only once every task started
// has returned.
func TestBackgroundTasksStopWaitsForThem(t *testing.T) {
	t.Parallel()
	var tasks bgTasks
	tasks.init()
	started, ended := make(chan struct{}), make(chan struct{})
	tasks.run(func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		close(ended)
	})
	<-started
	tasks.stop()
	select {
	case <-ended:
	default:
		t.Fatal("stop returned before the task did")
	}
}

// A Run that can't listen still stops the background tasks before it closes the
// store they write to.
func TestRunStopsBackgroundTasksWhenItCannotListen(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	b, _, err := New(context.Background(), Options{DataDir: t.TempDir(), Version: "0.1.0", Listen: taken.Addr().String(),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	b.bg.run(func(ctx context.Context) { <-ctx.Done(); close(ended) })
	if err := b.Run(context.Background()); err == nil {
		t.Fatal("Run on a taken address returned no error")
	}
	select {
	case <-ended:
	default:
		t.Fatal("Run returned with a background task still running")
	}
}

// A GitHub sign-in that resolved while the engine was starting (githubChanged
// re-admits nothing without a running engine) still resumes the books parked
// waiting for one once the engine is up (bridge#25). Signed out, they wait
// (TestGitHubSignInResumesContributionParks).
func TestEngineStartResumesContributionParks(t *testing.T) {
	ctx := context.Background()
	t.Setenv("PATH", t.TempDir()) // no `gh` to fall back to
	t.Setenv(contrib.GitHubTokenEnv, "ghp_signed_in")
	b := newTestBridge(t)
	bk, err := b.db.CreateBook(ctx, store.NewBook{SourcePath: "/books/waiting.m4b", WorkDir: t.TempDir(), Title: "waiting"})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.db.SetBookState(ctx, bk.ID, string(state.Contributing), string(state.StatusNeedsAttention), "parked",
		string(state.ParkContribUnavailable)); err != nil {
		t.Fatal(err)
	}
	if n := b.readmitContributions(ctx); n != 0 {
		t.Fatalf("re-admitted %d with no engine", n)
	}
	sched := scheduler.New(b.db, events.NewHub(64), scheduler.NewStubExecutor(0, 0), 1, t.TempDir(), false)
	engineCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	t.Cleanup(func() { stop(); wg.Wait() })
	b.engineStarted(engineCtx, &engine{sched: sched}, wg.Go)
	waitFor(t, "the contribution park re-admitted at the engine's start", func() bool {
		got, err := b.db.GetBook(ctx, bk.ID)
		return err == nil && got.Status == ""
	})
}

func TestHeartbeatNegotiatesDispatchCapacity(t *testing.T) {
	f := &setupServer{kind: "new", claimPriority: true}
	b, ctx := pairedBridge(t, f)
	capacity := func(wantDownload, wantInteractive int) {
		t.Helper()
		caps := map[string]int{}
		for _, lane := range b.Status().Lanes {
			caps[lane.Name] = lane.Capacity
		}
		if caps["download"] != wantDownload || caps["interactive"] != wantInteractive || caps["light"] != 2 || caps["pipeline"] != 25 {
			t.Fatal("negotiated capacity", caps)
		}
	}
	capacity(2, 0)
	b.beat(ctx)
	capacity(1, 1)
	b.beat(ctx)
	capacity(1, 1)
	f.mu.Lock()
	f.claimPriority = false
	f.mu.Unlock()
	b.beat(ctx)
	capacity(2, 0)
}

func TestPairingChangesWithdrawClaimPriority(t *testing.T) {
	for _, change := range []string{"unpair", "refusal"} {
		t.Run(change, func(t *testing.T) {
			b, ctx := pairedBridge(t, &setupServer{kind: "new", claimPriority: true})
			b.beat(ctx)
			old := b.conn.Client()
			if !old.SupportsClaimMinPriority() {
				t.Fatal("heartbeat did not negotiate")
			}
			if change == "unpair" {
				if err := b.Unpair(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				b.conn.Refuse(ctx, old, "refused")
			}
			if old.SupportsClaimMinPriority() {
				t.Fatal("pairing change retained negotiation")
			}
			if change == "refusal" {
				// A heartbeat already in flight can finish on the old link before
				// re-pairing. Replacing it must withdraw that negotiation too.
				if _, err := old.Heartbeat(ctx, link.Status{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.Pair(ctx, old.BaseURL(), "CODE"); err != nil {
				t.Fatal(err)
			}
			current := b.conn.Client()
			if current == old || current.SupportsClaimMinPriority() || old.SupportsClaimMinPriority() {
				t.Fatal("re-pair inherited negotiation")
			}
			b.beat(ctx)
			if !current.SupportsClaimMinPriority() {
				t.Fatal("new pairing did not renegotiate")
			}
			b.conn.Refuse(ctx, old, "late refusal")
			if !current.SupportsClaimMinPriority() || b.conn.Client() != current {
				t.Fatal("old pairing withdrew current negotiation")
			}
		})
	}
}

// unrefreshedDevice is a GitHub sign-in whose refresh fails: Token answers
// accounts.ErrUnrefreshed.
type unrefreshedDevice struct{}

func (unrefreshedDevice) Token(context.Context) (string, error) {
	return "", fmt.Errorf("%w: GitHub couldn't be reached", accounts.ErrUnrefreshed)
}
func (unrefreshedDevice) Refused(context.Context, string) {}
func (unrefreshedDevice) OK(context.Context, string)      {}

// The checklist's GitHub input tells a sign-in whose refresh failed apart from
// none (bridge#25): it is still signed in, waiting for GitHub. A token that
// resolves (the environment's) wins over it, and with no sign-in at all there
// is no state (allowed: unrefreshed says so; denied: never for a working token
// or none).
func TestGitHubSetupUnrefreshed(t *testing.T) {
	ctx := context.Background()
	t.Setenv("PATH", t.TempDir()) // no `gh` to fall back to
	t.Setenv(contrib.GitHubTokenEnv, "")
	b := newTestBridge(t)
	if gh := b.githubSetup(ctx); gh.State != "" || gh.CanContribute {
		t.Fatalf("no sign-in: %+v", gh)
	}
	b.tokens = contrib.NewTokenSource(unrefreshedDevice{}, nil)
	if gh := b.githubSetup(ctx); gh.State != link.GitHubUnrefreshed || gh.CanContribute {
		t.Fatalf("unrefreshed: %+v", gh)
	}
	if s := b.setup(ctx); s.GitHubState != link.GitHubUnrefreshed {
		t.Fatalf("the heartbeat's block: %+v", s)
	}
	t.Setenv(contrib.GitHubTokenEnv, "ghp_env")
	if gh := b.githubSetup(ctx); gh.State != "" || !gh.CanContribute || gh.From != contrib.FromEnv {
		t.Fatalf("an environment token: %+v", gh)
	}
}

// The agent box's hand-off modes are the wire's agent_credential values, so
// the checklist passes them on as they are.
func TestHandoffModesAreTheWire(t *testing.T) {
	for box, wire := range map[string]string{agentbox.HandoffGroup: link.AgentCredentialGroup,
		agentbox.HandoffWorld: link.AgentCredentialWorld, agentbox.HandoffGroupRequired: link.AgentCredentialGroupRequired,
		agentbox.HandoffFailed: link.AgentCredentialFailed} {
		if box != wire {
			t.Errorf("agentbox %q != link %q", box, wire)
		}
	}
}

func TestHeartbeatInternetReachable(t *testing.T) {
	for _, tc := range []struct {
		name, kind     string
		accept, refuse bool
		want           []string
		kicks          []bool
		setup          []bool
	}{
		{"accepted", "new", true, false, []string{"", "", "true", "false", "true"}, []bool{true, true, true},
			[]bool{false, true, true, true, true}},
		{"older server", "new", false, false, []string{"", "", "", "", ""}, []bool{false, false, false},
			[]bool{false, true, true, true, true}},
		{"server with no accepts", "old", false, false, []string{"", "", "", "", ""}, []bool{false, false, false},
			[]bool{false, false, false, false, false}},
		// The beat refused with both goes again without setup (refused too),
		// then without internet_reachable (taken): only that field stays off,
		// and the setup block goes on every later beat.
		{"downgrade", "new", true, true, []string{"", "", "true", "true", "", "", ""}, []bool{true, false, false},
			[]bool{false, true, true, false, true, true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &setupServer{kind: tc.kind, internet: tc.accept, refuseInternet: tc.refuse}
			b, ctx := pairedBridge(t, f)
			b.internet.check = func(context.Context) bool { return false }
			// Dial evidence kicks a beat only while the server takes the field,
			// so a server that doesn't sees exactly the beats it saw before.
			var kicks []bool
			dial := func(connected bool) {
				drainKick(b)
				b.internetDial(connected)
				kicks = append(kicks, drainKick(b))
			}
			b.beat(ctx) // negotiate
			b.beat(ctx) // no outbound work
			dial(true)
			b.beat(ctx)
			dial(false)
			b.beat(ctx)
			dial(true)
			b.beat(ctx)
			if got := f.internetSent(); !slices.Equal(got, tc.want) {
				t.Fatalf("heartbeat connectivity = %v, want %v", got, tc.want)
			}
			if with, codes := f.sent(); !slices.Equal(with, tc.setup) {
				t.Fatalf("setup sent = %v (codes %v), want %v", with, codes, tc.setup)
			}
			if !slices.Equal(kicks, tc.kicks) {
				t.Fatalf("kicked beats = %v, want %v", kicks, tc.kicks)
			}
		})
	}
}

// A success between failed dials (a dead feed among working ones) clears
// pending before the kicked beat can check: the failures still kick one beat
// per heartbeat interval, not one each.
func TestConnectivityFailedDialsKickOncePerInterval(t *testing.T) {
	b := &Bridge{kick: make(chan struct{}, 1), acceptsInternet: true}
	b.internet.reachable = new(true)
	kicks := 0
	for range 3 {
		b.internetDial(false)
		if drainKick(b) {
			kicks++
		}
		b.internetDial(true)
	}
	if kicks != 1 {
		t.Fatalf("%d kicked beats, want 1", kicks)
	}
}

func TestConnectivityConfirmsFailuresAndChecksForRecovery(t *testing.T) {
	b := &Bridge{kick: make(chan struct{}, 1)}
	c := &b.internet
	probes := 0
	online := true
	c.check = func(context.Context) bool { probes++; return online }
	ctx := context.Background()
	if c.status(ctx) != nil || probes != 0 {
		t.Fatal("idle Bridge probed or reported connectivity")
	}
	b.internetDial(false)
	if got := c.status(ctx); got == nil || !*got || probes != 1 {
		t.Fatal("an isolated feed failure was treated as an outage")
	}
	online = false
	b.internetDial(false)
	if !*c.status(ctx) || probes != 1 {
		t.Fatal("a burst of failed dials probed twice")
	}
	c.lastCheck = time.Time{}
	if *c.status(ctx) || probes != 2 {
		t.Fatal("unreachable public services did not confirm the outage")
	}
	online = true
	c.lastCheck = time.Time{}
	if !*c.status(ctx) || probes != 3 {
		t.Fatal("recovery needed another feed poll")
	}
	b.internetDial(false)
	c.check = func(context.Context) bool { b.internetDial(true); return false }
	c.lastCheck = time.Time{}
	if !*c.status(ctx) {
		t.Fatal("a failed probe overwrote a concurrent public connection")
	}
}

func TestInternetCheckAddressesFollowTheMetadataSetting(t *testing.T) {
	for in, want := range map[string][]string{
		"https://meta.audiosilo.app":       {"meta.audiosilo.app:443", "archive.org:443"},
		"http://meta.example.org:8080/api": {"meta.example.org:8080", "archive.org:443"},
		"http://mirror.example.org":        {"mirror.example.org:80", "archive.org:443"},
		"":                                 {"archive.org:443"},
	} {
		if got := internetCheckAddresses(in); !slices.Equal(got, want) {
			t.Errorf("internetCheckAddresses(%q) = %v, want %v", in, got, want)
		}
	}
}

// bridge#170: a server that refuses the setup block but takes
// internet_reachable gets the connectivity report on every later beat, an
// outage's `false` too: each optional field is refused on its own.
func TestHeartbeatRefusedSetupKeepsInternetReachable(t *testing.T) {
	f := &setupServer{kind: "refusing", internet: true}
	b, ctx := pairedBridge(t, f)
	b.internet.check = func(context.Context) bool { return false }
	b.beat(ctx) // accepts listed
	drainKick(b)
	b.internetDial(true)
	drainKick(b)
	b.beat(ctx) // setup and true: 400, then taken without setup
	b.internetDial(false)
	drainKick(b)
	b.beat(ctx)
	with, codes := f.sent()
	internet := f.internetSent()
	if !slices.Equal(with, []bool{false, true, false, false}) || !slices.Equal(internet, []string{"", "true", "true", "false"}) ||
		!slices.Equal(codes, []int{200, 400, 200, 200}) {
		t.Fatalf("setup %v, internet %v, codes %v", with, internet, codes)
	}
	b.mu.Lock()
	setupAt, internetAt, accepts := b.setupRefusedAt, b.internetRefusedAt, b.acceptsInternet
	b.mu.Unlock()
	if setupAt.IsZero() || !internetAt.IsZero() || !accepts {
		t.Fatalf("setup refused at %v, internet refused at %v, accepts internet %t", setupAt, internetAt, accepts)
	}
}

// A server that refuses both fields (each refused alone) takes only the plain
// beat: both are held off for the hour, and the later beats go plain at once.
func TestHeartbeatRefusedBothFieldsHoldsBoth(t *testing.T) {
	f := &setupServer{kind: "refusing", internet: true, refuseInternet: true}
	b, ctx := pairedBridge(t, f)
	b.internet.check = func(context.Context) bool { return false }
	b.beat(ctx) // accepts listed
	drainKick(b)
	b.internetDial(true)
	drainKick(b)
	b.beat(ctx) // both: 400, without setup: 400, without internet_reachable: 400, plain: taken
	b.beat(ctx) // plain
	with, codes := f.sent()
	internet := f.internetSent()
	if !slices.Equal(with, []bool{false, true, false, true, false, false}) ||
		!slices.Equal(internet, []string{"", "true", "true", "", "", ""}) ||
		!slices.Equal(codes, []int{200, 400, 400, 400, 200, 200}) {
		t.Fatalf("setup %v, internet %v, codes %v", with, internet, codes)
	}
	b.mu.Lock()
	setupAt, internetAt, either, beatErr := b.setupRefusedAt, b.internetRefusedAt, b.acceptsSetup || b.acceptsInternet, b.beatErr
	b.mu.Unlock()
	if setupAt.IsZero() || internetAt.IsZero() || either || beatErr != "" || drainKick(b) {
		t.Fatalf("setup refused at %v, internet refused at %v, either accepted %t, beatErr %q", setupAt, internetAt, either, beatErr)
	}
}

// A passing fault while a refused beat goes again without one field says
// nothing about the fields: neither is turned off, and the next beat sends
// both again.
func TestHeartbeatRefusalThenAFaultTurnsNothingOff(t *testing.T) {
	f := &setupServer{kind: "refusing", internet: true, failAt: map[int]int{2: http.StatusInternalServerError}}
	b, ctx := pairedBridge(t, f)
	b.internet.check = func(context.Context) bool { return false }
	b.beat(ctx) // accepts listed
	drainKick(b)
	b.internetDial(true)
	drainKick(b)
	b.beat(ctx) // setup and true: 400, then without setup: 500
	with, codes := f.sent()
	if !slices.Equal(with, []bool{false, true, false}) || !slices.Equal(codes, []int{200, 400, 500}) {
		t.Fatalf("setup %v, codes %v", with, codes)
	}
	b.mu.Lock()
	setupAt, internetAt, accepts, beatErr := b.setupRefusedAt, b.internetRefusedAt, b.acceptsSetup && b.acceptsInternet, b.beatErr
	b.mu.Unlock()
	if !setupAt.IsZero() || !internetAt.IsZero() || !accepts || beatErr == "" {
		t.Fatalf("setup refused at %v, internet refused at %v, both accepted %t, beatErr %q", setupAt, internetAt, accepts, beatErr)
	}
}

// A 400 about neither field (a bad core field: the plain beat is refused too)
// names neither: none is held off for the hour. The next beats go plain, one
// request each, and the first reply that goes through turns both on again.
func TestHeartbeatRefusedForACoreFieldHoldsNothingOff(t *testing.T) {
	bad := http.StatusBadRequest
	f := &setupServer{kind: "new", internet: true, failAt: map[int]int{1: bad, 2: bad, 3: bad, 4: bad, 5: bad}}
	b, ctx := pairedBridge(t, f)
	b.internet.check = func(context.Context) bool { return false }
	b.beat(ctx) // accepts listed
	drainKick(b)
	b.internetDial(true)
	drainKick(b)
	b.beat(ctx) // setup and true: 400, then without each, then plain: 400
	b.beat(ctx) // plain: 400
	b.mu.Lock()
	setupAt, internetAt, either := b.setupRefusedAt, b.internetRefusedAt, b.acceptsSetup || b.acceptsInternet
	b.mu.Unlock()
	if !setupAt.IsZero() || !internetAt.IsZero() || either || drainKick(b) {
		t.Fatalf("setup refused at %v, internet refused at %v, either accepted %t", setupAt, internetAt, either)
	}
	b.beat(ctx) // the core field mended: plain, taken, both accepted again
	if !drainKick(b) {
		t.Fatal("the reply accepting the fields again didn't kick a beat")
	}
	b.beat(ctx)
	with, codes := f.sent()
	internet := f.internetSent()
	if !slices.Equal(with, []bool{false, true, false, true, false, false, false, true}) ||
		!slices.Equal(internet, []string{"", "true", "true", "", "", "", "", "true"}) ||
		!slices.Equal(codes, []int{200, 400, 400, 400, 400, 400, 200, 200}) {
		t.Fatalf("setup %v, internet %v, codes %v", with, internet, codes)
	}
}

// Each refused field's hour runs on its own timer: setup's ending turns it on
// again while internet_reachable, refused later, stays off.
func TestHeartbeatRefusalHoursEndApart(t *testing.T) {
	f := &setupServer{kind: "new", internet: true}
	b, ctx := pairedBridge(t, f)
	b.mu.Lock()
	b.setupRefusedAt = time.Now().Add(-statusRetryAfter - time.Minute)
	b.internetRefusedAt = time.Now().Add(-time.Minute)
	b.mu.Unlock()
	b.beat(ctx)
	b.mu.Lock()
	setupOn, internetOn := b.acceptsSetup, b.acceptsInternet
	b.mu.Unlock()
	if !setupOn || internetOn {
		t.Fatalf("accepts setup %t, internet_reachable %t, want only setup", setupOn, internetOn)
	}
}

// narrationSent reports, per beat, whether it said readalong_narration.
func (f *setupServer) narrationSent() (got []bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.beats {
		got = append(got, string(b["readalong_narration"]) == "true")
	}
	return got
}

// Phase 3d: readalong_narration goes only to a server whose reply accepts it
// (an older one refuses a field it doesn't know), and one that refuses it
// anyway holds it off for the hour while setup still goes.
func TestHeartbeatReadalongNarration(t *testing.T) {
	t.Run("an older server never hears it", func(t *testing.T) {
		f := &setupServer{kind: "new"}
		b, ctx := pairedBridge(t, f)
		b.beat(ctx)
		b.beat(ctx)
		if got := f.narrationSent(); slices.Contains(got, true) {
			t.Fatalf("readalong_narration sent %v", got)
		}
	})
	t.Run("sent once accepted", func(t *testing.T) {
		f := &setupServer{kind: "new", narration: true}
		b, ctx := pairedBridge(t, f)
		b.beat(ctx) // accepts listed: the kick sends it at once
		if !drainKick(b) {
			t.Fatal("no kick for the newly accepted field")
		}
		b.beat(ctx)
		if got := f.narrationSent(); !slices.Equal(got, []bool{false, true}) {
			t.Fatalf("readalong_narration sent %v", got)
		}
	})
	t.Run("refused alone", func(t *testing.T) {
		f := &setupServer{kind: "new", narration: true, refuseNarration: true}
		b, ctx := pairedBridge(t, f)
		b.beat(ctx)
		drainKick(b)
		b.beat(ctx) // setup and narration: 400; without setup: 400; without narration: taken
		b.beat(ctx)
		with, codes := f.sent()
		if got := f.narrationSent(); !slices.Equal(got, []bool{false, true, true, false, false}) ||
			!slices.Equal(with, []bool{false, true, false, true, true}) || !slices.Equal(codes, []int{200, 400, 400, 200, 200}) {
			t.Fatalf("narration %v, setup %v, codes %v", got, with, codes)
		}
		b.mu.Lock()
		narrationAt, setupAt, accepts := b.narrationRefusedAt, b.setupRefusedAt, b.acceptsNarration
		b.mu.Unlock()
		if narrationAt.IsZero() || !setupAt.IsZero() || accepts {
			t.Fatalf("narration refused at %v, setup refused at %v, accepts narration %t", narrationAt, setupAt, accepts)
		}
	})
}

// flagsSent reports each beat's flags list as sent ("" for none).
func (f *setupServer) flagsSent() (got []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.beats {
		got = append(got, string(b["flags"]))
	}
	return got
}

// 21c: the flags list (carryover_community) goes only to a server whose reply
// accepts it, only while the metadata client is on, and one refused is held off
// for the hour on its own while the setup block still goes.
func TestHeartbeatFlags(t *testing.T) {
	const carry = `["carryover_community"]`
	t.Run("an older server never hears it", func(t *testing.T) {
		f := &setupServer{kind: "new"}
		b, ctx := pairedBridge(t, f)
		b.beat(ctx)
		b.beat(ctx)
		if got := f.flagsSent(); !slices.Equal(got, []string{"", ""}) {
			t.Fatalf("flags sent %v", got)
		}
	})
	t.Run("sent once accepted", func(t *testing.T) {
		f := &setupServer{kind: "new", flags: true}
		b, ctx := pairedBridge(t, f)
		b.beat(ctx) // accepts listed: the kick sends it at once
		if !drainKick(b) {
			t.Fatal("no kick for the newly accepted flags")
		}
		b.beat(ctx)
		if got := f.flagsSent(); !slices.Equal(got, []string{"", carry}) {
			t.Fatalf("flags sent %v", got)
		}
		// A new pairing starts over.
		b.linkChanged()
		drainKick(b)
		b.beat(ctx)
		if got := f.flagsSent(); got[2] != "" {
			t.Fatalf("the first beat after a re-pair sent %s", got[2])
		}
	})
	t.Run("metadata off: no flag", func(t *testing.T) {
		f := &setupServer{kind: "new", flags: true}
		b, ctx := pairedBridge(t, f)
		cfg := b.config()
		cfg.Metadata.BaseURL = ""
		b.cfg.Store(&cfg)
		b.beat(ctx)
		b.beat(ctx)
		if got := f.flagsSent(); !slices.Equal(got, []string{"", ""}) {
			t.Fatalf("flags sent %v with the metadata client off", got)
		}
	})
	t.Run("refused alone", func(t *testing.T) {
		f := &setupServer{kind: "new", flags: true, refuseFlags: true}
		b, ctx := pairedBridge(t, f)
		b.beat(ctx)
		drainKick(b)
		b.beat(ctx) // setup and flags: 400; without setup: 400; without flags: taken
		b.beat(ctx)
		with, codes := f.sent()
		if got := f.flagsSent(); !slices.Equal(got, []string{"", carry, carry, "", ""}) ||
			!slices.Equal(with, []bool{false, true, false, true, true}) || !slices.Equal(codes, []int{200, 400, 400, 200, 200}) {
			t.Fatalf("flags %v, setup %v, codes %v", got, with, codes)
		}
		b.mu.Lock()
		flagsAt, setupAt, accepts := b.flagsRefusedAt, b.setupRefusedAt, b.acceptsFlags
		b.mu.Unlock()
		if flagsAt.IsZero() || !setupAt.IsZero() || accepts {
			t.Fatalf("flags refused at %v, setup refused at %v, accepts flags %t", flagsAt, setupAt, accepts)
		}
	})
}

// Phase 3d: the kept transcripts go to a server once it accepts
// readalong_narration (the beat that first hears it), and again after a change;
// never to one that doesn't. Only the books of the libraries the link names go,
// and only the paired server's: a book of an earlier pairing's library 9 never
// does, nor one an earlier server's job ran in a library whose id matches (3),
// nor one whose mapping names no server (before migration 0023).
func TestReportTranscripts(t *testing.T) {
	seed := func(t *testing.T, b *Bridge) {
		t.Helper()
		ctx := context.Background()
		for i, s := range []struct {
			lib            int64
			server, folder string
		}{{3, "srv-1", "A"}, {9, "srv-1", "A"}, {3, "srv-old", "Old"}, {3, "", "Older"}} {
			bk, err := b.db.CreateBook(ctx, store.NewBook{SourcePath: fmt.Sprintf("/lib/%d/%s/Book", s.lib, s.folder),
				WorkDir: fmt.Sprintf("/w/%d", i), Title: "Book", State: "done"})
			if err != nil {
				t.Fatal(err)
			}
			id := int64(7 + i)
			g := store.GenerateBook{ServerJobID: id, BookID: &bk.ID, LibraryID: s.lib, RelPath: s.folder + "/Book", ServerID: s.server}
			if err := b.db.PutGenerateBook(ctx, g); err != nil {
				t.Fatal(err)
			}
			if err := b.db.EndGenerateBook(ctx, store.StopGuard{JobID: id, Attempt: 1}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	libs := []link.Library{{ID: 3, Name: "Books", Root: "/books", Kind: "books"}}
	sent := func(f *setupServer) []string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.transcripts)
	}
	t.Run("accepted", func(t *testing.T) {
		f := &setupServer{kind: "new", narration: true, libraries: libs}
		b, ctx := pairedBridge(t, f)
		b.transcriptsWait = time.Millisecond
		seed(t, b)
		b.beat(ctx)
		waitFor(t, "the held transcripts", func() bool { return len(sent(f)) == 1 })
		if got := sent(f)[0]; !strings.Contains(got, `"library_id":3,"path":"A/Book","until":"`) || strings.Contains(got, `"library_id":9`) ||
			strings.Contains(got, "Old") {
			t.Fatalf("sent %s", got)
		}
		b.reportTranscripts()
		waitFor(t, "the list again", func() bool { return len(sent(f)) == 2 })
		b.bg.stop()
	})
	t.Run("a changed library list sends it again", func(t *testing.T) {
		f := &setupServer{kind: "new", narration: true}
		b, ctx := pairedBridge(t, f)
		b.transcriptsWait = time.Millisecond
		seed(t, b)
		b.beat(ctx)
		waitFor(t, "the empty list", func() bool { return len(sent(f)) == 1 })
		if got := sent(f)[0]; got != `{"books":[]}`+"\n" && got != `{"books":[]}` {
			t.Fatalf("sent %q before library 3 was named", got)
		}
		drainKick(b)
		f.mu.Lock()
		f.libraries = libs
		f.mu.Unlock()
		b.beat(ctx)
		waitFor(t, "the list for the new libraries", func() bool { return len(sent(f)) == 2 })
		if got := sent(f)[1]; !strings.Contains(got, `"library_id":3`) {
			t.Fatalf("sent %s", got)
		}
		b.bg.stop()
	})
	t.Run("a failed send goes again at the next beat", func(t *testing.T) {
		f := &setupServer{kind: "new", narration: true, failTranscripts: 1, libraries: libs}
		b, ctx := pairedBridge(t, f)
		b.transcriptsWait = time.Millisecond
		seed(t, b)
		b.beat(ctx)
		waitFor(t, "the failed send", func() bool { return b.transcriptsFailed() })
		drainKick(b)
		b.beat(ctx)
		waitFor(t, "the list after the failure", func() bool { return len(sent(f)) == 1 })
		waitFor(t, "the failure cleared", func() bool { return !b.transcriptsFailed() })
		b.bg.stop()
	})
	t.Run("a proxy's 413 waits for the next change", func(t *testing.T) {
		f := &setupServer{kind: "new", narration: true, failTranscripts: 1, transcriptsStatus: http.StatusRequestEntityTooLarge,
			libraries: libs}
		b, ctx := pairedBridge(t, f)
		b.transcriptsWait = time.Millisecond
		seed(t, b)
		b.beat(ctx)
		tries := func() int {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.transcriptTries
		}
		waitFor(t, "the refused send", func() bool { return tries() == 1 })
		waitFor(t, "the send settled", func() bool {
			b.transcripts.mu.Lock()
			defer b.transcripts.mu.Unlock()
			return !b.transcripts.running
		})
		if b.transcriptsFailed() {
			t.Fatal("a 413 is tried again at every beat")
		}
		drainKick(b)
		b.beat(ctx)
		time.Sleep(50 * time.Millisecond)
		if n := tries(); n != 1 {
			t.Fatalf("the next beat sent the list again (%d tries)", n)
		}
		b.bg.stop()
	})
	t.Run("not accepted", func(t *testing.T) {
		f := &setupServer{kind: "new"}
		b, ctx := pairedBridge(t, f)
		b.transcriptsWait = time.Millisecond
		seed(t, b)
		b.beat(ctx)
		b.reportTranscripts()
		time.Sleep(50 * time.Millisecond)
		b.bg.stop()
		if got := sent(f); len(got) != 0 {
			t.Fatalf("an older server got %v", got)
		}
	})
}
