package agentbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/agent"
	"github.com/kodestar/audiosilo-bridge/internal/agentproto"
	"github.com/kodestar/audiosilo-bridge/internal/testwait"
)

// newTestRunner is a Runner over a fresh staging dir with a fresh runner.json
// and the timings shortened.
func newTestRunner(t *testing.T, backend string) (*Runner, string) {
	t.Helper()
	dir := t.TempDir()
	writeRunnerJSON(t, dir, agentproto.Runner{Protocol: 1, Version: "0.2.0", HeartbeatAt: time.Now(), Slots: 1,
		CLIs: map[string]agentproto.CLI{
			"claude": {Version: "2.1.300", Credential: "oauth_token"},
			"codex":  {Version: "0.162.1", Credential: "login"},
		}})
	// Parallel filesystem-heavy tests can delay a goroutine on one CPU. Keep
	// ordinary runs tolerant of that (Scaled: -race on a loaded machine delays
	// it more); timeout tests shorten their own limits.
	r := New(Options{Dir: dir, Backend: backend, ClaimTimeout: testwait.Scaled(5 * time.Second)})
	r.poll = 5 * time.Millisecond
	r.staleFor = testwait.Scaled(5 * time.Second)
	r.beatCheck = 5 * time.Millisecond
	r.beatEvery = 10 * time.Millisecond
	r.cancelFor = testwait.Scaled(2 * time.Second)
	r.takeFor = 20 * time.Millisecond
	// The test writes the runner's files, so it stands for the runner's uid,
	// and the Bridge is some other one (trust.go).
	r.uid = os.Geteuid() + 1
	return r, dir
}

func writeRunnerJSON(t *testing.T, dir string, rj agentproto.Runner) {
	t.Helper()
	b, err := json.Marshal(rj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, agentproto.RunnerFile), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// stagedDir is a pipeline staged dir: an input and a previous attempt's output.
func stagedDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "in.txt"), "input")
	mustWrite(t, filepath.Join(dir, "out", "prev.json"), "{}")
	return dir
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeRunner plays the agent container: it claims the first job that appears,
// runs fn on it (fn writes outputs and returns exit.json), then marks it done.
// skipDone leaves it claimed and unfinished (a dead runner); noClaim answers
// each job once with no claim of its own (fn makes any).
type fakeRunner struct {
	fn       func(job string) agentproto.Exit
	skipDone bool
	noClaim  bool
	claimed  atomic.Int32
}

// start returns an idempotent stop that joins the runner. Call it before reading
// values captured by fn or checking job cleanup: the done file does not establish
// a happens-before relationship between goroutines for the race detector.
func (f *fakeRunner) start(t *testing.T, dir string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	stop := func() { cancel(); <-stopped }
	t.Cleanup(stop)
	go func() {
		defer close(stopped)
		handled := make(map[string]bool)
		for ctx.Err() == nil {
			time.Sleep(2 * time.Millisecond)
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				job := filepath.Join(dir, e.Name())
				if handled[e.Name()] || !agentproto.ValidJobID(e.Name()) || !present(job, agentproto.RequestFile) {
					continue
				}
				if !f.noClaim && os.Mkdir(filepath.Join(job, agentproto.ClaimDir), 0o700) != nil {
					continue
				}
				// Run may remove claim before request.json while deleting the job.
				// Never run fn again and recreate files in that partially removed dir.
				handled[e.Name()] = true
				f.claimed.Add(1)
				exit := f.fn(job)
				if f.skipDone {
					continue
				}
				b, _ := json.Marshal(exit)
				_ = os.WriteFile(filepath.Join(job, agentproto.ExitFile), b, 0o644)
				_ = os.WriteFile(filepath.Join(job, agentproto.DoneTmpFile), nil, 0o644)
				_ = os.Rename(filepath.Join(job, agentproto.DoneTmpFile), filepath.Join(job, agentproto.DoneFile))
			}
		}
	}()
	return stop
}

func TestFakeRunnerDoesNotReclaimJobDuringRemoval(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jobs := make(chan string, 2)
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		jobs <- filepath.Base(job)
		return agentproto.Exit{}
	}}
	stop := fake.start(t, dir)
	waitJob := func(want string) {
		t.Helper()
		select {
		case got := <-jobs:
			if got != want {
				t.Fatalf("claimed job %s, want %s", got, want)
			}
		case <-time.After(testwait.Scaled(5 * time.Second)):
			t.Fatalf("runner did not claim job %s", want)
		}
	}
	first, second := "0000000000000000", "0000000000000001"
	mustWrite(t, filepath.Join(dir, first, agentproto.RequestFile), "{}")
	waitJob(first)
	// Force the deletion window: claim is gone while request.json still exists.
	if err := os.Remove(filepath.Join(dir, first, agentproto.ClaimDir)); err != nil {
		t.Fatal(err)
	}
	// ReadDir sorts these ids, so the fake must scan first again before second.
	mustWrite(t, filepath.Join(dir, second, agentproto.RequestFile), "{}")
	waitJob(second)
	stop()
	if got := fake.claimed.Load(); got != 2 {
		t.Fatalf("claimed %d jobs, want 2", got)
	}
}

func present(dir, name string) bool {
	_, err := os.Lstat(filepath.Join(dir, name))
	return err == nil
}

