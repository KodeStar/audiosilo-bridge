package app

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
)

// transcriptsSettle coalesces a burst of changes (a sweep, several jobs ending)
// into one report.
const transcriptsSettle = 2 * time.Second

// transcriptsReport sends the server the books whose transcripts this Bridge
// keeps (PUT /bridge/transcripts, Phase 3d: the read-along estimate's "uses the
// kept transcript"), debounced, one in flight: a change while one is out sends
// again after it. failed: the last send failed for a reason a later one may not
// (the server unreachable, a fault), so the next beat that goes through sends
// it again rather than the list waiting for the next change.
type transcriptsReport struct {
	mu      sync.Mutex
	running bool
	again   bool
	failed  bool
}

// narrationAccepted reports whether the heartbeat says readalong_narration (the
// server accepted it), the server's condition for chaining a narration
// read-along to a generate or chapters job.
func (b *Bridge) narrationAccepted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.acceptsNarration
}

// transcriptsFailed reports a failed send no send has followed yet.
func (b *Bridge) transcriptsFailed() bool {
	t := &b.transcripts
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failed && !t.running
}

// reportTranscripts asks for the list to be sent: after the server first accepts
// readalong_narration on a link, a job's end, a sweep and a book's move. Only to
// a server that accepted readalong_narration (one that has the route).
func (b *Bridge) reportTranscripts() {
	t := &b.transcripts
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running {
		t.again = true
		return
	}
	t.running = true
	b.bg.run(func(ctx context.Context) {
		for {
			if timeutil.SleepCtx(ctx, b.transcriptsSettle()) != nil {
				t.mu.Lock()
				t.running = false
				t.mu.Unlock()
				return
			}
			failed := b.sendTranscripts(ctx)
			t.mu.Lock()
			t.failed = failed
			if !t.again {
				t.running = false
				t.mu.Unlock()
				return
			}
			t.again = false
			t.mu.Unlock()
		}
	})
}

func (b *Bridge) transcriptsSettle() time.Duration {
	if b.transcriptsWait > 0 {
		return b.transcriptsWait
	}
	return transcriptsSettle
}

// sendTranscripts sends the list once, and reports a failure worth trying again
// at the next beat (a 400 refused the list itself, and a proxy's 413 its size:
// the same list would be refused again, so it waits for the next change rather
// than going up again every beat).
func (b *Bridge) sendTranscripts(ctx context.Context) (retry bool) {
	cl := b.conn.Client()
	if cl == nil || !b.narrationAccepted() {
		return false
	}
	books, err := b.gen.HeldTranscripts(ctx, cl.ServerID())
	if err == nil {
		err = cl.PutTranscripts(ctx, books)
	}
	if err == nil || ctx.Err() != nil {
		return false
	}
	b.log.Warn("bridge: telling the server which transcripts are kept failed", "err", err)
	var apiErr *link.APIError
	return !badRequest(err) && (!errors.As(err, &apiErr) || apiErr.Status != http.StatusRequestEntityTooLarge)
}
