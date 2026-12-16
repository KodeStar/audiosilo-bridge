package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/qa"
	"github.com/kodestar/audiosilo-bridge/internal/readalong"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/state"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// narrationFixture is raFixture asking for the EPUB made from the narration: no
// ebook, the server's two chapters.
func narrationFixture(t *testing.T, ffmpeg string) store.Book {
	t.Helper()
	book, ebook := raFixture(t, ffmpeg)
	if err := os.Remove(ebook); err != nil {
		t.Fatal(err)
	}
	if err := WriteReadalongRequest(book.WorkDir, ReadalongRequest{Version: "0.9.0", Files: []ReadalongFile{
		{Path: "01.mp3", Duration: raFileSecs}, {Path: "02.mp3", Duration: raFileSecs}},
		Narration: &NarrationRequest{Title: "The Book", Authors: []string{"An Author"}, Narrators: []string{"A Reader"},
			Chapters: []NarrationChapter{{Title: "Opening", Start: 0}, {Title: "Second", Start: raFileSecs}}, File: "readalong.epub"}}); err != nil {
		t.Fatal(err)
	}
	return book
}

func fileSum(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p) //nolint:gosec // test file
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(raw)
	return hex.EncodeToString(s[:])
}

// Phase 3d: with no ebook, the stage makes one from the narration and its map
// straight from the words: no alignment heal (no loop: no ASR at all), every
// transcribed sentence a span, the map naming the EPUB by its file and digest.
// Made again, the EPUB is the same bytes.
func TestReadalongFromNarration(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	book := narrationFixture(t, ffmpeg)
	hb := &healBackend{}
	exe := NewExecutor(Config{DataDir: t.TempDir(), FFmpeg: ffmpeg, ASR: fakeASR(hb), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), book, state.ReadalongAligning, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	if len(hb.jobs) != 0 {
		t.Fatalf("the narration read-along transcribed %d windows with no loop", len(hb.jobs))
	}
	epub := filepath.Join(book.WorkDir, readalong.NarrationPath)
	first := fileSum(t, epub)
	_, m, err := ReadalongMap(book.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	// The fixture's words carry no punctuation: its sentences end at the 60-word
	// cap and the 2 s gap the missing sentence leaves.
	if m.Ebook.File != "readalong.epub" || m.Ebook.SHA256 != first || len(m.Sections) != 2 || m.Spans() != 3 ||
		m.Coverage.Text != 1 || m.Generator.ASR != "whisper-large-v3-turbo" {
		t.Fatalf("map %+v %+v %d spans", m.Ebook, m.Coverage, m.Spans())
	}
	// The second section's first sentence starts in the second file.
	if s := m.Sections[1].Spans[0]; s.Start < raFileSecs || s.Start > raFileSecs+raLeadSecs+0.2 {
		t.Fatalf("the second section starts at %g", s.Start)
	}
	if err := os.Remove(scheduler.SentinelPath(book.WorkDir, string(state.ReadalongAligning))); err != nil {
		t.Fatal(err)
	}
	if _, err := exe.Execute(context.Background(), book, state.ReadalongAligning, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	if again := fileSum(t, epub); again != first {
		t.Fatalf("made again, the EPUB's sha256 %s != %s", again, first)
	}
}

// loopedTranscript is chapter 1's transcript looping on one phrase.
func loopedTranscript() transcript.Transcript {
	tr := transcript.Transcript{Schema: transcript.Schema, Chapter: 1, Backend: "fake", Model: "fake", Language: "en"}
	at := 0.3
	for k := range 30 {
		text := "the same words go round and round again"
		var ws []transcript.Word
		for _, w := range strings.Fields(text) {
			ws = append(ws, transcript.Word{W: " " + w, Start: at, End: at + 0.03})
			at += 0.035
		}
		tr.Segments = append(tr.Segments, transcript.Segment{ID: k, Start: ws[0].Start, End: ws[len(ws)-1].End, Text: text, Words: ws})
	}
	return tr
}

// A chapter whose loop the heal doesn't clear (the clip heard as nothing of its
// own) is its repaired plain text: in the EPUB, all gaps in the map, never the
// repeating words.
func TestReadalongFromNarrationUnhealedLoop(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	if len(qa.LoopSpans(loopedTranscript())) == 0 {
		t.Fatal("the fixture's loop isn't one the transcript check finds")
	}
	book := narrationFixture(t, ffmpeg)
	seedNormalized(t, book.WorkDir, loopedTranscript())
	if err := transcript.WriteText(filepath.Join(book.WorkDir, transcript.RepairedDir), 1, "Repaired once. Said only once.\n"); err != nil {
		t.Fatal(err)
	}
	hb := &healBackend{}
	exe := NewExecutor(Config{DataDir: t.TempDir(), FFmpeg: ffmpeg, ASR: fakeASR(hb), Fallback: scheduler.NewStubExecutor(0, 0)})
	if _, err := exe.Execute(context.Background(), book, state.ReadalongAligning, scheduler.StageReport{}); err != nil {
		t.Fatal(err)
	}
	if len(hb.jobs) == 0 {
		t.Fatal("the loop wasn't healed")
	}
	_, m, err := ReadalongMap(book.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Sections) != 2 || len(m.Sections[0].Spans) != 0 || len(m.Sections[0].Gaps) != 2 || len(m.Sections[1].Spans) != 2 {
		t.Fatalf("sections %+v", m.Sections)
	}
	raw, err := os.ReadFile(filepath.Join(book.WorkDir, readalong.NarrationPath))
	if err != nil {
		t.Fatal(err)
	}
	e, err := readalong.ReadEPUB(raw)
	if err != nil {
		t.Fatal(err)
	}
	text, err := readalong.LoadText(e)
	if err != nil {
		t.Fatal(err)
	}
	opening := string(text.Sections()[0].Text)
	if !strings.Contains(opening, "Repaired once. Said only once.") || strings.Contains(opening, "round and round") {
		t.Fatalf("the opening section reads %q", opening)
	}
	if !bytes.HasPrefix(raw[30:], []byte("mimetype")) {
		t.Fatal("not an EPUB")
	}
}

// An unhealed chapter with no text file is its words joined as the narration's text
// joins them: whisper.cpp's pieces of a word come back together, a spaced full stop
// sits on its word (bridge#191).
func TestUnhealedPassageFromWords(t *testing.T) {
	tl, err := readalong.Compose(readalong.StyleMarkers, []readalong.ManifestChapter{{Chapter: 1}}, []readalong.AudioFile{{Path: "a.mp3", Duration: 60}})
	if err != nil {
		t.Fatal(err)
	}
	words := map[int][]readalong.Word{1: {{W: " This", Start: 3, End: 3.2}, {W: " is", Start: 3.2, End: 3.4},
		{W: " A", Start: 3.4, End: 3.5}, {W: "udible", Start: 3.5, End: 3.6}, {W: " .", Start: 3.6, End: 3.65}}}
	got := unhealedPassages(t.TempDir(), tl, []readalong.Window{{File: 0, Start: 0, End: 10}}, []bool{false}, words)
	if len(got) != 1 || got[0].Text != "This is Audible." {
		t.Fatalf("passages %+v", got)
	}
}