// beatFor touches the job's heartbeat for d, as a live runner does.
func beatFor(job string, d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		now := time.Now()
		hb := filepath.Join(job, agentproto.HeartbeatFile)
		if err := os.Chtimes(hb, now, now); err != nil {
			_ = os.WriteFile(hb, nil, 0o644)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const claudeOK = `{"type":"result","subtype":"success","is_error":false,"result":"done","num_turns":3,"total_cost_usd":0.25,"usage":{"input_tokens":100,"output_tokens":50,"cache_read_input_tokens":10}}`

func TestRunClaudeSuccess(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	staged := stagedDir(t)
	var seen agentproto.Request
	var prompt, input string
	var inputMode, outMode, prevMode os.FileMode
	var beats atomic.Int32
	beatSeen := make(chan struct{})
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		raw, _ := os.ReadFile(filepath.Join(job, agentproto.RequestFile))
		seen, _ = agentproto.DecodeRequest(raw)
		p, _ := os.ReadFile(filepath.Join(job, agentproto.PromptFile))
		prompt = string(p)
		in, _ := os.ReadFile(filepath.Join(job, "work", "in.txt"))
		input = string(in)
		if info, err := os.Stat(filepath.Join(job, "work", "in.txt")); err == nil {
			inputMode = info.Mode().Perm()
		}
		if info, err := os.Stat(filepath.Join(job, "work", "out")); err == nil {
			outMode = info.Mode().Perm()
		}
		if info, err := os.Stat(filepath.Join(job, "work", "out", "prev.json")); err == nil {
			prevMode = info.Mode().Perm()
		}
		// Keep the run alive until Run observes a heartbeat, even if another
		// parallel test occupies the only CPU longer than a fixed beat window.
		deadline := time.After(testwait.Scaled(5 * time.Second))
	beating:
		for {
			select {
			case <-beatSeen:
				break beating
			case <-deadline:
				t.Error("Run did not report a heartbeat while the runner beat")
				return agentproto.Exit{ExitCode: 1}
			default:
				beatFor(job, 5*time.Millisecond)
			}
		}
		_ = os.Remove(filepath.Join(job, "work", "out", "prev.json"))
		mustWrite(t, filepath.Join(job, "work", "out", "characters.json"), `{"a":1}`)
		mustWrite(t, filepath.Join(job, "work", "out", "sub", "b.json"), `{"b":2}`)
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
		return agentproto.Exit{ExitCode: 0, DurationMS: 60}
	}}
	stop := fake.start(t, dir)

	res, err := r.Run(context.Background(), agent.Request{Dir: staged, Prompt: "do it", Model: "opus", Effort: "high",
		Web: true, MaxTurns: 40, Timeout: 90*time.Second + time.Millisecond, Heartbeat: func(time.Duration) {
			if beats.Add(1) == 1 {
				close(beatSeen)
			}
		},
		Process: func(int, bool) { t.Error("Process called with a pid from another container") }})
	stop()
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "done" || res.Usage.Input != 100 || res.Usage.CostUSD != 0.25 || !res.Usage.CostReported || res.Usage.Model != "opus" {
		t.Fatalf("result = %+v", res)
	}
	want := agentproto.Request{Protocol: 1, CLI: "claude", Model: "opus", Effort: "high", Web: true, MaxTurns: 40, TimeoutSeconds: 91}
	if seen != want {
		t.Fatalf("request = %+v, want %+v", seen, want)
	}
	if prompt != "do it" || input != "input" {
		t.Fatalf("prompt %q input %q", prompt, input)
	}
	if inputMode != 0o444 || outMode != 0o777 || prevMode != 0o666 {
		t.Errorf("modes: input %v out %v prev %v", inputMode, outMode, prevMode)
	}
	if beats.Load() == 0 {
		t.Error("no heartbeat reached the request while the runner beat")
	}
	if b, _ := os.ReadFile(filepath.Join(staged, "out", "characters.json")); string(b) != `{"a":1}` {
		t.Errorf("characters.json = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(staged, "out", "sub", "b.json")); string(b) != `{"b":2}` {
		t.Errorf("sub/b.json = %q", b)
	}
	if present(filepath.Join(staged, "out"), "prev.json") {
		t.Error("a file the agent deleted came back")
	}
	assertNoJobDirs(t, dir)
}

func assertNoJobDirs(t *testing.T, dir string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if agentproto.ValidJobID(e.Name()) {
			t.Errorf("job dir %s left behind", e.Name())
		}
	}
}

