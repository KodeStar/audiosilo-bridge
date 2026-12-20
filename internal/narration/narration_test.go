package narration

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

// words lays text out as words a quarter second each, gap seconds apart, from t.
func words(t, gap float64, text string) []Word {
	var out []Word
	for _, w := range strings.Fields(text) {
		out = append(out, Word{W: " " + w, Start: t, End: t + 0.25})
		t += 0.25 + gap
	}
	return out
}

// fixture is a small book: two chapters, a pause-ended sentence, a paragraph
// break, a passage, characters to escape and a decomposed accent.
func fixture() Book {
	var ws []Word
	ws = append(ws, words(0, 0.05, `Chapter one. It was a "dark" & stormy night!`)...)
	ws = append(ws, words(5, 0.05, "The rain fell")...) // a new paragraph (2.35 s after two sentences); ends at a 2 s pause
	ws = append(ws, words(8, 0.05, "on the cafe\u0301 <roof>. Then quiet.")...)
	ws = append(ws, words(20, 0.05, "Chapter two. Morning came.")...)
	ws = append(ws, words(40, 0.05, "these words are inside the passage")...)
	ws = append(ws, words(60, 0.05, "The end.")...)
	return Book{Title: "The Book", Authors: []string{"An Author"}, Narrators: []string{"A Reader"}, Language: "en",
		Chapters: []Chapter{{Title: "One", Start: 0}, {Title: "Two", Start: 20}},
		Words:    ws,
		Passages: []Passage{{Start: 39, End: 50, Text: "A looped bit, said once. It goes on.\n\nA second paragraph."}}}
}

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// The same narration is the same bytes, build after build; the fixture's digest
// is pinned so a change to the layout or the packing is a deliberate one.
func TestDeterministic(t *testing.T) {
	a, _, err := Build(fixture())
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := Build(fixture())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("two builds differ")
	}
	const golden = "102404bcf891ef43423f859db7698efa77eb4ec7c0b9741bce75f3348d7a5cfd"
	if got := sum(a); got != golden {
		t.Fatalf("sha256 = %s, want %s", got, golden)
	}
}

// mimetype is the first entry, stored, with no extra field; every entry is stored
// with the fixed time and no data descriptor.
func TestZipLayout(t *testing.T) {
	raw, _, err := Build(fixture())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw[30:], []byte("mimetypeapplication/epub+zip")) {
		t.Fatalf("the archive doesn't open with a stored mimetype: %q", raw[:60])
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"mimetype", "META-INF/container.xml", "OEBPS/content.opf", "OEBPS/nav.xhtml", "OEBPS/style.css",
		"OEBPS/text/c0001.xhtml", "OEBPS/text/c0002.xhtml"}
	if len(zr.File) != len(want) {
		t.Fatalf("%d entries", len(zr.File))
	}
	for k, f := range zr.File {
		if f.Name != want[k] || f.Method != zip.Store || len(f.Extra) != 0 || f.Flags != 0 || f.ModifiedDate != dosDate1980 ||
			f.ModifiedTime != 0 || f.Mode().Perm() != 0o644 || f.Comment != "" {
			t.Errorf("entry %d = %s method %d extra %d flags %x date %d mode %v", k, f.Name, f.Method, len(f.Extra), f.Flags,
				f.ModifiedDate, f.Mode())
		}
	}
	opf := read(t, zr, "OEBPS/content.opf")
	for _, s := range []string{`<dc:identifier id="bookid">urn:audiosilo:narration:`, "<dc:language>en</dc:language>",
		"<dc:creator>An Author</dc:creator>", "<dc:contributor>A Reader</dc:contributor>",
		`<meta property="dcterms:modified">2000-01-01T00:00:00Z</meta>`,
		`<meta name="generator" content="AudioSilo Bridge, from the narration"/>`, `properties="nav"`} {
		if !strings.Contains(opf, s) {
			t.Errorf("content.opf lacks %s:\n%s", s, opf)
		}
	}
	if nav := read(t, zr, "OEBPS/nav.xhtml"); !strings.Contains(nav, `<a href="text/c0002.xhtml">Two</a>`) {
		t.Errorf("nav.xhtml:\n%s", nav)
	}
}

