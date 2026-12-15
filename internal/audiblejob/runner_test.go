package audiblejob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

// Deliver only jobs of a kind for which the dispatcher has a free slot.
type pollQueue struct {
	*link.Client
	next   chan *link.Job
	done   chan int64
	update func(link.Update) error
}

func (q *pollQueue) Claim(ctx context.Context, kinds []string, wait time.Duration) (*link.Job, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(wait):
		return nil, nil
	case job := <-q.next:
		if !slices.Contains(kinds, job.Kind) {
			q.next <- job
			return nil, nil
		}
		return job, nil
	}
}

func (q *pollQueue) UpdateJob(_ context.Context, id int64, u link.Update) (*link.Job, error) {
	if q.update != nil {
		if err := q.update(u); err != nil {
			return nil, err
		}
	}
	if u.State != nil && *u.State == link.StateDone && q.done != nil {
		q.done <- id
	}
	return &link.Job{ID: id, State: link.StateRunning}, nil
}

type podcastPoll struct{}

func (podcastPoll) Kind() string                                               { return "podcast.poll" }
func (podcastPoll) Lane() string                                               { return jobs.LaneLight }
func (podcastPoll) Run(context.Context, jobs.Job, *jobs.Reporter) (any, error) { return nil, nil }

func TestPodcastPollRunsWhileAudibleEnrichmentWaits(t *testing.T) {
	books, accounts := backfill(2)
	h := setup(t, books, accounts)
	client := h.o.Server().(*link.Client).WithServerID("srv-1")
	h.o.Server = func() Server { return client }
	waiting, resume := make(chan struct{}), make(chan struct{})
	h.sleep = func(ctx context.Context, _ time.Duration) error {
		close(waiting)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-resume:
			return nil
		}
	}
	q := &pollQueue{Client: client, next: make(chan *link.Job, 2), done: make(chan int64, 2)}
	db, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	r := jobs.New(db, func() jobs.Server { return q }, nil, jobs.Options{Wait: 100 * time.Millisecond, Lanes: map[string]int{jobs.LaneLight: 1}}, h, podcastPoll{})
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	stopped := make(chan struct{})
	go func() { defer close(stopped); r.Run(ctx) }()
	defer func() { stop(); <-stopped }()
	q.next <- &link.Job{ID: 1, Kind: Kind, Params: json.RawMessage(`{"account":"acct0001"}`), Attempts: 1}
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("Audible poll never reached its enrichment wait")
	}
	q.next <- &link.Job{ID: 2, Kind: "podcast.poll", Attempts: 1}
	for _, want := range []int64{2, 1} {
		select {
		case id := <-q.done:
			if id != want {
				t.Fatalf("job %d finished, want %d", id, want)
			}
		case <-ctx.Done():
			t.Fatalf("job %d did not finish", want)
		}
		if want == 2 {
			close(resume)
		}
	}
}

// A lease the server refuses just before the install publishes nothing; a
// transient answer (a 429, a 503) is asked again inside the lease and the
// book placed (bridge#157: one 503 threw the copy away).
func TestImportLeaseRefusalFailsWithoutPublishing(t *testing.T) {
	for _, tc := range []struct {
		name          string
		err           error
		placed, retry bool
	}{
		{"rate limited", &link.APIError{Status: http.StatusTooManyRequests, RetryAfter: time.Hour}, true, false},
		{"server unavailable", &link.APIError{Status: http.StatusServiceUnavailable}, true, false},
		{"unknown failure", errors.New("connection reset"), false, true},
		// A proxy's bare 404 while the server restarts reads the same as a
		// removed job: the decrypt is kept for the next claim either way.
		{"job not found", &link.APIError{Status: http.StatusNotFound}, false, true},
		{"title refused", &link.APIError{Status: http.StatusForbidden, Code: CodeNoRights}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) { testImportLeaseRefusal(t, tc.err, tc.placed, tc.retry) })
	}
}

func testImportLeaseRefusal(t *testing.T, refusal error, placed, retry bool) {
	t.Helper()
	e := newImportEnv(t)
	e.srv.id = "srv1"
	var staged, confirmed atomic.Bool
	e.opts.onProgress = func(p jobs.Progress) {
		if p.Step == StepPlace && p.Done > 0 {
			staged.Store(true)
		}
	}
	cl, err := link.New("http://127.0.0.1", "token", "test")
	if err != nil {
		t.Fatal(err)
	}
	terminal := make(chan string, 1)
	q := &pollQueue{Client: cl.WithServerID("srv1"), next: make(chan *link.Job, 1), update: func(u link.Update) error {
		if u.State != nil {
			switch *u.State {
			case link.StateRunning:
				if staged.Load() && len(u.Progress) == 0 && confirmed.CompareAndSwap(false, true) {
					return refusal
				}
			case link.StateDone, link.StateFailed, link.StateNeedsAttention:
				terminal <- *u.State
			}
		}
		return nil
	}}
	db, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	r := jobs.New(db, func() jobs.Server { return q }, nil, jobs.Options{Wait: 100 * time.Millisecond}, NewImport(e.opts))
	stopped := make(chan struct{})
	go func() { defer close(stopped); r.Run(ctx) }()
	defer func() { stop(); <-stopped }()
	q.next <- &link.Job{ID: 1, Attempts: 1, Kind: ImportKind, Params: e.params(nil)}
	select {
	case state := <-terminal:
		if placed {
			if state != link.StateDone || !confirmed.Load() || len(e.libraryFiles()) != 1 {
				t.Fatalf("lease checked=%t, state=%s, library=%v; want placed after asking again", confirmed.Load(), state, e.libraryFiles())
			}
			e.tmpEmpty(t)
			return
		}
		if state != link.StateFailed || !confirmed.Load() || len(e.libraryFiles()) != 0 {
			t.Fatalf("lease checked=%t, state=%s, library=%v", confirmed.Load(), state, e.libraryFiles())
		}
	case <-ctx.Done():
		t.Fatal("no terminal report")
	}
	if !retry {
		e.tmpEmpty(t)
		return
	}
	e.accts.titleErr = errors.New("Audible is offline")
	q.next <- &link.Job{ID: 2, Attempts: 1, Kind: ImportKind, Params: e.params(nil)}
	select {
	case state := <-terminal:
		if state != link.StateDone || e.accts.downloads != 1 || e.accts.licenses != 1 || len(e.decrypted) != 1 {
			t.Fatalf("retry %s, downloads %d, licenses %d, decrypts %d", state, e.accts.downloads, e.accts.licenses, len(e.decrypted))
		}
	case <-ctx.Done():
		t.Fatal("retry did not finish")
	}
	if got, err := os.ReadFile(filepath.Join(e.root, copperGrove)); err != nil || !bytes.Equal(got, e.accts.body) {
		t.Fatalf("retry placed %d bytes, %v", len(got), err)
	}
	e.tmpEmpty(t)
}

