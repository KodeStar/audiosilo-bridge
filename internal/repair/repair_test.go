package repair

import (
	"slices"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// --- synthetic transcript builders ------------------------------------------

// tok is one timed token.
type tok struct {
	w          string
	start, end float64
}

// buildTranscript groups tokens into segments of perSeg words each, with each
// segment's Text the space-joined words (leading space, mirroring whisper) and its
// Words carrying the timings. PlainText of the result is the tokens space-joined.
func buildTranscript(chapter, perSeg int, toks []tok) transcript.Transcript {
	var segs []transcript.Segment
	for i := 0; i < len(toks); i += perSeg {
		end := min(i+perSeg, len(toks))
		chunk := toks[i:end]
		var text strings.Builder
		words := make([]transcript.Word, 0, len(chunk))
		for _, tk := range chunk {
			text.WriteString(" ")
			text.WriteString(tk.w)
			words = append(words, transcript.Word{W: tk.w, Start: tk.start, End: tk.end})
		}
		segs = append(segs, transcript.Segment{
			ID:    len(segs),
			Start: chunk[0].start,
			End:   chunk[len(chunk)-1].end,
			Text:  text.String(),
			Words: words,
		})
	}
	return transcript.Transcript{Schema: transcript.Schema, Chapter: chapter, Segments: segs}
}

// loopTokens builds a token stream: n leading narration words (t=0..), then the loop
// phrase repeated reps times, each loop token spanning dt seconds starting at loopT.
func loopTokens(narration int, phrase []string, reps int, loopStart, dt float64) []tok {
	var toks []tok
	t := 0.0
	for i := range narration {
		toks = append(toks, tok{w: "word" + itoa(i), start: t, end: t + 0.3})
		t += 0.3
	}
	t = loopStart
	for range reps {
		for _, w := range phrase {
			toks = append(toks, tok{w: w, start: t, end: t + dt})
			t += dt
		}
	}
	return toks
}

func itoa(i int) string {
	if i == 0 {
		return "a"
	}
	// distinct short lowercase tokens so no accidental 6-gram repeats in narration
	const letters = "abcdefghijklmnopqrstuvwxyz"
	var b strings.Builder
	for i > 0 {
		b.WriteByte(letters[i%26])
		i /= 26
	}
	return b.String()
}

// --- LocateTailRun ----------------------------------------------------------

func TestLocateTailRun_FindsTailCluster(t *testing.T) {
	phrase := []string{"and", "then", "he", "ran", "away", "fast"}
	// 60 narration words, loop repeated 12x starting at t=100, each word 0.05s.
	toks := loopTokens(60, phrase, 12, 100.0, 0.05)
	tr := buildTranscript(3, 8, toks)

	run, ok := LocateTailRun(tr, 200.0)
	if !ok {
		t.Fatal("expected ok=true")
	}
	if !run.Located {
		t.Fatal("expected the loop to be located in the word stream")
	}
	if run.Phrase != strings.Join(phrase, " ") {
		t.Errorf("phrase = %q, want %q", run.Phrase, strings.Join(phrase, " "))
	}
	if run.Count < 10 {
		t.Errorf("count = %d, want >= 10", run.Count)
	}
	// loop_words = tokens from the run start to the end = 12*6 = 72.
	if run.LoopWords != 72 {
		t.Errorf("loop_words = %d, want 72", run.LoopWords)
	}
	if run.LoopStartT != 100.0 {
		t.Errorf("loop_start_t = %v, want 100.0", run.LoopStartT)
	}
	if run.ImpossibleByDuration() {
		// 72 words over 100s is ~0.72 w/s, well under 7.5.
		t.Error("did not expect impossible-by-duration for a slow loop")
	}
}

func TestLocateTailRun_BelowThresholdOrShort(t *testing.T) {
	// Too few tokens: 10 narration words, no loop.
	short := buildTranscript(1, 5, loopTokens(10, nil, 0, 0, 0))
	if _, ok := LocateTailRun(short, 30); ok {
		t.Error("expected ok=false for < 50 tokens")
	}
	// Enough tokens but no 6-gram repeats (all distinct): 60 distinct words.
	distinct := buildTranscript(1, 8, loopTokens(60, nil, 0, 0, 0))
	if _, ok := LocateTailRun(distinct, 30); ok {
		t.Error("expected ok=false when the top 6-gram is below threshold")
	}
}

func TestLocateTailRun_ImpossibleByDuration(t *testing.T) {
	phrase := []string{"do", "do", "do", "do", "do", "do"}
	// 60 narration + a fast crammed loop: 20 reps * 6 = 120 words in ~1.2s.
	toks := loopTokens(60, phrase, 20, 300.0, 0.01)
	tr := buildTranscript(2, 8, toks)
	run, ok := LocateTailRun(tr, 301.5)
	if !ok || !run.Located {
		t.Fatalf("expected located run, ok=%v located=%v", ok, run.Located)
	}
	if !run.ImpossibleByDuration() {
		t.Errorf("expected impossible-by-duration; claimed_wps=%v", run.ClaimedWPS())
	}
}

// --- Adjudicate -------------------------------------------------------------

func adjRun(loopWords int, phrase string) TailRun {
	return TailRun{Chapter: 1, LoopWords: loopWords, Phrase: phrase, Located: true}
}

func TestAdjudicate_Fabricated(t *testing.T) {
	unit := []string{"and", "then", "he", "ran", "away", "fast"}
	chapterText := strings.Repeat("and then he ran away fast ", 8)
	run := adjRun(len(unit)*8, strings.Join(unit, " "))
	// Clip has the real ending, NOT the loop unit.
	adj := Adjudicate(run, chapterText, "he walked to the door and left the room")
	if adj.Verdict != VerdictFabricated {
		t.Errorf("verdict = %s, want FABRICATED (in_clip=%d unit=%q)", adj.Verdict, adj.InClip, adj.Unit)
	}
	if adj.Period != 6 {
		t.Errorf("period = %d, want 6", adj.Period)
	}
	if adj.Unit != "and then he ran away fast" {
		t.Errorf("unit = %q", adj.Unit)
	}
}

func TestAdjudicate_Benign(t *testing.T) {
	unit := []string{"the", "sun", "set", "over", "the", "hills"}
	chapterText := strings.Repeat("the sun set over the hills ", 6)
	run := adjRun(len(unit)*6, strings.Join(unit, " "))
	// The clip carries the real closing line exactly once.
	adj := Adjudicate(run, chapterText, "she smiled and the sun set over the hills at last")
	if adj.Verdict != VerdictBenign {
		t.Errorf("verdict = %s, want BENIGN (in_clip=%d)", adj.Verdict, adj.InClip)
	}
	if adj.InClip != 1 {
		t.Errorf("in_clip = %d, want 1", adj.InClip)
	}
}

func TestAdjudicate_ClipRedegenerated(t *testing.T) {
	unit := []string{"over", "and", "over", "again", "it", "went"}
	chapterText := strings.Repeat("over and over again it went ", 6)
	run := adjRun(len(unit)*6, strings.Join(unit, " "))
	clip := strings.Repeat("over and over again it went ", 4) // the clip looped too
	adj := Adjudicate(run, chapterText, clip)
	if adj.Verdict != VerdictClipRedegenerated {
		t.Errorf("verdict = %s, want CLIP-REDEGENERATED (in_clip=%d)", adj.Verdict, adj.InClip)
	}
	if adj.InClip <= 2 {
		t.Errorf("in_clip = %d, want > 2", adj.InClip)
	}
}

func TestAdjudicate_RotationMatch(t *testing.T) {
	// The run begins mid-phrase, so the recovered unit is a ROTATION of the real
	// sentence; matching must still find it in the clip.
	unit := []string{"ran", "away", "fast", "and", "then", "he"} // rotation of the real line
	chapterText := strings.Repeat("ran away fast and then he ", 6)
	run := adjRun(len(unit)*6, strings.Join(unit, " "))
	// Clip speaks the line in its natural phase.
	adj := Adjudicate(run, chapterText, "and then he ran away fast into the night")
	if adj.Verdict != VerdictBenign {
		t.Errorf("verdict = %s, want BENIGN via rotation (in_clip=%d unit=%q)", adj.Verdict, adj.InClip, adj.Unit)
	}
}

func TestAdjudicate_PhraseFallbackWhenNoPeriod(t *testing.T) {
	// A short non-periodic run: fewer than 4 tokens -> no period -> phrase fallback.
	run := adjRun(3, "closing line here now stop end") // Phrase is the 6-gram
	chapterText := "some narration closing line here"
	adj := Adjudicate(run, chapterText, "unrelated clip text")
	if adj.Period != 0 {
		t.Errorf("period = %d, want 0 (fallback)", adj.Period)
	}
	// Fallback unit = first 3 words of the phrase.
	if adj.Unit != "closing line here" {
		t.Errorf("unit = %q, want %q", adj.Unit, "closing line here")
	}
}

// --- Splice -----------------------------------------------------------------

func TestSplice_KeepsSegmentsBelowClipStart(t *testing.T) {
	tr := transcript.Transcript{
		Schema: transcript.Schema, Chapter: 1,
		Segments: []transcript.Segment{
			{ID: 0, Start: 0, End: 10, Text: " Hello world."},
			{ID: 1, Start: 10, End: 20, Text: " Foo bar."},        // End == clip_start, kept (<=)
			{ID: 2, Start: 20, End: 30, Text: " loop loop loop."}, // End > clip_start, dropped
		},
	}
	text, before, after := Splice(tr, 20.0, "fresh ending here")

	if strings.Contains(text, "loop") {
		t.Errorf("spliced text kept a dropped segment: %q", text)
	}
	if text != "Hello world. Foo bar. fresh ending here" {
		t.Errorf("text = %q", text)
	}
	// before = words of PlainText = "Hello world. Foo bar. loop loop loop." = 7.
	if before != 7 {
		t.Errorf("wordsBefore = %d, want 7", before)
	}
	if after != 7 {
		t.Errorf("wordsAfter = %d, want 7", after)
	}
}

// --- ClipHealthy ------------------------------------------------------------

func TestClipHealthy(t *testing.T) {
	if !ClipHealthy("the quick brown fox jumps over the lazy dog by night") {
		t.Error("expected a clean clip to be healthy")
	}
	if ClipHealthy(strings.Repeat("a b c d e f ", 4)) {
		t.Error("expected a looping clip (6-gram repeated) to be unhealthy")
	}
	if ClipHealthy("the narrator finished the real ending amen amen amen") {
		t.Error("expected a short repeated suffix below 6-gram reach to be unhealthy")
	}
}

// --- buildRepairLine (byte-identical to build_repairs.py) -------------------

func TestBuildRepairLine_MatchesHistoricalFormat(t *testing.T) {
	// Reproduce the HW05 repairs.log ch002 line exactly.
	loopSecs := 1380.658 - 524.6    // 856.058
	claimedWPS := 1069.0 / loopSecs // 1.2487...
	line := buildRepairLine(2, VerdictFabricated, "wait hump", 532, 1069,
		515.7, 1380.658, loopSecs, claimedWPS, 2290, 3257)
	want := "- ch002 [FABRICATED]: spliced clip at 515.7s (+865.0s). loop 'wait hump' x532 claimed 1069w in 856.06s (1.2 w/s). words 2290 -> 3257 (+967)"
	if line != want {
		t.Errorf("line mismatch:\n got %q\nwant %q", line, want)
	}
}

func TestBuildRepairLine_NegativeDelta(t *testing.T) {
	// A BENIGN splice that removes words prints a "-NN" delta.
	line := buildRepairLine(5, VerdictBenign, "what in the hells is going on", 9, 63,
		1049.2, 1049.2+15.3, 7.26, 8.7, 2435, 2376)
	if !strings.Contains(line, "words 2435 -> 2376 (-59)") {
		t.Errorf("missing negative delta: %q", line)
	}
	if !strings.HasPrefix(line, "- ch005 [BENIGN]: spliced clip at 1049.2s (+15.3s).") {
		t.Errorf("unexpected prefix: %q", line)
	}
}

// --- pyRound / pyFloatStr ---------------------------------------------------

func TestPyRoundAndFloatStr(t *testing.T) {
	cases := []struct {
		v    float64
		nd   int
		want string
	}{
		{865.0, 1, "865.0"},
		{515.7, 1, "515.7"},
		{856.058, 2, "856.06"},
		{7.2, 2, "7.2"},
		{1.2487, 1, "1.2"},
		{19.5, 1, "19.5"},
		{2.675, 2, "2.67"}, // half-to-even via float representation, like Python
	}
	for _, c := range cases {
		got := pyFloatStr(pyRound(c.v, c.nd))
		if got != c.want {
			t.Errorf("pyFloatStr(pyRound(%v,%d)) = %q, want %q", c.v, c.nd, got, c.want)
		}
	}
}

// --- AdoptFresh -------------------------------------------------------------

func TestAdoptFresh(t *testing.T) {
	const dur = 600.0                                   // 10 minutes
	orig := AdoptStats{Words: 1500, DurationSec: dur}   // 150 wpm, plausible
	origBad := AdoptStats{Words: 300, DurationSec: dur} // 30 wpm, implausible-low
	cases := []struct {
		name      string
		original  AdoptStats
		fresh     AdoptStats
		wantAdopt bool
	}{
		{"fresh collapsed keep original", orig, AdoptStats{Words: 300, DurationSec: dur}, false},
		{"fresh crammed keep original", orig, AdoptStats{Words: 4000, DurationSec: dur}, false},
		{"fresh fixes bad original", origBad, AdoptStats{Words: 1500, DurationSec: dur}, true},
		{"both plausible fresh longer adopt", orig, AdoptStats{Words: 2000, DurationSec: dur}, true},
		{"both plausible fresh shorter keep", orig, AdoptStats{Words: 1000, DurationSec: dur}, false},
		{"fresh zero duration keep", orig, AdoptStats{Words: 1500, DurationSec: 0}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := AdoptFresh(c.original, c.fresh)
			if d.Adopt != c.wantAdopt {
				t.Errorf("Adopt = %v (%s), want %v", d.Adopt, d.Reason, c.wantAdopt)
			}
			if d.Reason == "" {
				t.Error("expected a non-empty reason")
			}
		})
	}
}

