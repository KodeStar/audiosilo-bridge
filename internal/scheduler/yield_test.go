package scheduler

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
)

// turnsExec runs the ASR lane's stages chapter by chapter as the pipeline does: a
// first transcription keeps the chapters it did, calls after (by chapter) once each is
// done, and gives its turn up when asked to with one left. ran is the order the lane
// worked in.
type turnsExec struct {
	*StubExecutor
	chapters map[int64]int // a book's chapter count (1 when absent)
	after    func(book store.Book, chapter int)

	mu   sync.Mutex
	kept map[int64]int
	ran  []string
}

func (e *turnsExec) did(b store.Book, what string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ran = append(e.ran, b.Title+" "+what)
}

func (e *turnsExec) Execute(ctx context.Context, b store.Book, stage state.State, r StageReport) (StageResult, error) {
	switch stage {
	case state.ReadalongAligning:
		e.did(b, "aligned")
	case state.ASR:
		total := max(e.chapters[b.ID], 1)
		for start := e.kept[b.ID]; e.kept[b.ID] < total; {
			if e.kept[b.ID] > start && r.YieldWanted() {
				return StageResult{}, ErrYield
			}
			e.kept[b.ID]++
			e.did(b, fmt.Sprint(e.kept[b.ID]))
			if e.after != nil {
				e.after(b, e.kept[b.ID])
			}
		}
	}
	return e.StubExecutor.Execute(ctx, b, stage, r)
}

