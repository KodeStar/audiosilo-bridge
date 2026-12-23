package podcast

import (
	"bytes"
	"encoding/json"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Stamp is one chapter start a feed names for an episode: a show-notes
// timestamp line, or an entry of its <podcast:chapters> JSON.
type Stamp struct {
	StartMS int64  `json:"start_ms"`
	Title   string `json:"title"`
}

// maxNoteStamps bounds the show-notes stamps feed.json keeps per episode: a
// list longer than that is dropped whole (a cut list would give its last
// chapter the rest of the episode).
const maxNoteStamps = 200

// maxNotesBytes bounds the show notes read for stamps.
const maxNotesBytes = 1 << 20

// introTitle names the chapter a stamp list that does not start at 0 is
// given before its first stamp.
const introTitle = "Intro"

// stampLine is a show-notes line that starts with a timestamp: [h:]mm:ss,
// in brackets or parentheses or not, then a separator (spaces, or a dash,
// colon or bar between optional spaces) and the title. A stamp followed by
// anything else ("10:30am", "1:02.5") is no stamp.
var stampLine = regexp.MustCompile(`^[\[(]?(\d{1,3}):(\d{2})(?::(\d{2}))?[\])]?(?:\s*[-\x{2013}\x{2014}:|]\s*|\s+)(.*)$`)

// hmsStart is a line starting with an h:mm:ss stamp: stampLine must read
// all three parts of it, never "00:50" then ":12 ..." as its title.
var hmsStart = regexp.MustCompile(`^[\[(]?\d{1,3}:\d{2}:\d{2}`)

// noteBlocks are the elements that end a show-notes line.
var noteBlocks = map[string]bool{"address": true, "article": true, "aside": true, "blockquote": true, "br": true, "dd": true, "div": true, "dl": true, "dt": true, "figcaption": true, "figure": true, "footer": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "header": true, "hr": true, "li": true, "main": true, "nav": true, "ol": true, "p": true, "pre": true, "section": true, "table": true, "td": true, "th": true, "tr": true, "ul": true}

// NoteStamps reads the timestamps an episode's show notes (HTML or plain
// text) start their lines or list items with ("00:50 Intro",
// "<h4>01:40 Christmas - Jeremy</h4>", "[1:02:03] Wrap-up"). It answers
// nil unless there are at least 2, each later than the one before and at
// most maxNoteStamps; the episode's duration is checked against them only
// once its audio is fetched (StampChapters).
func NoteStamps(notes string) []Stamp {
	var out []Stamp
	for _, line := range noteLines(Clip(notes, maxNotesBytes)) {
		st, ok := noteStamp(line)
		if !ok {
			continue
		}
		if len(out) == maxNoteStamps || len(out) > 0 && st.StartMS <= out[len(out)-1].StartMS {
			return nil
		}
		out = append(out, st)
	}
	if len(out) < 2 {
		return nil
	}
	return out
}

// noteLines splits show notes into their lines: at block elements and line
// breaks, script and style left out, inline markup joined into its line.
// What only looks like a tag stays text, as Text keeps it.
func noteLines(notes string) []string {
	z := html.NewTokenizer(strings.NewReader(notes))
	var lines []string
	var b strings.Builder
	flush := func() {
		if line := strings.Join(strings.Fields(b.String()), " "); line != "" {
			lines = append(lines, line)
		}
		b.Reset()
	}
	text := func(s string) {
		for i, part := range strings.Split(s, "\n") {
			if i > 0 {
				flush()
			}
			b.WriteString(part)
		}
	}
	hidden := 0
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			if raw := z.Raw(); hidden == 0 && len(raw) > 1 && raw[0] == '<' && isLetter(raw[1]) {
				text(html.UnescapeString(string(raw)))
			}
			flush()
			return lines
		}
		var name []byte
		if tt == html.StartTagToken || tt == html.EndTagToken || tt == html.SelfClosingTagToken {
			name, _ = z.TagName()
			if hidden == 0 && atom.Lookup(name) == 0 && !bytes.ContainsRune(name, ':') {
				text(string(z.Raw()))
				continue
			}
		}
		switch tt {
		case html.StartTagToken:
			if string(name) == "script" || string(name) == "style" {
				hidden++
			}
		case html.EndTagToken:
			if (string(name) == "script" || string(name) == "style") && hidden > 0 {
				hidden--
			}
		case html.TextToken:
			if hidden == 0 {
				text(string(z.Text()))
			}
			continue
		}
		if noteBlocks[string(name)] {
			flush()
		}
	}
}