// The read-along's rule adopts the fresh NoContext re-run unless it is clearly
// worse: implausible by word rate, loopier, or it dropped narration (a looped
// original's extra words never count for it). The Call of the Wild's chapter 1
// (3c-1 live run): 5843 words, 2675 of them a "buck" loop, over 25 minutes;
// AdoptFresh kept it (both rates plausible, the loop longer).
func TestAdoptFreshReadalong(t *testing.T) {
	const dur = 1510.0
	cotw := AdoptStats{Words: 5843, LoopWords: 2675, DurationSec: dur}
	clean := AdoptStats{Words: 3400, DurationSec: dur}
	allLoop := AdoptStats{Words: 6000, LoopWords: 5900, DurationSec: dur}
	if d := AdoptFresh(cotw, clean); d.Adopt {
		t.Fatalf("generate's rule now adopts the CotW shape (%s); it must stay as it was", d.Reason)
	}
	for _, c := range []struct {
		name            string
		original, fresh AdoptStats
		wantAdopt       bool
	}{
		{"looped original, clean fresh", cotw, clean, true},
		{"looped original, fresh loops less", cotw, AdoptStats{Words: 3600, LoopWords: 200, DurationSec: dur}, true},
		{"same transcript (an adopted re-run decided again)", clean, clean, true},
		{"loop-free original, fresh longer", clean, AdoptStats{Words: 3500, DurationSec: dur}, true},
		{"almost-all-loop original, plausible fresh", allLoop, AdoptStats{Words: 1800, DurationSec: dur}, true},
		{"looped original, fresh loops as much (a tie)", cotw, AdoptStats{Words: 5900, LoopWords: 2675, DurationSec: dur}, true},
		{"no original transcript, plausible loop-free fresh", AdoptStats{DurationSec: dur}, clean, true},
		{"mostly music, shorter clean reading", AdoptStats{Words: 50, LoopWords: 15, DurationSec: dur}, AdoptStats{Words: 35, DurationSec: dur}, true},
		{"silence, empty readings", AdoptStats{DurationSec: dur}, AdoptStats{DurationSec: dur}, true},
		{"fast-tail original, fresh without the burst", AdoptStats{Words: 3412, LoopWords: 12, DurationSec: dur}, clean, true},
		// Denied: clearly worse.
		{"loop-free original, fresh a little shorter", clean, AdoptStats{Words: 3300, DurationSec: dur}, false},
		{"almost-all-loop original, collapsed fresh", allLoop, AdoptStats{Words: 200, DurationSec: dur}, false},
		{"fresh crammed", cotw, AdoptStats{Words: 8000, DurationSec: dur}, false},
		{"zero duration (no rate to judge)", AdoptStats{Words: 5843, LoopWords: 2675}, AdoptStats{Words: 3400}, true},
		{"empty fresh run", cotw, AdoptStats{DurationSec: dur}, false},
		{"loop-free original, fresh longer but loops", clean, AdoptStats{Words: 3600, LoopWords: 60, DurationSec: dur}, false},
		{"fresh loops more", AdoptStats{Words: 3400, LoopWords: 10, DurationSec: dur}, AdoptStats{Words: 3500, LoopWords: 600, DurationSec: dur}, false},
		{"fresh collapsed", cotw, AdoptStats{Words: 1200, DurationSec: dur}, false},
		{"fresh dropped narration a clean original had", clean, AdoptStats{Words: 2000, DurationSec: dur}, false},
		// A small burst cannot account for a chapter losing a tenth of its words.
		{"fast-tail original, fresh dropped a tenth", AdoptStats{Words: 3412, LoopWords: 12, DurationSec: dur}, AdoptStats{Words: 3100, DurationSec: dur}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := AdoptFreshReadalong(c.original, c.fresh)
			if d.Adopt != c.wantAdopt || d.Reason == "" {
				t.Errorf("Adopt = %v (%q), want %v", d.Adopt, d.Reason, c.wantAdopt)
			}
		})
	}
}