func TestRunCodexUsesLastMessage(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDCodex)
	if r.EnforcesNoTools() || !r.SupportsWeb() || r.ID() != "codex" {
		t.Fatal("codex capabilities")
	}
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile),
			`{"type":"item.completed","item":{"type":"agent_message","text":"from stream"}}`+"\n"+
				`{"type":"turn.completed","usage":{"input_tokens":7,"cached_input_tokens":2,"output_tokens":3}}`+"\n")
		mustWrite(t, filepath.Join(job, agentproto.LastMessageFile), "from file\n")
		return agentproto.Exit{}
	}}
	stop := fake.start(t, dir)
	res, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
	stop()
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "from file" || res.Usage.Input != 7 || res.Usage.Turns != 1 {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunFailures(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		exit   agentproto.Exit
		stdout string
		stderr string
		check  func(error) bool
	}{
		"exit code": {exit: agentproto.Exit{ExitCode: 2}, stderr: "boom",
			check: func(err error) bool { return strings.Contains(err.Error(), "claude exited: exit status 2: boom") }},
		"timed out": {exit: agentproto.Exit{ExitCode: 143, TimedOut: true},
			check: func(err error) bool { return strings.Contains(err.Error(), "claude timed out after 1m0s") }},
		"rate limit": {exit: agentproto.Exit{ExitCode: 1}, stdout: `{"type":"result","is_error":true,"result":"rate limit reached|9999999999"}`,
			check: func(err error) bool { var rl *agent.RateLimitError; return errors.As(err, &rl) }},
		"401": {exit: agentproto.Exit{ExitCode: 1}, stdout: `{"type":"result","subtype":"success","is_error":true,"api_error_status":401,"result":"Invalid API key · Fix external API key"}`,
			check: func(err error) bool {
				var na *agent.NotAvailableError
				return errors.As(err, &na) && strings.Contains(err.Error(), "Invalid API key")
			}},
		"unavailable": {exit: agentproto.Exit{ExitCode: -1, Error: "claude has no credential in the agent container", Unavailable: true},
			check: func(err error) bool { var na *agent.NotAvailableError; return errors.As(err, &na) }},
		"refused": {exit: agentproto.Exit{ExitCode: -1, Error: "request cli \"x\" must be claude or codex"},
			check: func(err error) bool { return strings.Contains(err.Error(), "refused the job") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, dir := newTestRunner(t, agent.IDClaude)
			fake := &fakeRunner{fn: func(job string) agentproto.Exit {
				mustWrite(t, filepath.Join(job, agentproto.StdoutFile), tc.stdout)
				mustWrite(t, filepath.Join(job, agentproto.StderrFile), tc.stderr)
				return tc.exit
			}}
			stop := fake.start(t, dir)
			_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
			stop()
			if err == nil || !tc.check(err) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// The container's outputs are untrusted: a link (to a file or a dir outside) is
// never followed or copied, while the regular files beside it are harvested.
func TestHarvestSkipsLinks(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	secret := filepath.Join(t.TempDir(), "secret.key")
	mustWrite(t, secret, "the Bridge's secret")
	staged := stagedDir(t)
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		out := filepath.Join(job, "work", "out")
		mustWrite(t, filepath.Join(out, "ok.json"), "{}")
		_ = os.Symlink(secret, filepath.Join(out, "leak.json"))
		_ = os.Symlink(filepath.Dir(secret), filepath.Join(out, "escape"))
		_ = os.Symlink("../../"+agentproto.PromptFile, filepath.Join(out, "inside.txt"))
		if runtime.GOOS != "windows" {
			_ = syscall.Mkfifo(filepath.Join(out, "fifo"), 0o644)
		}
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
		return agentproto.Exit{}
	}}
	stop := fake.start(t, dir)
	if _, err := r.Run(context.Background(), agent.Request{Dir: staged, Prompt: "p", Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	stop()
	out := filepath.Join(staged, "out")
	if !present(out, "ok.json") {
		t.Fatal("the regular file wasn't harvested")
	}
	for _, name := range []string{"leak.json", "escape", "inside.txt", "fifo"} {
		if present(out, name) {
			t.Errorf("%s was harvested", name)
		}
	}
}

// A harvest over a limit fails the run and leaves the staged out/ as it was.
func TestHarvestLimits(t *testing.T) {
	t.Parallel()
	for name, fill := range map[string]func(out string){
		"file over the cap": func(out string) {
			_ = os.WriteFile(filepath.Join(out, "big.json"), make([]byte, maxHarvestFile+1), 0o644)
		},
		"too many files": func(out string) {
			for i := range maxHarvestEntries + 1 {
				_ = os.WriteFile(filepath.Join(out, "f"+strconv.Itoa(i)), nil, 0o644)
			}
		},
		"too deep": func(out string) {
			deep := filepath.Join(out, "1", "2", "3", "4", "5", "6", "7", "8")
			_ = os.MkdirAll(deep, 0o755)
			_ = os.WriteFile(filepath.Join(deep, "f.json"), nil, 0o644)
		},
		"over the total": func(out string) {
			for i := range 9 {
				_ = os.WriteFile(filepath.Join(out, "part"+strconv.Itoa(i)), make([]byte, maxHarvestFile), 0o644)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, dir := newTestRunner(t, agent.IDClaude)
			r.staleFor = time.Minute // the fake writes thousands of files without a heartbeat
			staged := stagedDir(t)
			fake := &fakeRunner{fn: func(job string) agentproto.Exit {
				fill(filepath.Join(job, "work", "out"))
				mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
				return agentproto.Exit{}
			}}
			stop := fake.start(t, dir)
			_, err := r.Run(context.Background(), agent.Request{Dir: staged, Prompt: "p", Timeout: time.Minute})
			stop()
			var na *agent.NotAvailableError
			if err == nil || !strings.Contains(err.Error(), "harvest") || errors.As(err, &na) {
				t.Fatalf("err = %v, want the harvest's limit (the agent's outputs, not the agent unavailable)", err)
			}
			if !present(filepath.Join(staged, "out"), "prev.json") {
				t.Error("a failed harvest changed the staged out/")
			}
			assertNoJobDirs(t, dir)
		})
	}
}

// A job nobody claims is withdrawn (the Bridge takes the claim itself, so a late
// runner can't start it) and reported as the agent being unavailable.
func TestRunClaimTimeout(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	r.claimTimeout = 300 * time.Millisecond
	_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
	var na *agent.NotAvailableError
	if !errors.As(err, &na) || !strings.Contains(err.Error(), "didn't pick the job up") {
		t.Fatalf("err = %v", err)
	}
	assertNoJobDirs(t, dir)
}

// The withdrawal and a runner's claim race on one mkdir: exactly one wins.
func TestUnclaimableLosesToARunner(t *testing.T) {
	t.Parallel()
	r, _ := newTestRunner(t, agent.IDClaude)
	job := t.TempDir()
	root, err := os.OpenRoot(job)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Mkdir(filepath.Join(job, agentproto.ClaimDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if r.unclaimable(root) {
		t.Fatal("the Bridge withdrew a job the runner had claimed")
	}
	other := t.TempDir()
	root2, _ := os.OpenRoot(other)
	defer root2.Close()
	if !r.unclaimable(root2) || os.Mkdir(filepath.Join(other, agentproto.ClaimDir), 0o700) == nil {
		t.Fatal("a runner claimed a withdrawn job")
	}
}

func TestRunStaleHeartbeat(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	r.staleFor = 300 * time.Millisecond
	fake := &fakeRunner{skipDone: true, fn: func(string) agentproto.Exit { return agentproto.Exit{} }}
	stop := fake.start(t, dir)
	_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
	stop()
	var na *agent.NotAvailableError
	if err == nil || errors.As(err, &na) || !strings.Contains(err.Error(), "stopped answering") {
		t.Fatalf("err = %v", err)
	}
}

// A job's heartbeat is a sign of life when it changes, on the Bridge's clock
// (BR-OPENAI-2): a runner whose clock is an hour behind, touching the
// heartbeat with its own dates, finishes its run (allowed); one that stops
// touching it is stale staleFor later all the same (TestRunStaleHeartbeat).
// The run lasts twice staleFor (Scaled), beating 5 ms apart: only a runner
// read on its own clock, or timed from its claim, goes stale; a moment's
// starvation on a loaded machine doesn't.
func TestRunHeartbeatOnTheBridgesClock(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	stale := testwait.Scaled(500 * time.Millisecond)
	r.staleFor = stale
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		hb := filepath.Join(job, agentproto.HeartbeatFile)
		behind := time.Now().Add(-time.Hour)
		end := time.Now().Add(2 * stale)
		for time.Now().Before(end) {
			behind = behind.Add(5 * time.Millisecond)
			if err := os.Chtimes(hb, behind, behind); err != nil {
				_ = os.WriteFile(hb, nil, 0o644)
				_ = os.Chtimes(hb, behind, behind)
			}
			time.Sleep(5 * time.Millisecond)
		}
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
		return agentproto.Exit{}
	}}
	stop := fake.start(t, dir)
	_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
	stop()
	if err != nil {
		t.Fatalf("a runner beating on a clock an hour behind: %v", err)
	}
}

func TestRunCancel(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	ctx, cancel := context.WithCancel(context.Background())
	sawCancel := make(chan bool, 1)
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		cancel()
		deadline := time.Now().Add(testwait.Scaled(5 * time.Second))
		for time.Now().Before(deadline) && !present(job, agentproto.CancelFile) {
			beatFor(job, 5*time.Millisecond)
		}
		sawCancel <- present(job, agentproto.CancelFile)
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
		return agentproto.Exit{ExitCode: 143, Cancelled: true}
	}}
	stop := fake.start(t, dir)
	res, err := r.Run(ctx, agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
	stop()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if !<-sawCancel {
		t.Fatal("the runner never saw a cancel file")
	}
	if res.Usage.Input != 100 {
		t.Errorf("the usage of a cancelled run was lost: %+v", res.Usage)
	}
	assertNoJobDirs(t, dir)
}

// A cancel before any runner claimed the job withdraws it at once.
func TestRunCancelUnclaimed(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	// "At once" is well under both the claim timeout and cancelFor (a running
	// job's wait for its cancel), so neither path passes for a withdrawal.
	bound := testwait.Scaled(5 * time.Second)
	r.claimTimeout = time.Hour
	r.cancelFor = 2 * bound
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := r.Run(ctx, agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > bound {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
	assertNoJobDirs(t, dir)
}

// Run doesn't stage a job when the container is down: the pipeline parks at once.
func TestRunUnavailableStagesNothing(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	_ = os.Remove(filepath.Join(dir, agentproto.RunnerFile))
	_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p"})
	var na *agent.NotAvailableError
	if !errors.As(err, &na) {
		t.Fatalf("err = %v", err)
	}
	assertNoJobDirs(t, dir)
}

// The first runner.json the Bridge reads counts as live only when dated
// within RunnerFreshFor before now and no further ahead than the clock skew:
// a heartbeat in the future (a forged status) would otherwise keep a stopped
// runner live for as long.
func TestLiveRefusesTheFuture(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	r := New(Options{Dir: t.TempDir(), Backend: "claude"})
	r.now = func() time.Time { return now }
	for name, tc := range map[string]struct {
		at   time.Time
		live bool
	}{
		"now":                 {at: now, live: true},
		"fresh":               {at: now.Add(-agentproto.RunnerFreshFor), live: true},
		"stale":               {at: now.Add(-agentproto.RunnerFreshFor - time.Second)},
		"within the skew":     {at: now.Add(runnerClockSkew), live: true},
		"beyond the skew":     {at: now.Add(runnerClockSkew + time.Second)},
		"a day in the future": {at: now.Add(24 * time.Hour)},
	} {
		// Each its own dir: a first read.
		if got := r.live(name, agentproto.Runner{Protocol: agentproto.Protocol, HeartbeatAt: tc.at}); got != tc.live {
			t.Errorf("%s: live = %v, want %v", name, got, tc.live)
		}
	}
}

// Liveness is judged on the Bridge's clock (BR-OPENAI-2): a runner whose
// clock is off (an hour behind, a day ahead: another host's, a VM that
// slept) is live while its heartbeat keeps changing, and stops being live
// RunnerFreshFor after its last change, whatever the date it writes; one that
// never changes stays as its first read said.
func TestLiveOnTheBridgesClock(t *testing.T) {
	t.Parallel()
	for name, skew := range map[string]time.Duration{
		"an hour behind": -time.Hour, "a day ahead": 24 * time.Hour, "in step": 0,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := time.Unix(1_800_000_000, 0)
			r := New(Options{Dir: t.TempDir(), Backend: "claude"})
			r.now = func() time.Time { return now }
			rj := agentproto.Runner{Protocol: agentproto.Protocol}
			beat := func() { rj.HeartbeatAt = now.Add(skew) }
			beat()
			_ = r.live(r.dir, rj) // the first read: its own date stands
			for range 4 {
				now = now.Add(agentproto.RunnerInterval)
				beat()
				if !r.live(r.dir, rj) {
					t.Fatalf("a runner beating every %s isn't live", agentproto.RunnerInterval)
				}
			}
			// It stops: fresh until RunnerFreshFor after the last change.
			now = now.Add(agentproto.RunnerFreshFor)
			if !r.live(r.dir, rj) {
				t.Fatal("live ended before RunnerFreshFor")
			}
			now = now.Add(time.Second)
			st, fresh := r.heartbeatAge(r.dir, rj)
			if fresh || st != agentproto.RunnerFreshFor+time.Second {
				t.Fatalf("a stopped runner = %v fresh %v, want stale on the Bridge's clock", st, fresh)
			}
		})
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 0)
	full := map[string]agentproto.CLI{
		"claude": {Version: "2.1.300", Credential: "oauth_token"},
		"codex":  {Version: "0.162.1", Credential: "api_key"},
	}
	for name, tc := range map[string]struct {
		backend   string
		rj        *agentproto.Runner
		raw       string
		link      bool // runner.json is a link to a fresh status elsewhere
		available bool
		detail    string
		problem   Problem
		other     string
	}{
		"fresh":           {backend: "claude", rj: &agentproto.Runner{Protocol: 1, HeartbeatAt: now, Slots: 1, CLIs: full}, available: true},
		"fresh codex":     {backend: "codex", rj: &agentproto.Runner{Protocol: 1, HeartbeatAt: now, CLIs: full}, available: true},
		"stale":           {backend: "claude", rj: &agentproto.Runner{Protocol: 1, HeartbeatAt: now.Add(-time.Minute), CLIs: full}, detail: "the agent container isn't running (its last heartbeat was 1m0s ago)", problem: ProblemNotRunning},
		"from the future": {backend: "claude", rj: &agentproto.Runner{Protocol: 1, HeartbeatAt: now.Add(time.Hour), CLIs: full}, detail: "ahead of this Bridge's clock", problem: ProblemNotRunning},
		"wrong protocol":  {backend: "claude", rj: &agentproto.Runner{Protocol: 2, HeartbeatAt: now, CLIs: full}, detail: "protocol 2", problem: ProblemOutdated},
		"no credential": {backend: "claude", rj: &agentproto.Runner{Protocol: 1, HeartbeatAt: now,
			CLIs: map[string]agentproto.CLI{"claude": {Version: "2.1.300"}}}, detail: "claude has no credential", problem: ProblemNoCredential},
		"codex signed in instead": {backend: "claude", rj: &agentproto.Runner{Protocol: 1, HeartbeatAt: now,
			CLIs: map[string]agentproto.CLI{"claude": {Version: "2.1.300"}, "codex": {Version: "0.162.1", Credential: "login"}}},
			detail: "codex is signed in: set agent.backend: codex", problem: ProblemOtherBackend, other: "codex"},
		"no cli":  {backend: "codex", rj: &agentproto.Runner{Protocol: 1, HeartbeatAt: now, CLIs: map[string]agentproto.CLI{}}, detail: "no codex CLI", problem: ProblemNoCLI},
		"missing": {backend: "claude", detail: "isn't running", problem: ProblemNotRunning},
		"garbage": {backend: "claude", raw: "{not json", detail: "unreadable", problem: ProblemNotRunning},
		"a link":  {backend: "claude", link: true, detail: "can't be read", problem: ProblemNotRunning},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tc.rj != nil {
				writeRunnerJSON(t, dir, *tc.rj)
			}
			if tc.raw != "" {
				mustWrite(t, filepath.Join(dir, agentproto.RunnerFile), tc.raw)
			}
			if tc.link {
				elsewhere := t.TempDir()
				writeRunnerJSON(t, elsewhere, agentproto.Runner{Protocol: 1, HeartbeatAt: now, CLIs: full})
				if err := os.Symlink(filepath.Join(elsewhere, agentproto.RunnerFile), filepath.Join(dir, agentproto.RunnerFile)); err != nil {
					t.Skip("no symlinks here:", err)
				}
			}
			r := New(Options{Dir: dir, Backend: tc.backend})
			r.now = func() time.Time { return now }
			st := r.Status()
			if st.Available != tc.available || !strings.Contains(st.Detail, tc.detail) || st.Problem != tc.problem || st.Other != tc.other {
				t.Fatalf("status = %+v", st)
			}
			// Detail is a park reason the server shows: never a Bridge path.
			if strings.Contains(st.Detail, dir) {
				t.Fatalf("detail names the staging dir: %q", st.Detail)
			}
			av := r.Detect(context.Background())
			// The container is expected back by itself, so a park on it retries.
			if av.Available != tc.available || av.Detail != st.Detail || av.RetryAfter != RetryAfter {
				t.Fatalf("detect = %+v", av)
			}
		})
	}
}

// A staging dir that's gone is worded without its path (the Detail is a park
// reason the server shows in its console); the path goes to the log.
func TestStatusMissingStagingDirNamesNoPath(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "staging-dir-of-the-bridge")
	var logged strings.Builder
	r := New(Options{Dir: dir, Backend: agent.IDClaude, Log: slog.New(slog.NewTextHandler(&logged, nil))})
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		st := r.Status()
		if st.Available || !strings.Contains(st.Detail, "isn't running") || strings.Contains(st.Detail, dir) ||
			strings.Contains(st.Detail, "staging-dir-of-the-bridge") {
			t.Fatalf("status = %+v", st)
		}
		if av := r.Detect(context.Background()); strings.Contains(av.Detail, dir) {
			t.Fatalf("detect = %+v", av)
		}
	}
	if n := strings.Count(logged.String(), "dir="+dir); n != 1 {
		t.Fatalf("the path is logged %d times, want once per outage:\n%s", n, logged.String())
	}
}

