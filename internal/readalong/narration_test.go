package readalong

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/narration"
)

// narrated builds a narration EPUB and reads it back as the job does.
func narrated(t *testing.T, b narration.Book) (*Text, []NarratedSentence) {
	t.Helper()
	raw, ss, err := narration.Build(b)
	if err != nil {
		t.Fatal(err)
	}
	e, err := ReadEPUB(raw)
	if err != nil {
		t.Fatal(err)
	}
	text, err := LoadText(e)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]NarratedSentence, len(ss))
	for k, s := range ss {
		out[k] = NarratedSentence{Section: s.Section, Text: s.Text, T0: s.T0, T1: s.T1, Kind: NarratedKind(s.Kind)}
	}
	return text, out
}

func narrationBook() narration.Book {
	var ws []narration.Word
	add := func(t float64, text string) {
		for _, w := range strings.Fields(text) {
			ws = append(ws, narration.Word{W: w, Start: t, End: t + 0.25})
			t += 0.3
		}
	}
	add(0, `Chapter One. "Chapter One" is what it says & more.`)
	add(5, "The heading's words again: One.")
	add(20, "Chapter Two. Morning came, café and all.")
	add(60, "The end.")
	return narration.Book{Title: "Book", Language: "en", Chapters: []narration.Chapter{{Title: "One", Start: 0}, {Title: "Chapter Two", Start: 20}},
		Words: ws, Passages: []narration.Passage{{Start: 40, End: 50, Text: "Text with no times. Twice."}}}
}

// Every sentence of a narration EPUB is found in order (a heading's words said
// again aren't taken for the heading), and every span's and gap's CFI, from the
// same epubcfi port as an aligned map's, resolves to its sentence.
func TestFromNarration(t *testing.T) {
	text, ss := narrated(t, narrationBook())
	res, err := FromNarration(text, ss)
	if err != nil {
		t.Fatal(err)
	}
	if res.Sentences != 8 || res.AlignedSentences != 6 || len(res.Sections) != 2 {
		t.Fatalf("result %+v", res)
	}
	var want []string
	for _, s := range ss {
		if s.Kind != NarratedHeading {
			want = append(want, s.Text)
		}
	}
	var got []string
	secs := text.Sections()
	for k, sec := range res.Sections {
		var found []Gap // spans and gaps by where they start
		for _, sp := range sec.Spans {
			found = append(found, Gap{sp.Start, sp.End})
			cfi, err := text.CFI(sec.Index, sp.Start, sp.End)
			if err != nil {
				t.Fatal(err)
			}
			if r, err := text.Resolve(sec.Index, cfi); err != nil || r != string(secs[k].Text[sp.Start:sp.End]) {
				t.Fatalf("%s resolves to %q, %v", cfi, r, err)
			}
		}
		found = append(found, sec.Gaps...)
		slices.SortFunc(found, func(a, b Gap) int { return a.Start - b.Start })
		for _, f := range found {
			got = append(got, string(secs[k].Text[f.Start:f.End]))
		}
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("found %q\nwant  %q", got, want)
	}
	// The heading isn't a span: the first span starts after it.
	if first := res.Sections[0].Spans[0]; string(secs[0].Text[first.Start:first.End]) != "Chapter One." || first.Start < len("One") {
		t.Fatalf("first span %+v", first)
	}
	tl, err := Compose(StyleMarkers, []ManifestChapter{{Chapter: 1}}, []AudioFile{{Path: "b.m4b", Duration: 70}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := Build(res, text, tl, "Book.readalong.epub", Generator{Version: "0.9.0", ASR: "large-v3", Now: time.Unix(0, 0)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.Ebook.File != "Book.readalong.epub" || m.Ebook.SHA256 != text.EPUB.SHA256 || m.Spans() != 6 || len(m.Sections[1].Gaps) != 2 {
		t.Fatalf("map %+v", m)
	}
	for _, sec := range m.Sections {
		for _, sp := range sec.Spans {
			if !strings.HasPrefix(sp.CFI, "epubcfi(/6/") {
				t.Fatalf("span CFI %s", sp.CFI)
			}
		}
	}
}

// A sentence that isn't in its section's text is the builder's bug: an error, not
// a map.
func TestFromNarrationMissingSentence(t *testing.T) {
	text, ss := narrated(t, narrationBook())
	ss = append(ss, NarratedSentence{Section: 1, Text: "Never written.", T0: 61, T1: 62})
	if _, err := FromNarration(text, ss); err == nil {
		t.Fatal("a missing sentence was taken")
	}
	if _, err := FromNarration(text, []NarratedSentence{{Section: 5, Text: "x"}}); err == nil {
		t.Fatal("a section out of range was taken")
	}
}

// LoopWindows merges touching windows in a file and splits one over 600 s.
func TestLoopWindows(t *testing.T) {
	got := LoopWindows([]Window{{File: 0, Start: 100, End: 400}, {File: 0, Start: 400, End: 800}, {File: 1, Start: 0, End: 10},
		{File: 0, Start: 10, End: 20}})
	want := []Window{{File: 0, Start: 10, End: 20}, {File: 0, Start: 100, End: 450}, {File: 0, Start: 450, End: 800},
		{File: 1, Start: 0, End: 10}}
	if len(got) != len(want) {
		t.Fatalf("windows %+v", got)
	}
	for k := range want {
		if got[k] != want[k] {
			t.Fatalf("windows %+v, want %+v", got, want)
		}
	}
}
