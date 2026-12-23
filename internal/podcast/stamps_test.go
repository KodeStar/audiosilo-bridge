package podcast

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func chaptersFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/chapters/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const stampEpisode = "Ask Noah/2026-12-08-0123456789.mp3"

func stampFetch(durationMS int64) Fetch {
	return Fetch{Generation: 1, SHA256: strings.Repeat("a", 64), Bytes: 51884223, DurationMS: durationMS, ContentType: "audio/mpeg", FetchedAt: "2026-12-09T08:00:00Z"}
}

// An episode's show notes shaped as Ask Noah 518's (a heading per stamp,
// list items and links between them, a dash after one stamp, a closing
// section with no stamps) give one chapter per heading; the first stamp,
// "00:50 Intro", starts at 0 (no second Intro before it).
func TestShowNotesAskNoah518(t *testing.T) {
	want := []Stamp{{50000, "Intro"}, {100000, "Christmas - Jeremy"}, {582000, "Gmail/email - Chris"}, {725000, "Feedback Prompt"}, {765000, "News Wire"}, {848000, "Recommendations Round Up"}, {2475000, "Bye"}}
	got := noteStamps(chaptersFixture(t, "show-notes-518.html"))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stamps %+v", got)
	}
	f := stampFetch(3230000) // 53:50
	list := StampChapters(got, FromShowNotes, stampEpisode, f)
	if list == nil || list.From != FromShowNotes || len(list.Chapters) != 7 {
		t.Fatalf("chapters %+v", list)
	}
	if first := list.Chapters[0]; first != (Chapter{"Intro", 0, 100000}) {
		t.Fatal("the Intro does not start at 0", first)
	}
	if last := list.Chapters[6]; last != (Chapter{"Bye", 2475000, 3230000 - 2475000}) {
		t.Fatal("last chapter", last)
	}
	if list.Files[0] != (ChapterFile{"2026-12-08-0123456789.mp3", f.Bytes, f.DurationMS}) || list.GeneratedAt != f.FetchedAt {
		t.Fatal("file", list.Files, list.GeneratedAt)
	}
}

// The feed's parse keeps the stamps on the episode, content:encoded first,
// and an item whose notes have none keeps no key in feed.json.
func TestParseKeepsShowNotesStamps(t *testing.T) {
	notes := chaptersFixture(t, "show-notes-518.html")
	raw := `<rss version="2.0" xmlns:content="http://purl.org/rss/1.0/modules/content/"><channel><title>Ask Noah</title>` +
		`<item><guid>518</guid><title>518</title><enclosure url="https://example.com/518.mp3" type="audio/mpeg"/><description><![CDATA[` + notes + `]]></description></item>` +
		`<item><guid>517</guid><title>517</title><enclosure url="https://example.com/517.mp3" type="audio/mpeg"/><description>No stamps 00:10 here mid-line, 00:20 nor here.</description><content:encoded><![CDATA[<p>00:00 Start</p><p>00:30 Middle</p>]]></content:encoded></item>` +
		`<item><guid>516</guid><title>516</title><enclosure url="https://example.com/516.mp3" type="audio/mpeg"/><description>Nothing to see.</description></item>` +
		`</channel></rss>`
	p, err := Parse([]byte(raw), "https://example.com/feed")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Episodes[0].NotesChapters) != 7 || p.Episodes[0].NotesChapters[1].Title != "Christmas - Jeremy" {
		t.Fatal("518", p.Episodes[0].NotesChapters)
	}
	if !reflect.DeepEqual(p.Episodes[1].NotesChapters, []Stamp{{0, "Start"}, {30000, "Middle"}}) {
		t.Fatal("content:encoded", p.Episodes[1].NotesChapters)
	}
	b, _ := json.Marshal(p.Episodes[2])
	if p.Episodes[2].NotesChapters != nil || strings.Contains(string(b), "notes_chapters") {
		t.Fatal("empty stamps written", string(b))
	}
	// ParseItems, the enclosure lookup's, reads no stamps and keeps the rest.
	items, err := ParseItems([]byte(raw), "https://example.com/feed")
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range items.Episodes {
		if e.NotesChapters != nil || e.Enclosure != p.Episodes[i].Enclosure || e.GUID != p.Episodes[i].GUID {
			t.Fatalf("ParseItems %d: %+v", i, e)
		}
	}
}