func TestReadalongRepairWithFlaggedWords(t *testing.T) {
	hyphenated := transcript.Transcript{Segments: []transcript.Segment{
		{Text: " The chapter ends."}, {Text: " One-by-one."}, {Text: " One by one."}, {Text: " One by one."},
	}}
	firstReading := transcript.Transcript{Segments: hyphenated.Segments[:2]}
	copies := loopTokens(8, []string{"again"}, 3, 3, 0.2)
	repeated := buildTranscript(1, 1, copies)
	oneCopy := buildTranscript(1, 9, copies[:9])
	tail := buildTranscript(1, 17, loopTokens(17, nil, 0, 0, 0))
	for i := 5; i < 17; i++ {
		tail.Segments[0].Words[i].Start = 5
		tail.Segments[0].Words[i].End = 5.1
	}
	unmatched := transcript.Transcript{Segments: []transcript.Segment{tail.Segments[0]}}
	unmatched.Segments[0].Text += " last line"
	clean := func(words int) transcript.Transcript {
		return buildTranscript(1, words, loopTokens(words, nil, 0, 0, 0))
	}
	// A loop of a 6-word phrase after 324 narration words. A re-run that keeps
	// four copies, under the loop threshold, must not count them as narration.
	phrase := []string{"and", "the", "dogs", "ran", "on", "again"}
	looped := buildTranscript(1, 10, loopTokens(324, phrase, 50, 100, 0.3))
	fourCopies := buildTranscript(1, 10, loopTokens(300, phrase, 4, 100, 0.3))
	sentenceOnce := buildTranscript(1, 10, loopTokens(324, phrase, 1, 100, 0.3))
	// A clean reading whose final twelve timestamps are squeezed. Its tail is
	// filler like a loop: adopted over a loop that replaced narration it read,
	// kept against an original it adds filler to.
	squeezed := func(toks []tok) transcript.Transcript {
		toks = slices.Clone(toks)
		for i := len(toks) - 12; i < len(toks); i++ {
			at := toks[len(toks)-13].end + float64(i-len(toks)+12)*0.01
			toks[i].start, toks[i].end = at, at+0.01
		}
		return buildTranscript(1, 10, toks)
	}
	recovered := squeezed(loopTokens(340, phrase, 1, 110, 0.3))
	sentenceSqueezed := squeezed(loopTokens(324, phrase, 1, 100, 0.3))
	// A re-run with the same fast tail whose text drops two narration words and
	// ends in a full stop its timed words lack, so no suffix matches.
	shortTail := transcript.Transcript{Segments: []transcript.Segment{tail.Segments[0]}}
	shortTail.Segments[0].Text = " " + strings.Join(strings.Fields(tail.Segments[0].Text)[2:], " ") + "."
	// whisper.cpp times punctuation as its own token, so twelve timed entries cover
	// six words. A re-run that drops a repeated line and keeps the same fast tail
	// is measured as the original is.
	cppSeg := func(words []string, at, step float64) transcript.Segment {
		s := transcript.Segment{Start: at}
		for _, w := range words {
			s.Text += " " + w + ","
			s.Words = append(s.Words, transcript.Word{W: " " + w, Start: at, End: at + step}, transcript.Word{W: ",", Start: at + step, End: at + step})
			at += step
		}
		s.End = at
		return s
	}
	var cppSegs []transcript.Segment
	for i := range 10 {
		var line []string
		for j := range 10 {
			line = append(line, "w"+itoa(i*10+j+1))
		}
		cppSegs = append(cppSegs, cppSeg(line, float64(i)*4, 0.4))
	}
	once := cppSeg([]string{"once", "again"}, 40, 0.4)
	cppEnd := cppSeg([]string{"z1", "z2", "z3", "z4"}, 41, 0.4)
	burst := cppSeg([]string{"z5", "z6", "z7", "z8", "z9", "z10"}, 43, 0.01)
	cppEnd.Text, cppEnd.Words, cppEnd.End = cppEnd.Text+burst.Text, append(cppEnd.Words, burst.Words...), burst.End
	cppRepeated := transcript.Transcript{Segments: append(slices.Clone(cppSegs), once, once, once, cppEnd)}
	cppRepaired := transcript.Transcript{Segments: append(slices.Clone(cppSegs), once, cppEnd)}
	for _, tc := range []struct {
		name     string
		original transcript.Transcript
		duration float64
		fresh    transcript.Transcript
		want     bool
	}{
		{"normalized repeats with different word breaks", hyphenated, 3, firstReading, true},
		{"repeated segments removed", repeated, 6, oneCopy, true},
		{"repeated segments and one narration word lost", repeated, 6, clean(8), false},
		{"music with a repeated line", repeated, 9, oneCopy, true},
		{"music with a fast tail", tail, 12, clean(5), true},
		{"new fast tail with unmatched timings", repeated, 12, unmatched, false},
		{"fast tail and one narration word lost", tail, 12, clean(4), false},
		{"silence between words, one narration word lost", repeated, 60, clean(8), false},
		{"unknown duration, clean repeat repair", repeated, 0, oneCopy, true},
		{"unknown duration, one narration word lost", repeated, 0, clean(8), false},
		{"loop kept under the threshold covers a dropped sentence", looped, 190, fourCopies, false},
		{"loop gone, its sentence read once", looped, 190, sentenceOnce, true},
		{"unmatched fast tail covers dropped words", tail, 12, shortTail, false},
		{"whisper.cpp tokens, same fast tail, repeated line removed", cppRepeated, 60, cppRepaired, true},
		{"loop gone, its narration read, final timestamps squeezed", looped, 190, recovered, true},
		{"loop-free original, same reading with squeezed final timestamps", sentenceOnce, 190, sentenceSqueezed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original, fresh := ReadalongStats(tc.original, tc.fresh, tc.duration)
			if d := AdoptFreshReadalong(original, fresh); d.Adopt != tc.want {
				t.Errorf("adopt = %v (%s), want %v", d.Adopt, d.Reason, tc.want)
			}
		})
	}
}