func TestStatusSubscription(t *testing.T) {
	t.Parallel()
	st := Status{CLIs: map[string]agentproto.CLI{"claude": {Credential: "oauth_token"}, "codex": {Credential: "api_key"}}}
	if !st.Subscription("claude") || st.Subscription("codex") || st.Subscription("other") {
		t.Fatal("subscription")
	}
	st.CLIs["codex"] = agentproto.CLI{Credential: "login"}
	if !st.Subscription("codex") {
		t.Fatal("a codex login is a subscription")
	}
}

// New deals with the job dirs an earlier process left: one older than a day,
// a finished one and an unclaimed one go; one the runner is running gets a
// cancel (its CLI must not run on for nothing) and stays until it is finished;
// anything that isn't a job dir is kept.
func TestNewSweepsOldJobDirs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := filepath.Join(dir, "00000000000000aa")
	unclaimed := filepath.Join(dir, "00000000000000bb")
	running := filepath.Join(dir, "00000000000000cc")
	finished := filepath.Join(dir, "00000000000000dd")
	other := filepath.Join(dir, "keep-me")
	for _, d := range []string{old, unclaimed, running, finished, other} {
		mustWrite(t, filepath.Join(d, "f"), "x")
	}
	for _, d := range []string{running, finished} {
		if err := os.Mkdir(filepath.Join(d, agentproto.ClaimDir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(finished, agentproto.DoneFile), "")
	long := time.Now().Add(-48 * time.Hour)
	for _, d := range []string{old, other} {
		if err := os.Chtimes(d, long, long); err != nil {
			t.Fatal(err)
		}
	}
	New(Options{Dir: dir, Backend: "claude"})
	for _, d := range []string{old, unclaimed, finished} {
		if present(dir, filepath.Base(d)) {
			t.Errorf("%s was kept", filepath.Base(d))
		}
	}
	if !present(dir, filepath.Base(other)) || !present(running, agentproto.CancelFile) {
		t.Fatal("the dir that isn't a job's went, or the running job got no cancel")
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o777 {
		t.Fatalf("staging dir mode = %v, %v", info.Mode(), err)
	}
}

func TestRequestTimeout(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]int{
		0:                                  agentproto.MaxTimeoutSeconds,
		time.Millisecond:                   1,
		time.Minute:                        60,
		time.Minute + time.Nanosecond:      61,
		48 * time.Hour:                     agentproto.MaxTimeoutSeconds,
		-time.Second:                       agentproto.MaxTimeoutSeconds,
		agentproto.MaxTimeoutSeconds * 1e9: agentproto.MaxTimeoutSeconds,
	} {
		if got := requestTimeout(d); got != want {
			t.Errorf("requestTimeout(%s) = %d, want %d", d, got, want)
		}
	}
}

// The agent uid can rename the Bridge's entries in the shared staging dir and
// put a link in their place: staging opens the dir it just made once, and
// refuses a link swapped in for it, never following it (denied); the dir itself
// opens (allowed), and is opened to the agent uid only once the job is whole.
func TestStageThroughTheJobDirsRoot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	job := filepath.Join(dir, "00000000000000aa")
	root, _, err := stage(job, agent.Request{Dir: stagedDir(t), Prompt: "p"}, agent.IDClaude, 60, nil, noGroup, false)
	if err != nil {
		t.Fatal(err)
	}
	_ = root.Close()
	info, err := os.Stat(job)
	if err != nil || info.Mode()&os.ModePerm != 0o777 || info.Mode()&os.ModeSticky == 0 || !present(job, agentproto.RequestFile) {
		t.Fatalf("job dir = %v, %v (request.json %v)", info.Mode(), err, present(job, agentproto.RequestFile))
	}

	swapped := filepath.Join(dir, "00000000000000bb")
	if err := os.Mkdir(swapped, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(swapped, swapped+"-aside"); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(elsewhere, swapped); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if r, err := openMadeDir(swapped); err == nil {
		_ = r.Close()
		t.Fatal("a link in the job dir's place was opened")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("something was written through the link: %v", entries)
	}
}

// The Bridge's own trouble with the staging dir is the agent being unavailable
// (the book parks and looks again), never a failed stage, and its words carry no
// Bridge path: here it can't write the job (a read-only staging dir), or can't
// read back the outputs (work/out/ gone).
func TestRunStagingTroubleIsUnavailable(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes through 0555")
	}
	t.Run("write", func(t *testing.T) {
		t.Parallel()
		r, dir := newTestRunner(t, agent.IDClaude)
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
		var na *agent.NotAvailableError
		if !errors.As(err, &na) || na.CredentialRefused || !strings.Contains(err.Error(), "can't write the job into the staging dir") {
			t.Fatalf("err = %v, want the agent unavailable", err)
		}
		if strings.Contains(err.Error(), dir) {
			t.Fatalf("err = %v names the Bridge's staging path", err)
		}
	})
	t.Run("read", func(t *testing.T) {
		t.Parallel()
		r, dir := newTestRunner(t, agent.IDClaude)
		fake := &fakeRunner{fn: func(job string) agentproto.Exit {
			_ = os.RemoveAll(filepath.Join(job, "work", "out"))
			mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
			return agentproto.Exit{}
		}}
		stop := fake.start(t, dir)
		_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
		stop()
		var na *agent.NotAvailableError
		if !errors.As(err, &na) || !strings.Contains(err.Error(), "can't read the outputs from the staging dir") {
			t.Fatalf("err = %v, want the agent unavailable", err)
		}
	})
}