// A long book's first transcription goes on while only first transcriptions wait,
// gives its turn up after the chapter during which a read-along comes to be lined up,
// and goes on before the other book though that one's series rank is better: nothing
// is transcribed twice, and its first run is neither a failure nor an attempt.
func TestFirstTranscriptionYieldsToAReadalong(t *testing.T) {
	h := newHarness(t)
	db := h.openDB(t)
	ctx := t.Context()
	at := func(title, series, pos, goal string, st state.State) store.Book {
		t.Helper()
		b, err := db.CreateBook(ctx, store.NewBook{SourcePath: "/src/" + title, WorkDir: h.workRoot + "/" + title, Title: title,
			Series: series, SeriesPos: pos, Goal: goal, State: string(st)})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	at("first", "S", "1", "", state.Done) // keeps the second volume a wave deep
	long := at("long", "S", "2", "", state.ASR)
	exec := &turnsExec{StubExecutor: NewStubExecutor(time.Millisecond, 2*time.Millisecond), chapters: map[int64]int{long.ID: 3}, kept: map[int64]int{}}
	exec.after = func(b store.Book, chapter int) {
		switch {
		case b.ID == long.ID && chapter == 1:
			at("other", "", "", "", state.ASR)
		case b.ID == long.ID && chapter == 2:
			at("short", "", "", state.GoalReadalong, state.ReadalongAligning)
		}
		if got, err := db.GetBook(ctx, long.ID); err != nil || got.Status != "" || got.Error != "" {
			t.Errorf("after %s %d the long book has status %q (%q), %v", b.Title, chapter, got.Status, got.Error, err)
		}
	}
	if books := runUntil(t, db, h.hub, exec, 2, allDone, waitLimit); !allDone(books) {
		t.Fatalf("books = %+v", books)
	}
	if want := []string{"long 1", "long 2", "short aligned", "long 3", "other 1"}; !slices.Equal(exec.ran, want) {
		t.Fatalf("the lane ran %v, want %v", exec.ran, want)
	}
	runs, err := db.ListStageRuns(ctx, long.ID)
	if err != nil {
		t.Fatal(err)
	}
	runs = slices.DeleteFunc(runs, func(r store.StageRun) bool { return r.Stage != string(state.ASR) })
	if len(runs) != 2 || runs[0].Ok == nil || *runs[0].Ok || string(runs[0].Metrics) != `{"yielded":true}` ||
		runs[1].Ok == nil || !*runs[1].Ok || runs[0].Attempt != 1 || runs[1].Attempt != 1 {
		t.Fatalf("the long book's asr runs = %+v, want one given up and one done, both attempt 1", runs)
	}
	if n, err := db.CountStageRuns(ctx, long.ID, string(state.ASR)); err != nil || n != 1 {
		t.Fatalf("attempts = %d, %v", n, err)
	}
}

// Only work that could take the slot now is worth a turn.
func TestShortASRWaiting(t *testing.T) {
	h := newHarness(t)
	db := h.openDB(t)
	ctx := t.Context()
	s := New(db, h.hub, NewStubExecutor(0, 0), 1, h.workRoot, false)
	long := h.addBook(t, db, "long", "", "")
	b := h.addBook(t, db, "b", "", "")
	for _, tc := range []struct {
		name       string
		st         state.State
		status     state.Status
		busy, held bool
		want       bool
	}{
		{name: "a first transcription", st: state.ASR},
		{name: "sanitizing", st: state.Sanitizing},
		{name: "a correction", st: state.Retranscribing, want: true},
		{name: "a read-along", st: state.ReadalongAligning, want: true},
		{name: "a parked read-along", st: state.ReadalongAligning, status: state.StatusNeedsAttention},
		{name: "a paused correction", st: state.Retranscribing, status: state.StatusPaused},
		{name: "a read-along a control change holds", st: state.ReadalongAligning, held: true},
		{name: "a read-along reserved", st: state.ReadalongAligning, busy: true},
	} {
		if err := db.SetBookState(ctx, b.ID, string(tc.st), string(tc.status), "", ""); err != nil {
			t.Fatal(err)
		}
		clear(s.inflight)
		clear(s.held)
		if tc.busy {
			s.inflight[b.ID] = &inflightBook{}
		}
		if tc.held {
			s.held[b.ID] = 1
		}
		if got := s.shortASRWaiting(ctx, long.ID); got != tc.want {
			t.Errorf("%s: waiting = %v, want %v", tc.name, got, tc.want)
		}
		if s.shortASRWaiting(ctx, b.ID) {
			t.Errorf("%s: a book waits for itself", tc.name)
		}
	}
}

// Lining up a read-along goes with the corrections, ahead of every first
// transcription, on the board too; the book that gave its turn up is the next of those.
func TestASRLaneOrderWithAReadalong(t *testing.T) {
	all := []store.Book{
		bk(1, "A", "1", string(state.ASR)),
		bk(2, "B", "1", string(state.ASR)),
		bk(3, "B", "2", string(state.ASR)),
		bk(8, "C", "9", string(state.ReadalongAligning)),
		bk(9, "", "", string(state.Retranscribing)),
	}
	candidates := slices.Clone(all)
	sortASRLane(candidates, all, nil, 3)
	if got, want := bookIDs(candidates), []int64{8, 9, 3, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("ASR order = %v, want %v", got, want)
	}
	snapshot := queueSnapshot(all, nil, nil, 3)
	for id, want := range map[int64]QueueBook{
		8: {Bucket: queueBucketRetranscription, Position: 1}, 9: {Bucket: queueBucketRetranscription, Position: 2},
		3: {Bucket: queueBucketTranscription, Position: 1}, 1: {Bucket: queueBucketTranscription, Position: 2},
		2: {Bucket: queueBucketTranscription, Position: 3},
	} {
		if got := snapshot[id]; got.Bucket != want.Bucket || got.Position != want.Position {
			t.Errorf("book %d is %d in %s, want %d in %s", id, got.Position, got.Bucket, want.Position, want.Bucket)
		}
	}
	running := queueSnapshot(all, nil, map[int64]inflightBook{8: {lane: state.LaneASR, stage: state.ReadalongAligning}}, 0)
	if running[8].Bucket != queueBucketRetranscribing || !running[8].Active {
		t.Errorf("a read-along being lined up is %+v", running[8])
	}
}
