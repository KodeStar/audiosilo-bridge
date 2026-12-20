package readalong

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/epubcfi"
	"github.com/kodestar/audiosilo-bridge/internal/narration"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// narrated builds a narration EPUB and reads it back as the job does.
func narrated(t *testing.T, b narration.Book) (*Text, []narration.Sentence) {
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
	return text, ss
}

func narrationBook() narration.Book {
	var ws []narration.Word
	add := func(t float64, text string) {
		for _, w := range strings.Fields(text) {
			ws = append(ws, narration.Word{W: " " + w, Start: t, End: t + 0.25})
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
		if s.Kind != narration.Heading {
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

// The map and the EPUB hold the same list: every span and gap of the map, in text
// order, is one of the file's sentence spans (the same ids, in the file's order),
// its CFI from the first character inside that element to the last, reading its
// text. Sentences said twice, quotes, characters of two UTF-16 units, a paragraph
// of one sentence and sentences with no times included.
func TestNarrationMapIsTheSentenceSpans(t *testing.T) {
	b := narrationBook()
	at := 70.0
	for _, w := range strings.Fields("The end. The end. “Don’t,” she said\u2014‘not 𝄞 <now>’ & so on. The end.") {
		b.Words = append(b.Words, narration.Word{W: " " + w, Start: at, End: at + 0.25})
		at += 0.3
	}
	text, ss := narrated(t, b)
	res, err := FromNarration(text, ss)
	if err != nil {
		t.Fatal(err)
	}
	tl, err := Compose(StyleMarkers, []ManifestChapter{{Chapter: 1}}, []AudioFile{{Path: "b.m4b", Duration: 90}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := Build(res, text, tl, "readalong.epub", Generator{Version: "0.9.0", ASR: "large-v3", Now: time.Unix(0, 0)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var want, inFile, inMap []string
	for _, s := range ss {
		if s.Kind != narration.Heading {
			want = append(want, s.ID+" "+s.Text)
		}
	}
	for k, sec := range m.Sections {
		doc, err := text.EPUB.Document(text.EPUB.Spine[k])
		if err != nil {
			t.Fatal(err)
		}
		for _, el := range doc.ElementsByName("span") {
			if len(el.Children) != 1 {
				t.Fatalf("%s holds %d nodes", el.ID(), len(el.Children))
			}
			inFile = append(inFile, el.ID()+" "+el.Children[0].Data)
		}
		var cfis []string
		for _, sp := range sec.Spans {
			cfis = append(cfis, sp.CFI)
		}
		for _, g := range sec.Gaps {
			cfis = append(cfis, g.CFI)
		}
		slices.SortFunc(cfis, func(a, b string) int {
			c, err := epubcfi.CompareStrings(a, b)
			if err != nil {
				t.Fatal(err)
			}
			return c
		})
		for _, cfi := range cfis {
			r, err := epubcfi.Resolve(doc, cfi)
			if err != nil {
				t.Fatalf("%s: %v", cfi, err)
			}
			n := r.Start.Node
			if n.Type != epubcfi.TextNode || r.End.Node != n || r.Start.Offset != 0 || r.End.Offset != n.Len16() {
				t.Fatalf("%s isn't the whole of one text: %+v", cfi, r)
			}
			if id := n.Parent.ID(); !strings.Contains(cfi, "["+id+"]") {
				t.Fatalf("%s lies in the element %q", cfi, id)
			}
			inMap = append(inMap, n.Parent.ID()+" "+r.Text(doc))
		}
	}
	if len(want) != 12 || strings.Join(inFile, "|") != strings.Join(want, "|") {
		t.Fatalf("the file's spans %q\nwant             %q", inFile, want)
	}
	if strings.Join(inMap, "|") != strings.Join(want, "|") {
		t.Fatalf("the map's sentences %q\nwant                %q", inMap, want)
	}
}

// A sentence that isn't in its section's text is the builder's bug: an error, not
// a map.
func TestFromNarrationMissingSentence(t *testing.T) {
	text, ss := narrated(t, narrationBook())
	ss = append(ss, narration.Sentence{Section: 1, Text: "Never written.", T0: 61, T1: 62})
	if _, err := FromNarration(text, ss); err == nil {
		t.Fatal("a missing sentence was taken")
	}
	if _, err := FromNarration(text, []narration.Sentence{{Section: 5, Text: "x"}}); err == nil {
		t.Fatal("a section out of range was taken")
	}
}

// transcriptWords are a raw transcript's words as the narration job reads them:
// normalized and, when held, written to transcripts-json/ and read back (a held
// transcript, made again).
func transcriptWords(t *testing.T, rawFile string, held bool) []narration.Word {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", rawFile)) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	tr, err := transcript.Normalize(raw, transcript.Meta{Chapter: 1})
	if err != nil {
		t.Fatal(err)
	}
	if held {
		dir := filepath.Join(t.TempDir(), transcript.JSONDir)
		if err := transcript.WriteNormalized(dir, tr); err != nil {
			t.Fatal(err)
		}
		if tr, err = transcript.ReadNormalized(dir, 1); err != nil {
			t.Fatal(err)
		}
	}
	var ws []narration.Word
	for _, s := range tr.Segments {
		for _, w := range s.Words {
			ws = append(ws, narration.Word{W: w.W, Start: w.Start, End: w.End})
		}
	}
	return ws
}

// The narration EPUB reads as prose whatever the ASR (bridge#191): whisper.cpp's
// sub-word tokens are words again ("A"+"udible", "didn"+"'t", "Re"+"acher"), its
// punctuation tokens sit on the word before them, mlx-whisper's "-seven" and
// ".org" join theirs; the map's spans are that same text, and a held transcript
// (stored, read back) makes the same bytes as the fresh one.
func TestFromNarrationJoinsTokens(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"whispercpp-tokens.raw.json", []string{"This is Audible.", "His coat had real thread whiskers, and he didn't know.",
			`Jack Reacher said, "Hello."`, "A stick-out handle."}},
		{"mlx-joins.raw.json", []string{"The price was eighty-seven cents.", "Read it at LibriVox.org.", "She stood at the pier-glass."}},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			b := narration.Book{Title: "Book", Language: "en", Words: transcriptWords(t, tc.raw, true)}
			text, ss := narrated(t, b)
			res, err := FromNarration(text, ss)
			if err != nil {
				t.Fatal(err)
			}
			body := text.Sections()[0].Text
			var got []string
			for _, sp := range res.Sections[0].Spans {
				s := string(body[sp.Start:sp.End])
				got = append(got, s)
				if n := len(strings.Fields(s)); sp.Tokens != n || sp.Matched != n {
					t.Errorf("span %q counts %d/%d words, want %d", s, sp.Matched, sp.Tokens, n)
				}
			}
			if strings.Join(got, "|") != strings.Join(tc.want, "|") {
				t.Fatalf("spans %q\nwant  %q", got, tc.want)
			}
			if w := strings.Join(tc.want, " "); !strings.Contains(string(body), w) {
				t.Fatalf("the section's text %q lacks %q", string(body), w)
			}
			fresh, _, err := narration.Build(narration.Book{Title: "Book", Language: "en", Words: transcriptWords(t, tc.raw, false)})
			if err != nil {
				t.Fatal(err)
			}
			if sum := sha256.Sum256(fresh); hex.EncodeToString(sum[:]) != text.EPUB.SHA256 {
				t.Fatal("the held transcript made different bytes from the fresh one")
			}
		})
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