func read(t *testing.T, zr *zip.Reader, name string) string {
	t.Helper()
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rc.Close() }()
			var b bytes.Buffer
			_, _ = b.ReadFrom(rc)
			return b.String()
		}
	}
	t.Fatalf("no %s", name)
	return ""
}

// The layout: headings, sentences cut at punctuation and at a 2 s pause, a
// paragraph broken after a 1 s pause once it holds two sentences, the passage in
// place of its words, paragraphs at its blank line, text NFC and escaped. (The
// 2 s pause after "The rain fell" ends that sentence but not its paragraph: it
// holds one sentence of three words.)
func TestLayout(t *testing.T) {
	raw, ss, err := Build(fixture())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range ss {
		got = append(got, fmt.Sprintf("%d %d %s", s.Section, s.Kind, s.Text))
	}
	want := []string{
		"0 2 One",
		"0 0 Chapter one.", `0 0 It was a "dark" & stormy night!`, "0 0 The rain fell", "0 0 on the café <roof>.", "0 0 Then quiet.",
		"1 2 Two",
		"1 0 Chapter two.", "1 0 Morning came.",
		"1 1 A looped bit, said once.", "1 1 It goes on.", "1 1 A second paragraph.",
		"1 0 The end.",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sentences:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if ss[1].T0 != 0 || ss[1].T1 != 0.55 {
		t.Fatalf("the first sentence's times = %v..%v", ss[1].T0, ss[1].T1)
	}
	zr, _ := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	c1 := read(t, zr, "OEBPS/text/c0001.xhtml")
	for _, s := range []string{"<h1>One</h1>",
		`<p><span id="as-1">Chapter one.</span> <span id="as-2">It was a &quot;dark&quot; &amp; stormy night!</span></p>`,
		`<p><span id="as-3">The rain fell</span> <span id="as-4">on the café &lt;roof&gt;.</span> <span id="as-5">Then quiet.</span></p>`, `lang="en" xml:lang="en"`} {
		if !strings.Contains(c1, s) {
			t.Errorf("c0001 lacks %s:\n%s", s, c1)
		}
	}
	c2 := read(t, zr, "OEBPS/text/c0002.xhtml")
	if !strings.Contains(c2, `<p><span id="as-3">A looped bit, said once.</span> <span id="as-4">It goes on.</span></p>
<p><span id="as-5">A second paragraph.</span></p>
<p><span id="as-6">The end.</span></p>`) ||
		strings.Contains(c2, "inside the passage") {
		t.Errorf("c0002:\n%s", c2)
	}
}

// spansOf are the spans of an XHTML document, "id text" each, parsed strictly: a
// document that isn't well-formed XML, an id said twice, a span that holds an
// element, or text of a paragraph outside a span fails the test.
func spansOf(t *testing.T, doc string) []string {
	t.Helper()
	seen := map[string]bool{}
	d := xml.NewDecoder(strings.NewReader(doc))
	var out []string
	inP, inSpan := false, false
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("not well-formed: %v\n%s", err, doc)
		}
		switch v := tok.(type) {
		case xml.StartElement:
			if inSpan {
				t.Fatalf("<%s> inside a sentence:\n%s", v.Name.Local, doc)
			}
			inP = inP || v.Name.Local == "p"
			inSpan = v.Name.Local == "span"
			id := ""
			for _, a := range v.Attr {
				if a.Name.Local == "id" {
					id = a.Value
				}
			}
			if id != "" && seen[id] {
				t.Fatalf("the id %s is said twice", id)
			}
			seen[id] = true
			if inSpan {
				out = append(out, id+" ")
			}
		case xml.EndElement:
			inSpan = false
			inP = inP && v.Name.Local != "p"
		case xml.CharData:
			if inSpan {
				out[len(out)-1] += string(v)
			} else if inP && string(v) != " " {
				t.Fatalf("%q is in a paragraph and in no sentence:\n%s", v, doc)
			}
		}
	}
}