// A credential the provider refused is remembered: the agent isn't ready (the
// page and the heartbeat say so) until the runner reports another credential, or
// a run goes through. Runs still go to the container meanwhile (a refused call
// costs nothing), so the engine still tries.
func TestRefusedCredentialIsRemembered(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	var endpointURL atomic.Value
	endpointURL.Store("http://192.168.1.20:11434/v1")
	r.endpoint = func() string { return endpointURL.Load().(string) }
	since := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	rj := func(at time.Time) agentproto.Runner {
		return agentproto.Runner{Protocol: 1, Version: "0.2.0", HeartbeatAt: time.Now(), Slots: 1,
			CLIs: map[string]agentproto.CLI{"claude": {Version: "2.1.300", Credential: "oauth_token", CredentialSince: at}}}
	}
	writeRunnerJSON(t, dir, rj(since))
	var refuse atomic.Bool
	refuse.Store(true)
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		if refuse.Load() {
			mustWrite(t, filepath.Join(job, agentproto.StdoutFile),
				`{"type":"result","subtype":"success","is_error":true,"api_error_status":401,"result":"Invalid API key"}`)
			return agentproto.Exit{ExitCode: 1}
		}
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
		return agentproto.Exit{}
	}}
	stop := fake.start(t, dir)
	run := func() error {
		_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
		return err
	}
	if st := r.Status(); !st.Available || st.Refused {
		t.Fatalf("before a refusal: %+v", st)
	}
	var na *agent.NotAvailableError
	if err := run(); !errors.As(err, &na) || !na.CredentialRefused {
		t.Fatalf("err = %v, want a refused credential", err)
	}
	st := r.Status()
	if st.Available || !st.Refused || !strings.Contains(st.Detail, CredentialRefusedDetail) ||
		!strings.Contains(st.Detail, "replace it in the agent container") {
		t.Fatalf("after a refusal: %+v (the container's own credential, which wins, is replaced there)", st)
	}
	if !r.Detect(context.Background()).Available {
		t.Fatal("a refused credential stopped the engine from trying")
	}
	// The same credential (runner.json rewritten, nothing changed) stays refused,
	// and so does one whose backend isn't the endpoint's when Settings > Agent
	// gives the endpoint another address.
	writeRunnerJSON(t, dir, rj(since))
	endpointURL.Store("https://openrouter.ai/api/v1")
	if st := r.Status(); !st.Refused {
		t.Fatalf("the same credential: %+v", st)
	}
	// Another credential clears it.
	writeRunnerJSON(t, dir, rj(since.Add(time.Minute)))
	if st := r.Status(); !st.Available || st.Refused {
		t.Fatalf("a replaced credential: %+v", st)
	}
	// Refused again, then a run that goes through clears it too.
	if err := run(); !errors.As(err, &na) {
		t.Fatalf("err = %v", err)
	}
	if !r.Status().Refused {
		t.Fatal("the second refusal wasn't remembered")
	}
	refuse.Store(false)
	if err := run(); err != nil {
		t.Fatal(err)
	}
	stop()
	if st := r.Status(); !st.Available || st.Refused {
		t.Fatalf("after a run that went through: %+v", st)
	}
}