func TestNoteStampLines(t *testing.T) {
	for _, c := range []struct {
		name, notes string
		want        []Stamp
	}{
		{"plain text lines", "Show notes\n0:00 Start\n- 2:05 Second\n* 1:02:03 Late one", []Stamp{{0, "Start"}, {125000, "Second"}, {3723000, "Late one"}}},
		{"brackets and separators", "<p>[00:10] One<br>(00:20) - Two<br/>00:30: Three<br>00:40 | Four<br>00:50 \u2013 Five</p>", []Stamp{{10000, "One"}, {20000, "Two"}, {30000, "Three"}, {40000, "Four"}, {50000, "Five"}}},
		{"inline markup joins its line", "<li><strong>00:10</strong> <a href=\"#\">Linked</a> title</li><li>00:20 &amp; more</li>", []Stamp{{10000, "Linked title"}, {20000, "& more"}}},
		{"minutes past an hour", "<p>59:00 One</p><p>75:30 Two</p>", []Stamp{{3540000, "One"}, {4530000, "Two"}}},
		{"script and style left out", "<script>00:01 hidden</script><p>00:05 A</p><style>00:06 x</style><p>00:09 B</p>", []Stamp{{5000, "A"}, {9000, "B"}}},
		{"no title, a time of day, a fraction, mid-line: no stamps", "<p>00:05</p><p>10:30am meeting</p><p>1:02.5 x</p><p>We talk at 12:30 about it</p><p>00:50:12</p><p>00:61 bad seconds</p><p>1:60:00 bad minutes</p>", nil},
		{"fewer than 2", "<p>00:00 Only one</p>", nil},
		{"not increasing", "<p>00:00 A</p><p>03:00 B</p><p>02:00 C</p>", nil},
		{"the same stamp twice", "<p>00:00 A</p><p>01:00 B</p><p>01:00 C</p>", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := noteStamps(c.notes); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
		})
	}
	var many strings.Builder
	for i := range maxNoteStamps + 1 {
		many.WriteString("<p>" + stampText(i) + " Part</p>")
	}
	if noteStamps(many.String()) != nil {
		t.Fatal("a list over the cap kept")
	}
}
func stampText(seconds int) string {
	return time.Unix(int64(seconds), 0).UTC().Format("15:04:05")
}

func TestStampChaptersRules(t *testing.T) {
	f := stampFetch(60000)
	for _, c := range []struct {
		name   string
		stamps []Stamp
		ok     bool
	}{
		{"from 0", []Stamp{{0, "A"}, {30000, "B"}}, true},
		{"an Intro before a later first stamp", []Stamp{{5000, "A"}, {30000, "B"}}, true},
		{"fewer than 2", []Stamp{{0, "A"}}, false},
		{"none", nil, false},
		{"not increasing", []Stamp{{0, "A"}, {30000, "B"}, {20000, "C"}}, false},
		{"equal", []Stamp{{0, "A"}, {30000, "B"}, {30000, "C"}}, false},
		{"at the end", []Stamp{{0, "A"}, {60000, "B"}}, false},
		{"past the end", []Stamp{{0, "A"}, {30000, "B"}, {90000, "C"}}, false},
		{"negative", []Stamp{{-1000, "A"}, {30000, "B"}}, false},
		{"an empty title", []Stamp{{0, "A"}, {30000, ""}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			list := StampChapters(c.stamps, FromShowNotes, stampEpisode, f)
			if (list != nil) != c.ok {
				t.Fatalf("got %+v", list)
			}
		})
	}
}

// A first stamp after 0 gets an Intro chapter before it, unless it names
// an intro itself: then it starts at 0.
func TestStampChaptersIntro(t *testing.T) {
	f := stampFetch(60000)
	for _, c := range []struct {
		first string
		want  []Chapter
	}{
		{"A", []Chapter{{"Intro", 0, 5000}, {"A", 5000, 25000}, {"B", 30000, 30000}}},
		{"Intro to Go", []Chapter{{"Intro", 0, 5000}, {"Intro to Go", 5000, 25000}, {"B", 30000, 30000}}},
		{"Intro", []Chapter{{"Intro", 0, 30000}, {"B", 30000, 30000}}},
		{"introduction:", []Chapter{{"introduction:", 0, 30000}, {"B", 30000, 30000}}},
		{"- INTRO -", []Chapter{{"- INTRO -", 0, 30000}, {"B", 30000, 30000}}},
	} {
		stamps := []Stamp{{5000, c.first}, {30000, "B"}}
		list := StampChapters(stamps, FromShowNotes, stampEpisode, f)
		if list == nil || !reflect.DeepEqual(list.Chapters, c.want) {
			t.Fatalf("%q: %+v", c.first, list)
		}
		if stamps[0].StartMS != 5000 {
			t.Fatal("the caller's stamps changed", stamps)
		}
	}
}

