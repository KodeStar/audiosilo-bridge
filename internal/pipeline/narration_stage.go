package pipeline

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/audio"
	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/narration"
	"github.com/kodestar/audiosilo-bridge/internal/readalong"
	"github.com/kodestar/audiosilo-bridge/internal/scheduler"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// --- readalong_aligning for a book with no ebook (Phase 3d) ---
//
// The ebook is made from the narration (internal/narration): the transcript's
// words laid out as the book's chapters, so the map comes straight from their
// times (readalong.FromNarration), with no alignment pass. Only the loops are
// healed (the transcript check's and the tail verdicts' windows, transcribed
// again without context); a chapter one of them touched that the heal didn't
// clear is given as its repaired plain text instead, with no times (map gaps, no
// highlight), rather than as words that repeat.

// narrationRun is what the stage's shared front half found.
type narrationRun struct {
	req      ReadalongRequest
	manifest audio.Manifest
	tl       readalong.Timeline
	words    map[int][]readalong.Word
	loops    []readalong.Window
	lost     []int
	prov     asrProvenance
	rep      ReadalongReport
	start    time.Time
	ffmpeg   string
}

// narrationAlign makes the EPUB and its map from the narration.
func (e *Executor) narrationAlign(ctx context.Context, book store.Book, r scheduler.StageReport, n narrationRun) (scheduler.StageResult, error) {
	tl, rep := n.tl, n.rep
	loops, err := withTailVerdicts(book.WorkDir, tl, n.loops)
	if err != nil {
		return scheduler.StageResult{}, err
	}
	wins := readalong.LoopWindows(loops)
	patches, healed, err := e.healWindows(ctx, book, r, tl, wins, n.ffmpeg)
	if err != nil {
		return scheduler.StageResult{}, err
	}
	rep.recordHeal(loops, wins)

	bookWords := tl.BookWords(n.words, patches)
	if err := writeReadalongWords(book.WorkDir, bookWords); err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: write the words: %w", err)
	}
	in := narration.Book{Title: n.req.Narration.Title, Authors: n.req.Narration.Authors, Narrators: n.req.Narration.Narrators,
		Language: n.prov.Language, Chapters: narrationChapters(n.req.Narration.Chapters, n.manifest, tl)}
	in.Words = make([]narration.Word, len(bookWords))
	for k, w := range bookWords {
		in.Words[k] = narration.Word{W: w.W, Start: w.Start, End: w.End}
	}
	in.Passages = unhealedPassages(book.WorkDir, tl, wins, healed, n.words)
	raw, sentences, err := narration.Build(in)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: %w", err)
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(book.WorkDir, readalong.NarrationPath), raw, 0o644); err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: write the ebook: %w", err)
	}
	epub, err := readalong.ReadEPUB(raw)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: read the ebook made from the narration: %w", err)
	}
	text, err := readalong.LoadText(epub)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: read the ebook made from the narration: %w", err)
	}
	rep.EbookSHA256 = epub.SHA256
	res, err := readalong.FromNarration(text, sentences)
	if err != nil {
		return scheduler.StageResult{}, fmt.Errorf("readalong_aligning: %w", err)
	}
	rep.FirstPassCoverage = readalong.TextCoverage(res, tl, n.lost)
	if err := snapOnsets(ctx, book, r, &res, tl, n.ffmpeg, &rep); err != nil {
		return scheduler.StageResult{}, err
	}
	return e.finishAlign(ctx, book, r, n.prov, n.req.Version, res, text, tl, n.req.Narration.File, n.lost, rep, n.start)
}

// narrationChapters are the EPUB's sections: the server's chapters, else the
// manifest's (its title, else its marker's, else none: the builder's "Part N"),
// placed on the whole-book timeline.
func narrationChapters(server []NarrationChapter, m audio.Manifest, tl readalong.Timeline) []narration.Chapter {
	var out []narration.Chapter
	if len(server) > 0 {
		for _, c := range server {
			out = append(out, narration.Chapter{Title: c.Title, Start: c.Start})
		}
		return out
	}
	for _, c := range m.Chapters {
		k := slices.IndexFunc(tl.Chapters, func(p readalong.PlacedChapter) bool { return p.Chapter == c.Chapter })
		if k < 0 {
			continue
		}
		out = append(out, narration.Chapter{Title: cmp.Or(strings.TrimSpace(c.Title), strings.TrimSpace(c.MarkerTitle)), Start: tl.Chapters[k].Offset})
	}
	return out
}

// unhealedPassages are the chapters a heal window touched that the heal didn't
// clear (a window heard as nothing, or still looping), each as its plain text
// (transcripts-repaired/, else transcripts-text/, else its words) over its span on
// the whole-book timeline.
func unhealedPassages(workDir string, tl readalong.Timeline, wins []readalong.Window, healed []bool, words map[int][]readalong.Word) []narration.Passage {
	bad := map[int]bool{}
	for k, w := range wins {
		if healed[k] {
			continue
		}
		for _, p := range tl.Parts(w) {
			bad[p.Chapter] = true
		}
	}
	var out []narration.Passage
	for _, c := range tl.Chapters {
		if !bad[c.Chapter] {
			continue
		}
		text := ""
		if p, ok := transcript.ChapterTextPath(workDir, c.Chapter); ok {
			if raw, err := os.ReadFile(p); err == nil { //nolint:gosec // the book's work dir
				text = string(raw)
			}
		}
		if strings.TrimSpace(text) == "" {
			// The words joined as the narration's text joins them: whisper.cpp's
			// pieces of a word come back together.
			ws := make([]narration.Word, len(words[c.Chapter]))
			for k, w := range words[c.Chapter] {
				ws[k] = narration.Word{W: w.W, Start: w.Start, End: w.End}
			}
			text = narration.JoinedText(ws)
		}
		out = append(out, narration.Passage{Start: c.Offset, End: c.Offset + (c.End - c.Start), Text: text})
	}
	return out
}