// A run the agent container stopped partway (unavailable: true) still reports
// the usage its output shows beside the NotAvailableError, so a paid run cut
// short counts toward the budgets; nothing else of it is trusted.
func TestRunStoppedMidRunKeepsUsage(t *testing.T) {
	t.Parallel()
	stopped := agentproto.Exit{ExitCode: -1, Cancelled: true, Error: "the agent container stopped during this run", Unavailable: true}
	for name, tc := range map[string]struct {
		backend string
		stdout  string
		want    agent.Usage
	}{
		"codex": {backend: agent.IDCodex,
			stdout: `{"type":"item.completed","item":{"type":"agent_message","text":"half"}}` + "\n" +
				`{"type":"turn.completed","usage":{"input_tokens":700,"cached_input_tokens":20,"output_tokens":30}}` + "\n",
			want: agent.Usage{Model: "gpt-5.1-codex", Input: 700, Output: 30, CacheRead: 20, Turns: 1}},
		"claude": {backend: agent.IDClaude, stdout: claudeOK,
			want: agent.Usage{Model: "gpt-5.1-codex", Input: 100, Output: 50, CacheRead: 10, CostUSD: 0.25, CostReported: true, Turns: 3}},
		"claude, no output": {backend: agent.IDClaude, want: agent.Usage{Model: "gpt-5.1-codex"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, dir := newTestRunner(t, tc.backend)
			fake := &fakeRunner{fn: func(job string) agentproto.Exit {
				mustWrite(t, filepath.Join(job, agentproto.StdoutFile), tc.stdout)
				return stopped
			}}
			stop := fake.start(t, dir)
			res, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Model: "gpt-5.1-codex", Timeout: time.Minute})
			stop()
			var na *agent.NotAvailableError
			if !errors.As(err, &na) || na.CredentialRefused || na.Detail != stopped.Error {
				t.Fatalf("err = %v", err)
			}
			if res.Usage != tc.want || res.Text != "" {
				t.Fatalf("result = %+v, want usage %+v and no text", res, tc.want)
			}
		})
	}
}

// handoffRunner is a runner.json of a container with no claude credential that
// takes a hand-off (handoff) or not.
func handoffRunner(handoff bool) agentproto.Runner {
	return agentproto.Runner{Protocol: 1, Version: "0.3.0", HeartbeatAt: time.Now(), Slots: 1, Handoff: handoff,
		CLIs: map[string]agentproto.CLI{"claude": {Version: "2.1.300"}, "codex": {Version: "0.162.1"}}}
}

// The vault's credential stands in for a container that has none and takes a
// hand-off: the agent is available, billed as its kind, and each run gets a
// credential.json the runner reads; the job dir is gone after the run.
func TestHandoffCredentialIsStaged(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	since := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	vault := func(cli, _ string) (string, string, time.Time, bool) {
		if cli != "claude" {
			return "", "", time.Time{}, false
		}
		return agentproto.CredentialOAuthToken, "sk-ant-oat01-vault", since, true
	}
	r.credential = vault
	writeRunnerJSON(t, dir, handoffRunner(true))
	st := r.Status()
	if !st.Available || !st.Handoff || st.CLIs["claude"].Credential != agentproto.CredentialOAuthToken ||
		!st.CLIs["claude"].CredentialSince.Equal(since) || !st.Subscription(agent.IDClaude) {
		t.Fatalf("status = %+v", st)
	}
	var seen atomic.Value
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		raw, err := os.ReadFile(filepath.Join(job, agentproto.CredentialDir, agentproto.CredentialFile))
		if err == nil {
			seen.Store(string(raw))
		}
		info, _ := os.Stat(filepath.Join(job, agentproto.CredentialDir))
		if info != nil && info.Mode()&os.ModeSticky != 0 {
			seen.Store("sticky credential dir")
		}
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
		return agentproto.Exit{}
	}}
	stop := fake.start(t, dir)
	if _, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	stop()
	c, err := agentproto.DecodeCredential([]byte(seen.Load().(string)), "claude")
	if err != nil || c.Value != "sk-ant-oat01-vault" || c.Kind != agentproto.CredentialOAuthToken {
		t.Fatalf("credential.json = %v, %+v", err, c)
	}
	assertNoJobDirs(t, dir)
}

// credentialModes is the staged credential dir's and file's modes and the
// file's group, and how the runner's take went for a uid in the file's group
// and for any other uid (takeAs), read by the fake runner before it answers.
type credentialModes struct {
	dir, file    fs.FileMode
	gid          int
	group, other error
}

// stageHandoff runs one job with the vault's credential handed over, with
// runner.json reporting groups, and returns what the runner found.
func stageHandoff(t *testing.T, groups []int) credentialModes {
	t.Helper()
	_, run := handoffStager(t, groups)
	return run()
}

// vaultHandoff is a Runner that hands the vault's credential over, with
// runner.json reporting groups, and its staging dir.
func vaultHandoff(t *testing.T, groups []int) (*Runner, string) {
	t.Helper()
	r, dir := newTestRunner(t, agent.IDClaude)
	r.credential = func(string, string) (string, string, time.Time, bool) {
		return agentproto.CredentialOAuthToken, "sk-ant-oat01-vault", time.Now(), true
	}
	rj := handoffRunner(true)
	rj.Groups = groups
	writeRunnerJSON(t, dir, rj)
	return r, dir
}

// handoffStager is vaultHandoff's Runner. run runs one job and returns what
// the fake runner found.
func handoffStager(t *testing.T, groups []int) (*Runner, func() credentialModes) {
	t.Helper()
	r, dir := vaultHandoff(t, groups)
	var seen atomic.Value
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		var m credentialModes
		if info, err := os.Stat(filepath.Join(job, agentproto.CredentialDir)); err == nil {
			m.dir = info.Mode()
		}
		if info, err := os.Stat(filepath.Join(job, agentproto.CredentialDir, agentproto.CredentialFile)); err == nil {
			m.file, m.gid = info.Mode(), fileGID(info)
		}
		// Any other uid first: its take, when it may not, changes nothing.
		// Not as root, whose take goes through whatever the bits and leaves
		// the group nothing to take.
		if os.Geteuid() != 0 {
			m.other = takeAs(job, m, 0)
		}
		m.group = takeAs(job, m, 3)
		seen.Store(m)
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
		return agentproto.Exit{}
	}}
	fake.start(t, dir)
	return r, func() credentialModes {
		t.Helper()
		if _, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute}); err != nil {
			t.Fatal(err)
		}
		// Stored before the fake marks the job done, which Run waited for.
		m, _ := seen.Load().(credentialModes)
		return m
	}
}