// A <podcast:chapters> document keeps its entries with a start and a
// title, skipping toc:false and every bad entry.
func TestChaptersJSON(t *testing.T) {
	got := ChaptersJSON([]byte(chaptersFixture(t, "podcast-chapters.json")))
	want := []Stamp{{0, "Cold open"}, {1250, "The news"}, {3000, "Wrap-up"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	f := stampFetch(4056)
	list := StampChapters(got, FromPodcastChapters, stampEpisode, f)
	if list == nil || list.From != FromPodcastChapters || len(list.Chapters) != 3 || list.Chapters[2] != (Chapter{"Wrap-up", 3000, 1056}) {
		t.Fatalf("chapters %+v", list)
	}
	for _, raw := range []string{"", "not json", `{"chapters": "none"}`, `[]`, `{"version": "1.2.0"}`} {
		if ChaptersJSON([]byte(raw)) != nil {
			t.Fatal("stamps from", raw)
		}
	}
	// A list whose first start is not 0 and whose endTimes leave gaps is
	// written gapless from 0 (the server drops one that is not): an Intro
	// up to the first start, each chapter ending at the next one's start,
	// the last at the end of the audio; endTime is never read.
	gappy := StampChapters(ChaptersJSON([]byte(`{"chapters":[{"startTime":1,"endTime":1.2,"title":"A"},{"startTime":2.5,"endTime":2.6,"title":"B"}]}`)), FromPodcastChapters, stampEpisode, f)
	if gappy == nil || !reflect.DeepEqual(gappy.Chapters, []Chapter{{"Intro", 0, 1000}, {"A", 1000, 1500}, {"B", 2500, 1556}}) {
		t.Fatalf("gapless %+v", gappy)
	}
	// Out of order is not sorted: the list is refused, as the show notes' is.
	if StampChapters(ChaptersJSON([]byte(`{"chapters":[{"startTime":0,"title":"A"},{"startTime":3,"title":"C"},{"startTime":2,"title":"B"}]}`)), FromPodcastChapters, stampEpisode, f) != nil {
		t.Fatal("out of order accepted")
	}
}

func TestValidChapterListSources(t *testing.T) {
	f := stampFetch(60000)
	list := StampChapters([]Stamp{{0, "A"}, {30000, "B"}}, FromShowNotes, stampEpisode, f)
	for _, from := range []string{FromID3CHAP, FromPodcastChapters, FromShowNotes} {
		list.From = from
		if !ValidChapterList(list, stampEpisode, &f) {
			t.Fatal("refused", from)
		}
	}
	for _, from := range []string{"", "chapters_json", "ID3_CHAP"} {
		list.From = from
		if ValidChapterList(list, stampEpisode, &f) {
			t.Fatal("accepted", from)
		}
	}
}

func TestPrivateStampsRedacted(t *testing.T) {
	f := &Feed{Private: true, Episodes: []Episode{{NotesChapters: []Stamp{{0, "See https://example.com/x?token=SECRET123"}, {1000, "Plain"}}}}}
	f.ScrubPrivate()
	if strings.Contains(f.Episodes[0].NotesChapters[0].Title, "SECRET123") || f.Episodes[0].NotesChapters[1].Title != "Plain" {
		t.Fatal(f.Episodes[0].NotesChapters)
	}
}

// A feed the stamps would push over its cap is written without them, and
// the same feed written again (a poll that changed nothing) writes nothing.
func TestStampsShedAtTheCap(t *testing.T) {
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "Example Show"), 0755)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	build := func() *Feed {
		f := fixture(t)
		f.Episodes = f.Episodes[:1]
		f.Episodes[0].NotesChapters = nil
		b, _ := json.MarshalIndent(f, "", "  ")
		f.Show.Description = strings.Repeat("x", MaxFileBytes-len(b)-200)
		f.Episodes[0].NotesChapters = []Stamp{{0, strings.Repeat("a", 200)}, {1000, strings.Repeat("b", 200)}}
		return f
	}
	f := build()
	if changed, err := Write(root, "Example Show", f, now); err != nil || !changed {
		t.Fatal(changed, err)
	}
	got, err := Read(root, "Example Show")
	if err != nil || got.Episodes[0].NotesChapters != nil {
		t.Fatal("stamps kept over the cap", err)
	}
	before, _ := os.Stat(filepath.Join(dir, "Example Show", "feed.json"))
	if changed, err := Write(root, "Example Show", build(), now.Add(time.Hour)); err != nil || changed {
		t.Fatal("an unchanged feed over the cap was written again", changed, err)
	}
	after, _ := os.Stat(filepath.Join(dir, "Example Show", "feed.json"))
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("rewritten")
	}
	// Within the cap the stamps stay.
	small := fixture(t)
	small.Episodes[0].NotesChapters = []Stamp{{0, "A"}, {1000, "B"}}
	if _, err := Write(root, "Example Show", small, now); err != nil {
		t.Fatal(err)
	}
	if got, _ := Read(root, "Example Show"); len(got.Episodes[0].NotesChapters) != 2 {
		t.Fatal("stamps dropped within the cap")
	}
	small.Show.Description = strings.Repeat("x", maxReadBytes)
	if _, err := Write(root, "Example Show", small, now); !errors.Is(err, ErrTooLarge) {
		t.Fatal("over the cap without stamps", err)
	}
}