// noteStamp is line's stamp when it starts with one and a title follows it.
// A plain-text bullet before the stamp ("- 00:50 Intro") is allowed.
func noteStamp(line string) (Stamp, bool) {
	line = strings.TrimLeft(line, "-*\u2022 ")
	m := stampLine.FindStringSubmatch(line)
	if m == nil || m[3] == "" && hmsStart.MatchString(line) {
		return Stamp{}, false
	}
	a, _ := strconv.ParseInt(m[1], 10, 64)
	b, _ := strconv.ParseInt(m[2], 10, 64)
	seconds := a*60 + b
	if m[3] != "" {
		c, _ := strconv.ParseInt(m[3], 10, 64)
		if b > 59 || c > 59 {
			return Stamp{}, false
		}
		seconds = (a*60+b)*60 + c
	} else if b > 59 {
		return Stamp{}, false
	}
	title := cleanTitle(strings.TrimLeft(m[4], "-\u2013\u2014:| "))
	if title == "" {
		return Stamp{}, false
	}
	return Stamp{StartMS: seconds * 1000, Title: title}, true
}

// ChaptersJSON reads a <podcast:chapters> JSON document's stamps: the
// entries with a startTime (seconds, a number) and a title, in the order
// given. An entry marked "toc": false (an image or link change within a
// chapter, no chapter of the table of contents) is skipped, and so is one
// that is not an object or lacks either field. nil when the document is not
// JSON with a chapters array.
func ChaptersJSON(raw []byte) []Stamp {
	var doc struct {
		Chapters []json.RawMessage `json:"chapters"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	var out []Stamp
	for _, entry := range doc.Chapters {
		var c struct {
			StartTime *float64 `json:"startTime"`
			Title     *string  `json:"title"`
			TOC       *bool    `json:"toc"`
		}
		if json.Unmarshal(entry, &c) != nil || c.StartTime == nil || c.Title == nil || c.TOC != nil && !*c.TOC {
			continue
		}
		if *c.StartTime < 0 || *c.StartTime > 1e9 {
			continue
		}
		title := cleanTitle(strings.Join(strings.Fields(*c.Title), " "))
		if title == "" {
			continue
		}
		out = append(out, Stamp{StartMS: int64(math.Round(*c.StartTime * 1000)), Title: title})
	}
	return out
}

// StampChapters is the chapter list of stamps for episode's fetch f, read
// from source from (FromPodcastChapters or FromShowNotes): nil unless there
// are at least 2 stamps, each later than the one before and all before the
// end of the audio. A list whose first stamp is not at 0 starts with an
// "Intro" chapter up to it. Each chapter runs to the next one's start, the
// last to the end of the audio, so the list passes ValidChapterList.
func StampChapters(stamps []Stamp, from, episode string, f Fetch) *ChapterList {
	if len(stamps) < 2 || from == FromID3CHAP || !knownFrom(from) {
		return nil
	}
	prev := int64(-1)
	for _, st := range stamps {
		if st.StartMS <= prev || st.StartMS >= f.DurationMS {
			return nil
		}
		prev = st.StartMS
	}
	if stamps[0].StartMS > 0 {
		stamps = append([]Stamp{{0, introTitle}}, stamps...)
	}
	out := &ChapterList{Version: 1, Generator: "audiosilo-bridge", GeneratedAt: f.FetchedAt, From: from, Files: []ChapterFile{{path.Base(episode), f.Bytes, f.DurationMS}}, Chapters: make([]Chapter, 0, len(stamps))}
	for i, st := range stamps {
		end := f.DurationMS
		if i+1 < len(stamps) {
			end = stamps[i+1].StartMS
		}
		out.Chapters = append(out.Chapters, Chapter{st.Title, st.StartMS, end - st.StartMS})
	}
	if !ValidChapterList(out, episode, &f) {
		return nil
	}
	return out
}