// Every sentence Build returns, spoken or with no times, is one span of the EPUB
// with its id and its text, in order and nothing else; a heading is none. The ids
// count from 1 in each chapter's file, over its paragraphs and a passage, and the
// documents stay well-formed whatever the words hold.
func TestSentenceSpans(t *testing.T) {
	b := fixture()
	b.Words = append(b.Words, words(70, 0.05, "“Don’t,” she said\u2014‘not <now>’ & 'never' ]]> \"so\". The end. The end.")...)
	// A sentence read over a chapter's start is cut there, its halves a span each.
	b.Chapters = append(b.Chapters, Chapter{Title: `A "third" <chapter> & more`, Start: 80})
	b.Words = append(b.Words, words(79.6, 0.05, "This one runs over the edge. Last.")...)
	raw, ss, err := Build(b)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	var got, want []string
	for k := range 3 {
		for _, s := range spansOf(t, read(t, zr, "OEBPS/"+sectionName(k))) {
			got = append(got, fmt.Sprintf("%d %s", k, s))
		}
	}
	n := 0 // the section's sentences so far
	for _, s := range ss {
		if s.Kind == Heading {
			n = 0
			if s.ID != "" {
				t.Fatalf("the heading %q has the id %s", s.Text, s.ID)
			}
			continue
		}
		n++
		want = append(want, fmt.Sprintf("%d %s %s", s.Section, s.ID, s.Text))
		if s.ID != fmt.Sprintf("as-%d", n) {
			t.Fatalf("sentence %d of section %d has the id %q", n, s.Section, s.ID)
		}
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("spans:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, s := range []string{"1 as-9 The end.", "1 as-10 This one", "2 as-1 runs over the edge."} {
		if !slices.Contains(want, s) {
			t.Fatalf("no %q in:\n%s", s, strings.Join(want, "\n"))
		}
	}
}

// Sentences end at 60 words; a paragraph breaks at 250 words at its longest pause.
func TestLongRuns(t *testing.T) {
	var ws []Word
	at := 0.0
	for k := range 300 {
		gap := 0.1
		if k == 179 {
			gap = 0.9 // the longest pause, under ParagraphPause: only the 250-word cut breaks here
		}
		ws = append(ws, Word{W: " word", Start: at, End: at + 0.2})
		at += 0.2 + gap
	}
	_, ss, err := Build(Book{Title: "Long", Words: ws})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, s := range ss[1:] {
		if c := len(strings.Fields(s.Text)); c != MaxSentenceWords {
			t.Fatalf("a sentence of %d words", c)
		}
		n++
	}
	if n != 5 {
		t.Fatalf("%d sentences", n)
	}
	raw, _, _ := Build(Book{Title: "Long", Words: ws})
	zr, _ := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	body := read(t, zr, "OEBPS/text/c0001.xhtml")
	if got := strings.Count(body, "<p>"); got != 2 {
		t.Fatalf("%d paragraphs:\n%s", got, body)
	}
	// The cut fell before sentence 4 (words 180 on), where the longest pause is.
	if first := body[strings.Index(body, "<p>"):strings.Index(body, "</p>")]; strings.Count(first, "word") != 180 {
		t.Fatalf("the first paragraph has %d words", strings.Count(first, "word"))
	}
}

// Chapters with no words are left out; none, or one, is one section titled the
// book; words before the first chapter's start go in it; no text at all is an
// error.
func TestSections(t *testing.T) {
	ws := words(10, 0.05, "Hello there.")
	_, ss, err := Build(Book{Title: "Book", Words: ws, Chapters: []Chapter{{Title: "Empty", Start: 0}, {Title: "Full", Start: 5},
		{Title: "After", Start: 100}}})
	if err != nil || len(ss) != 2 || ss[0].Text != "Full" || ss[0].Section != 0 {
		t.Fatalf("sentences %+v, %v", ss, err)
	}
	_, ss, _ = Build(Book{Title: "Book", Words: ws, Chapters: []Chapter{{Title: "Only", Start: 0}}})
	if ss[0].Text != "Book" {
		t.Fatalf("one chapter's heading = %q", ss[0].Text)
	}
	_, ss, _ = Build(Book{Words: ws, Chapters: []Chapter{{Title: "Later", Start: 50}, {Title: "", Start: 60}}})
	if ss[0].Text != "Later" {
		t.Fatalf("words before the first chapter: %+v", ss)
	}
	_, ss, _ = Build(Book{Words: words(65, 0.05, "Late."), Chapters: []Chapter{{Title: "A", Start: 50}, {Title: "", Start: 60}}})
	if ss[0].Text != "Part 2" {
		t.Fatalf("an untitled chapter = %q", ss[0].Text)
	}
	if _, _, err := Build(Book{Title: "Nothing"}); err != ErrNoText {
		t.Fatalf("no text = %v", err)
	}
}

// A passage with no blank line is a paragraph every eight sentences.
func TestPassageParagraphs(t *testing.T) {
	text := strings.Repeat("One more. ", 10)
	paras := passageParagraphs(text)
	if len(paras) != 2 || len(paras[0]) != PassageSentences || len(paras[1]) != 2 || paras[0][0].Kind != Text {
		t.Fatalf("paragraphs %v", paras)
	}
}

func TestEndsSentence(t *testing.T) {
	for w, want := range map[string]bool{"end.": true, "what?!": true, `"stop!"`: true, "so…": true, "(aside.)": true,
		"word": false, "comma,": false, "": false} {
		if endsSentence(w) != want {
			t.Errorf("endsSentence(%q) = %v", w, !want)
		}
	}
}

func TestClean(t *testing.T) {
	if got := clean(" a\x00b \t c\u0065\u0301 "); got != "ab cé" {
		t.Fatalf("clean = %q", got)
	}
	if language("en-GB") != "en-GB" || language("") != "und" || language(`en"x`) != "und" {
		t.Fatal("language")
	}
}

// Pieces become words (bridge#191): a leading space starts a word, none continues
// the one before; closing punctuation alone (a straight quote after it too)
// continues it however it is spaced; a pause of SentencePause, or a piece of
// whitespace alone before one, starts a word anyway; a combining mark joins its
// letter (NFC); a word ends where its last piece does.
func TestJoinTokens(t *testing.T) {
	piece := func(w string, start float64) Word { return Word{W: w, Start: start, End: start + 0.1} }
	got := joinTokens([]Word{
		piece(" A", 0), piece("udible", 0.1), piece(" .", 0.2), // "Audible."
		piece(" didn", 1), piece("'t", 1.1), // "didn't"
		piece(" cafe", 2), piece("́", 2.1), piece(" ”", 2.2), // "café”"
		piece(" stick", 3), piece(" ", 3.1), piece("out", 3.2), // whitespace alone: two words
		piece(" late", 4), piece("comer", 6.2), // after a 2 s pause: two words
		piece("", 6.3), piece(" (", 6.4), piece("aside", 6.5), // an empty piece changes nothing; "(" opens
		piece(" end", 7), piece(" ", 7.1), piece(",", 7.2), // whitespace alone before punctuation: one word
		piece(" said", 8), piece(` ."`, 8.1), piece(` "`, 8.2), piece("Hi", 8.3), // `."` closes, `"` opens
	})
	want := []string{"Audible.", "didn't", "café”", "stick", "out", "late", "comer", "(aside", "end,", `said."`, `"Hi`}
	var ws []string
	for _, w := range got {
		ws = append(ws, w.W)
	}
	if strings.Join(ws, "|") != strings.Join(want, "|") {
		t.Fatalf("words %q, want %q", ws, want)
	}
	if got[0].Start != 0 || got[0].End != piece(" .", 0.2).End {
		t.Fatalf("Audible. spans %v..%v", got[0].Start, got[0].End)
	}
}

// A word is never joined across a passage: a piece inside one is left out before
// the pieces are joined, so the word before it keeps only its own pieces and the
// one after it starts afresh (bridge#191).
func TestJoinAroundPassage(t *testing.T) {
	ws := []Word{
		{W: " Hello", Start: 0, End: 0.5}, {W: " wor", Start: 9.6, End: 9.9}, {W: "ld", Start: 10, End: 10.2},
		{W: " inside", Start: 12, End: 12.5}, {W: " ab", Start: 19.7, End: 19.9}, {W: "out", Start: 20, End: 20.3},
		{W: " after", Start: 20.4, End: 20.8},
	}
	_, ss, err := Build(Book{Title: "T", Chapters: []Chapter{{Title: "A", Start: 0}, {Title: "B", Start: 10}, {Title: "C", Start: 20}},
		Words: ws, Passages: []Passage{{Start: 10, End: 20, Text: "world inside ab"}}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range ss {
		got = append(got, fmt.Sprintf("%d %d %s", s.Section, s.Kind, s.Text))
	}
	want := []string{"0 2 A", "0 0 Hello", "0 0 wor", "1 2 B", "1 1 world inside ab", "2 2 C", "2 0 out after"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sentences %q\nwant      %q", got, want)
	}
}