// Adoption edges (bridge#165), each with the worse re-run the same evidence must
// still keep out. Chapters are ten minutes long.
func TestReadalongAdoptionEdges(t *testing.T) {
	const dur = 600.0
	// prose is n distinct words read at wps words a second from start, ten a segment.
	prose := func(prefix string, n int, start, wps float64) []transcript.Segment {
		toks := make([]tok, n)
		for i := range toks {
			at := start + float64(i)/wps
			toks[i] = tok{w: prefix + itoa(i), start: at, end: at + 1/wps}
		}
		return buildTranscript(1, 10, toks).Segments
	}
	line := func(text string, start, length float64) transcript.Segment {
		return transcript.Segment{Start: start, End: start + length, Text: text}
	}
	tr := func(parts ...[]transcript.Segment) transcript.Transcript {
		return transcript.Transcript{Schema: transcript.Schema, Segments: slices.Concat(parts...)}
	}
	segs := func(s ...transcript.Segment) []transcript.Segment { return s }
	no := segs(line(" No.", 570, 1), line(" No.", 571, 1), line(" No.", 572, 1))
	run := segs(line(" Run!", 580, 1), line(" Run!", 581, 1), line(" Run!", 582, 1))
	loop := func(reps int, start, length float64) []transcript.Segment {
		return segs(line(strings.Repeat(" and the dogs ran on again", reps), start, length))
	}
	squeezed := prose("z", 17, 590, 20)
	passage := segs(line(transcript.PlainText(tr(prose("q", 150, 0, 2.5))), 310, 60))

	collapsed := tr(prose("w", 200, 0, 2.5)) // 20 words a minute over the chapter
	full := prose("w", 1400, 0, 2.5)         // 140
	narrated := tr(prose("w", 800, 0, 1.5))  // 80

	credit := prose("c", 40, 0, 2.5)
	crammed := tr(credit, loop(140, 300, 20))    // 840 loop words in 20 s of music
	stretched := tr(credit, loop(140, 100, 480)) // the same words over eight minutes
	slow := tr(prose("w", 660, 0, 1.2))          // 66 words a minute

	for _, tc := range []struct {
		name            string
		original, fresh transcript.Transcript
		duration        float64
		want            bool
	}{
		// A collapsed original with no findings.
		{"collapse, full re-run with one repeated line", collapsed, tr(full, no), dur, true},
		{"no original, full re-run with one repeated line", tr(), tr(full, no), dur, false},
		{"one-word original, full re-run with one repeated line", tr(segs(line(" you", 0, 1))), tr(full, no), dur, false},
		{"collapse, some of its words decoded otherwise", tr(prose("w", 120, 0, 2.5), prose("v", 80, 48, 2.5)), tr(full, no), dur, true},
		{"credits over music, other words with one repeated line", tr(credit), tr(prose("h", 750, 0, 2.5), no), dur, false},
		{"original just under narration rate, other words with one repeated line", tr(prose("r", 690, 0, 1.2)), tr(prose("h", 750, 0, 2.5), no), dur, false},
		{"original at narration rate, re-run with one repeated line", narrated, tr(full, no), dur, false},
		{"collapse, re-run with two repeated lines", collapsed, tr(full, no, run), dur, false},
		{"collapse, re-run with a loop", collapsed, tr(full, loop(5, 560, 30)), dur, false},
		{"collapse, re-run with a repeated line and a fast tail", collapsed, tr(prose("w", 1300, 0, 2.5), no, squeezed), dur, false},
		{"collapse, re-run at narration rate only with its filler", collapsed, tr(prose("w", 690, 0, 1.2), segs(
			line(" the night was very cold", 576, 4), line(" the night was very cold", 580, 4),
			line(" the night was very cold", 584, 4), line(" the night was very cold", 588, 4))), dur, false},
		{"collapse, re-run with a whole passage repeated", collapsed, tr(prose("w", 750, 0, 2.5), passage, passage, passage, passage), dur, false},
		{"collapse, re-run with one repeated line that is crammed", collapsed, tr(prose("w", 3100, 0, 5.6), prose("t", 20, 558, 2), no), dur, false},
		{"collapse, one repeated line, unknown duration", collapsed, tr(full, no), 0, false},

		// A loop crammed into one segment over music.
		{"music under a crammed loop, sparse re-run", crammed, tr(credit), dur, true},
		{"music under a crammed loop, other words", crammed, tr(prose("h", 40, 0, 2.5)), dur, false},
		{"music under a crammed loop, a few words decoded otherwise", crammed, tr(prose("c", 34, 0, 2.5), prose("h", 6, 14, 2.5)), dur, true},
		{"music under a crammed loop, one credit word lost", crammed, tr(prose("c", 39, 0, 2.5)), dur, false},
		{"music under a crammed loop, empty re-run", tr(loop(140, 300, 20)), tr(), dur, false},
		{"one word and a crammed loop, one-word re-run", tr(segs(line(" you", 0, 1)), loop(140, 300, 20)), tr(segs(line(" you", 0, 1))), dur, false},
		{"all crammed loop, one-word re-run", tr(loop(140, 300, 20)), tr(segs(line(" you", 0, 1))), dur, false},
		{"loop over minutes that may be narration, collapsed re-run", stretched, tr(credit), dur, false},
		{"loop over minutes that may be narration, re-run collapsed under a crammed loop", stretched, tr(credit, loop(120, 300, 20)), dur, false},
		{"loop over minutes that may be narration, re-run collapsed under a repeated passage", stretched, tr(credit, passage, passage, passage, passage, passage), dur, false},

		// An unknown duration is measured by the transcripts' own times.
		{"unknown duration, crammed re-run", narrated, tr(prose("h", 3300, 0, 6), prose("t", 20, 560, 2)), 0, false},
		{"unknown duration, longer reading", slow, tr(full), 0, true},
		{"unknown duration, re-run collapsed under a loop", stretched, tr(credit), 0, false},
		{"unknown duration, crammed loop over music, sparse re-run", tr(credit, loop(140, 300, 20), segs(line(" end", 599, 1))), tr(credit, segs(line(" end", 599, 1))), 0, true},
		{"unknown duration and no times, counts decide", tr(segs(line(" a b c", 0, 0))), tr(segs(line(" a b c d", 0, 0))), 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original, fresh := ReadalongStats(tc.original, tc.fresh, tc.duration)
			if d := AdoptFreshReadalong(original, fresh); d.Adopt != tc.want {
				t.Errorf("adopt = %v (%s), want %v\noriginal %+v\nfresh %+v", d.Adopt, d.Reason, tc.want, original, fresh)
			}
		})
	}
}