// claimCounter answers claims from its queue (a job only of a kind asked
// for), counting the audible.import jobs it hands out.
type claimCounter struct {
	*link.Client
	mu      sync.Mutex
	queue   []*link.Job
	imports int
}

func (c *claimCounter) add(j *link.Job) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = append(c.queue, j)
}

func (c *claimCounter) claimed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.imports
}

func (c *claimCounter) Claim(ctx context.Context, kinds []string, wait time.Duration) (*link.Job, error) {
	c.mu.Lock()
	for i, j := range c.queue {
		if slices.Contains(kinds, j.Kind) {
			c.queue = slices.Delete(c.queue, i, i+1)
			if j.Kind == ImportKind {
				c.imports++
			}
			c.mu.Unlock()
			return j, nil
		}
	}
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(wait):
		return nil, nil
	}
}

func (c *claimCounter) UpdateJob(_ context.Context, id int64, _ link.Update) (*link.Job, error) {
	return &link.Job{ID: id, State: link.StateRunning}, nil
}

// fetchStub stands in for librivox.fetch: another kind of the download lane.
type fetchStub struct{ ran chan int64 }

func (fetchStub) Kind() string { return "librivox.fetch" }
func (fetchStub) Lane() string { return jobs.LaneDownload }
func (f fetchStub) Run(_ context.Context, j jobs.Job, _ *jobs.Reporter) (any, error) {
	f.ran <- j.ID
	return nil, nil
}

// bridge#157: while the account's gate holder is parked (it gave its slot
// back), one queued import of the account is claimed to wait for the gate,
// and the rest are not (the claim hold); another kind of the lane still is.
// Once the holder ends, the waiter goes on and the queue is claimed again.
func TestParkedHolderClaimsAtMostOneMoreImport(t *testing.T) {
	e := newImportEnv(t)
	cl, err := link.New("http://127.0.0.1", "token", "test")
	if err != nil {
		t.Fatal(err)
	}
	q := &claimCounter{Client: cl.WithServerID("srv1")}
	var r *jobs.Runner
	e.opts.Wake = func() { r.Wake() }
	waiting := make(chan struct{})
	var waitOnce sync.Once
	e.opts.onProgress = func(p jobs.Progress) {
		if p.Code == jobs.SayAccountBackupWait {
			waitOnce.Do(func() { close(waiting) })
		}
	}
	h := NewImport(e.opts)
	// A holder that parked and gave its lane slot back.
	holder := jobs.LocalReporter()
	holder.Yield()
	release, ok := h.tryGate("acct0001", holder)
	if !ok {
		t.Fatal("the gate was taken")
	}
	db, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	fetch := fetchStub{ran: make(chan int64, 1)}
	r = jobs.New(db, func() jobs.Server { return q }, nil, jobs.Options{Wait: 20 * time.Millisecond,
		Lanes: map[string]int{jobs.LaneDownload: 1, jobs.LaneLight: 1}}, h, fetch)
	for i, asin := range []string{"B0FAKE0002", "B0FAKE0003", "B0FAKE0004", "B0FAKE0005"} {
		q.add(&link.Job{ID: int64(i + 1), Attempts: 1, Kind: ImportKind,
			Params: e.params(func(p *ImportParams) { p.ASIN = asin; p.DestPath = "Imports/" + asin })})
	}
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	stopped := make(chan struct{})
	go func() { defer close(stopped); r.Run(ctx) }()
	defer func() { stop(); <-stopped }()

	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("no import waited for the account's gate")
	}
	q.add(&link.Job{ID: 10, Attempts: 1, Kind: "librivox.fetch"})
	select {
	case <-fetch.ran:
	case <-ctx.Done():
		t.Fatal("the lane's other kind wasn't claimed during the hold")
	}
	time.Sleep(200 * time.Millisecond) // ten claim waits
	if n := q.claimed(); n != 1 {
		t.Fatalf("%d imports claimed behind a parked holder, want 1", n)
	}
	release()
	for q.claimed() < 4 {
		if ctx.Err() != nil {
			t.Fatalf("%d imports claimed once the holder ended, want all 4", q.claimed())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