// takeAs is the runner's take of the staged credential (agentrun's
// takeCredential: stat, read and delete it through an os.Root on the job dir)
// by a uid with the mode bits at shift (3: the file's group, 0: any other uid)
// on the dir and the file. The test runs as their owner, so the owner's bits
// are set to those for the take and put back after it (root's take passes
// whatever the bits, so a test run as root tries only the group's).
func takeAs(job string, m credentialModes, shift uint) error {
	dir := filepath.Join(job, agentproto.CredentialDir)
	file := filepath.Join(dir, agentproto.CredentialFile)
	as := func(mode fs.FileMode) fs.FileMode { return ((mode.Perm() >> shift) & 0o7) << 6 }
	if err := os.Chmod(file, as(m.file)); err != nil {
		return err
	}
	if err := os.Chmod(dir, as(m.dir)); err != nil {
		return err
	}
	defer func() {
		_ = os.Chmod(dir, m.dir.Perm())
		_ = os.Chmod(file, m.file.Perm()) // gone after a take
	}()
	root, err := os.OpenRoot(job)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	name := filepath.Join(agentproto.CredentialDir, agentproto.CredentialFile)
	if _, err := root.Lstat(name); err != nil {
		return err
	}
	if _, err := root.ReadFile(name); err != nil {
		return err
	}
	return root.Remove(name)
}

// fileGID is info's group id (-1 where the OS has none).
func fileGID(info fs.FileInfo) int {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Gid)
	}
	return -1
}

// A runner in the Bridge's group gets the credential as that group's alone
// (allowed: the group may stat, read and delete the file through an os.Root,
// as the runner does; denied: every other uid has no access at all). One that
// isn't (an older runner, or no shared group) gets it as before, readable by
// every uid.
func TestHandoffCredentialModes(t *testing.T) {
	t.Parallel()
	t.Run("runner in the Bridge's group", func(t *testing.T) {
		t.Parallel()
		m := stageHandoff(t, []int{os.Getegid() + 1, os.Getegid()})
		if m.dir != fs.ModeDir|0o770 || m.file != 0o440 || m.gid != os.Getegid() {
			t.Fatalf("modes = dir %v, file %v, gid %d (want 0770, 0440, %d)", m.dir, m.file, m.gid, os.Getegid())
		}
		if m.group != nil {
			t.Fatalf("the group's take = %v, want it taken", m.group)
		}
		if os.Geteuid() != 0 && !errors.Is(m.other, fs.ErrPermission) {
			t.Fatalf("another uid's take = %v, want permission denied", m.other)
		}
	})
	t.Run("runner not in it", func(t *testing.T) {
		t.Parallel()
		for _, groups := range [][]int{nil, {os.Getegid() + 1}} {
			m := stageHandoff(t, groups)
			if m.dir != fs.ModeDir|0o777 || m.file != 0o444 || m.other != nil {
				t.Fatalf("groups %v: modes = dir %v, file %v, take %v (want 0777, 0444, taken)", groups, m.dir, m.file, m.other)
			}
		}
	})
}

// foreignGID is a group id this process isn't in, so a chown to it is refused
// (as a staging volume that allows no chown refuses the Bridge's own).
func foreignGID(t *testing.T) int {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root may chown to any group")
	}
	mine, err := os.Getgroups()
	if err != nil {
		t.Skip("no group list here:", err)
	}
	mine = append(mine, os.Getgid(), os.Getegid())
	gid := 54321
	for slices.Contains(mine, gid) {
		gid++
	}
	return gid
}

// A staging volume that refuses the chown to the Bridge's group (NFS, CIFS)
// still gets the hand-off, as it was before there was a group: readable by
// every uid until the runner takes it, the reason logged once (allowed: the
// run goes through and any uid takes the file; denied: no run fails on it).
func TestHandoffCredentialFallsBackWhenTheGroupIsRefused(t *testing.T) {
	t.Parallel()
	gid := foreignGID(t)
	r, run := handoffStager(t, []int{gid})
	var logged strings.Builder
	r.log, r.gid = slog.New(slog.NewTextHandler(&logged, nil)), gid
	for range 2 {
		m := run()
		if m.dir != fs.ModeDir|0o777 || m.file != 0o444 || m.other != nil {
			t.Fatalf("modes = dir %v, file %v, take %v (want 0777, 0444, taken)", m.dir, m.file, m.other)
		}
	}
	if n := strings.Count(logged.String(), "the staging volume refused"); n != 1 {
		t.Fatalf("the refused group is logged %d times, want once:\n%s", n, logged.String())
	}
	// The runner is in the group, yet the volume gave the file to every uid:
	// the console hears so (bridge#79).
	if st := r.Status(); !st.ShareGroup || st.HandoffMode != HandoffWorld {
		t.Fatalf("share group %v, mode %q (want the volume's refusal to read as world)", st.ShareGroup, st.HandoffMode)
	}
	if strings.Contains(logged.String(), "isn't in the Bridge's group") {
		t.Fatalf("the runner is in the group, yet the log says it isn't:\n%s", logged.String())
	}
}

// A runner that isn't in the Bridge's group is logged once, with the fix: the
// Bridge's group added to the agent container.
func TestHandoffCredentialWarnsOnceWithoutTheGroup(t *testing.T) {
	t.Parallel()
	r, run := handoffStager(t, []int{os.Getegid() + 1})
	var logged strings.Builder
	r.log = slog.New(slog.NewTextHandler(&logged, nil))
	run()
	run()
	out := logged.String()
	if strings.Count(out, "isn't in the Bridge's group") != 1 || !strings.Contains(out, "group_add") ||
		!strings.Contains(out, fmt.Sprintf("bridge_gid=%d", os.Getegid())) {
		t.Fatalf("log = %s", out)
	}
}

// deniedGroupRunner is a fake runner whose uid is in the Bridge's group by its
// ids but, as under a user namespace that maps the volume's ids differently,
// is denied a credential handed to that group alone (deny): it reports
// credential_denied, as agentrun does, before any CLI runs. Else it takes the
// credential and answers. modes are the credential dir's modes it saw, one
// per job, and ran the jobs that got to the CLI (read them once the fake
// runner is stopped).
type deniedGroupRunner struct {
	deny  bool
	modes []fs.FileMode
	ran   int
}

func (d *deniedGroupRunner) fn(t *testing.T) func(job string) agentproto.Exit {
	return func(job string) agentproto.Exit {
		info, err := os.Stat(filepath.Join(job, agentproto.CredentialDir))
		if err != nil {
			return agentproto.Exit{ExitCode: -1, Error: "no credential dir"}
		}
		d.modes = append(d.modes, info.Mode().Perm())
		if d.deny && info.Mode().Perm() == credentialGroupDirMode {
			return agentproto.Exit{ExitCode: -1, CredentialDenied: true,
				Error: "couldn't delete the Bridge's credential.json before the run: permission denied"}
		}
		raw, err := os.ReadFile(filepath.Join(job, agentproto.CredentialDir, agentproto.CredentialFile))
		if err == nil {
			_, err = agentproto.DecodeCredential(raw, "claude")
		}
		if err != nil {
			return agentproto.Exit{ExitCode: -1, Error: err.Error()}
		}
		d.ran++
		mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
		return agentproto.Exit{}
	}
}

