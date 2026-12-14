package app

import (
	"context"
	"sync"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
)

// transcriptsSettle coalesces a burst of changes (a sweep, several jobs ending)
// into one report.
const transcriptsSettle = 2 * time.Second

// transcriptsReport sends the server the books whose transcripts this Bridge
// keeps (PUT /bridge/transcripts, Phase 3d: the read-along estimate's "uses the
// kept transcript"), debounced, one in flight: a change while one is out sends
// again after it.
type transcriptsReport struct {
	mu      sync.Mutex
	running bool
	again   bool
}

// narrationAccepted reports whether the heartbeat says readalong_narration (the
// server accepted it), the server's condition for chaining a narration
// read-along to a generate or chapters job.
func (b *Bridge) narrationAccepted() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.acceptsNarration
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
			b.sendTranscripts(ctx)
			t.mu.Lock()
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

// sendTranscripts sends the list once (a failure waits for the next change).
func (b *Bridge) sendTranscripts(ctx context.Context) {
	cl := b.conn.Client()
	if cl == nil || !b.narrationAccepted() {
		return
	}
	books, err := b.gen.HeldTranscripts(ctx)
	if err == nil {
		err = cl.PutTranscripts(ctx, books)
	}
	if err != nil && ctx.Err() == nil {
		b.log.Warn("bridge: telling the server which transcripts are kept failed", "err", err)
	}
}