// A runner denied the credential handed to its group (the containers map the
// staging volume's ids differently) still runs: the job is staged once more,
// as it was before there was a group, and goes through; every later run of
// the process goes that way at once, Status no longer counts the group, and
// the log says so once. A runner that takes the group's credential keeps
// getting it so: no job is staged twice and nothing is logged (allowed: both
// runs succeed; denied: no run fails on the group).
func TestHandoffCredentialGroupTake(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		deny bool
		want []fs.FileMode
		logs int
	}{
		"denied": {deny: true, want: []fs.FileMode{credentialGroupDirMode, credentialDirMode, credentialDirMode}, logs: 1},
		"taken":  {want: []fs.FileMode{credentialGroupDirMode, credentialGroupDirMode}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, dir := vaultHandoff(t, []int{os.Getegid()})
			var logged strings.Builder
			r.log = slog.New(slog.NewTextHandler(&logged, nil))
			d := &deniedGroupRunner{deny: tc.deny}
			stop := (&fakeRunner{fn: d.fn(t)}).start(t, dir)
			for range 2 {
				if _, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute}); err != nil {
					t.Fatal(err)
				}
			}
			stop()
			if !slices.Equal(d.modes, tc.want) || d.ran != 2 || r.Status().ShareGroup == tc.deny {
				t.Fatalf("credential dirs %v, %d runs, share group %v (want %v, 2, %v)", d.modes, d.ran, r.Status().ShareGroup, tc.want, !tc.deny)
			}
			if n := strings.Count(logged.String(), "couldn't take the credential handed to the Bridge's group"); n != tc.logs || strings.Count(logged.String(), "level=WARN") != tc.logs {
				t.Fatalf("the denial is logged %d times, want %d:\n%s", n, tc.logs, logged.String())
			}
			assertNoJobDirs(t, dir)
		})
	}
}

// A credential denied with no group in play (the fallback's own modes) is the
// job refused, never staged again.
func TestHandoffCredentialDeniedWithoutTheGroupFails(t *testing.T) {
	t.Parallel()
	r, dir := vaultHandoff(t, nil)
	fake := &fakeRunner{fn: func(string) agentproto.Exit {
		return agentproto.Exit{ExitCode: -1, CredentialDenied: true, Error: "read the Bridge's credential.json: permission denied"}
	}}
	stop := fake.start(t, dir)
	_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
	stop()
	if err == nil || !strings.Contains(err.Error(), "refused the job") || fake.claimed.Load() != 1 || r.groupDenied.Load() {
		t.Fatalf("err = %v, %d jobs", err, fake.claimed.Load())
	}
	assertNoJobDirs(t, dir)
}

// A credential_denied for a group-only credential the runner did take (its
// file is gone) isn't borne out: the job is refused, never staged again, and
// the group stays on.
func TestHandoffCredentialDeniedButTakenFails(t *testing.T) {
	t.Parallel()
	r, dir := vaultHandoff(t, []int{os.Getegid()})
	fake := &fakeRunner{fn: func(job string) agentproto.Exit {
		_ = os.Remove(filepath.Join(job, agentproto.CredentialDir, agentproto.CredentialFile))
		return agentproto.Exit{ExitCode: -1, CredentialDenied: true, Error: "read the Bridge's credential.json: permission denied"}
	}}
	stop := fake.start(t, dir)
	_, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute})
	stop()
	var denied *credentialDeniedError
	if err == nil || errors.As(err, &denied) || fake.claimed.Load() != 1 || r.groupDenied.Load() || !r.Status().ShareGroup {
		t.Fatalf("err = %v, %d jobs, group denied %v", err, fake.claimed.Load(), r.groupDenied.Load())
	}
	assertNoJobDirs(t, dir)
}

// No hand-off: the container's own credential is used (nothing staged), a
// runner that can't take one gets nothing (and says to update it), and no vault
// credential leaves the agent unavailable.
func TestHandoffNotStaged(t *testing.T) {
	t.Parallel()
	vault := func(string, string) (string, string, time.Time, bool) {
		return agentproto.CredentialAPIKey, "sk-ant-api-vault", time.Now(), true
	}
	t.Run("container has its own", func(t *testing.T) {
		t.Parallel()
		r, dir := newTestRunner(t, agent.IDClaude) // oauth_token in the container
		r.credential = vault
		rj := handoffRunner(true)
		rj.CLIs["claude"] = agentproto.CLI{Version: "2.1.300", Credential: "oauth_token"}
		writeRunnerJSON(t, dir, rj)
		var staged atomic.Bool
		fake := &fakeRunner{fn: func(job string) agentproto.Exit {
			staged.Store(present(job, agentproto.CredentialDir))
			mustWrite(t, filepath.Join(job, agentproto.StdoutFile), claudeOK)
			return agentproto.Exit{}
		}}
		stop := fake.start(t, dir)
		if _, err := r.Run(context.Background(), agent.Request{Dir: stagedDir(t), Prompt: "p", Timeout: time.Minute}); err != nil {
			t.Fatal(err)
		}
		stop()
		if staged.Load() || r.Status().Handoff {
			t.Fatal("the container's own credential wins: nothing is handed over")
		}
	})
	t.Run("old runner", func(t *testing.T) {
		t.Parallel()
		r, dir := newTestRunner(t, agent.IDClaude)
		r.credential = vault
		writeRunnerJSON(t, dir, handoffRunner(false))
		st := r.Status()
		if st.Available || !strings.Contains(st.Detail, "update the agent image") {
			t.Fatalf("status = %+v", st)
		}
	})
	t.Run("no vault credential", func(t *testing.T) {
		t.Parallel()
		r, dir := newTestRunner(t, agent.IDClaude)
		writeRunnerJSON(t, dir, handoffRunner(true))
		st := r.Status()
		if st.Available || !strings.Contains(st.Detail, "Accounts tab") {
			t.Fatalf("status = %+v", st)
		}
	})
}

// A refusal of the vault's credential ends when the Accounts tab replaces it
// (its set time moves).
func TestHandoffRefusalEndsOnReplace(t *testing.T) {
	t.Parallel()
	r, dir := newTestRunner(t, agent.IDClaude)
	var since atomic.Value
	since.Store(time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC))
	r.credential = func(string, string) (string, string, time.Time, bool) {
		return agentproto.CredentialAPIKey, "sk-ant-api-vault", since.Load().(time.Time), true
	}
	writeRunnerJSON(t, dir, handoffRunner(true))
	r.noteRefusal(r.Status().CLIs["claude"], "invalid api key", "")
	if st := r.Status(); !st.Refused || !strings.Contains(st.Detail, "replace it on the Bridge's Accounts tab") {
		t.Fatalf("refused: %+v (the handed credential is replaced on the Accounts tab)", st)
	}
	since.Store(time.Date(2026, 10, 19, 10, 0, 0, 0, time.UTC))
	if st := r.Status(); st.Refused || !st.Available {
		t.Fatalf("a replaced credential: %+v", st)
	}
}

// A container too old to take the Accounts tab's credential (no hand-off) is a
// container to update, not a sign-in to set.
func TestStatusTooOldForTheHandoffIsOutdated(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeRunnerJSON(t, dir, agentproto.Runner{Protocol: 1, HeartbeatAt: time.Now(),
		CLIs: map[string]agentproto.CLI{"claude": {Version: "2.1.300"}}})
	r := New(Options{Dir: dir, Backend: agent.IDClaude, Credential: func(string, string) (string, string, time.Time, bool) {
		return agentproto.CredentialOAuthToken, "tok", time.Now(), true
	}})
	if st := r.Status(); st.Available || st.Problem != ProblemOutdated || !strings.Contains(st.Detail, "too old") {
		t.Fatalf("status = %+v", st)
	}
}
