package podcastjob

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
)

// chaptersServer serves an episode's <podcast:chapters> JSON by fn (nil:
// 404), counting its requests.
type chaptersServer struct {
	*httptest.Server
	calls atomic.Int32
}

func newChaptersServer(t *testing.T, fn http.HandlerFunc) *chaptersServer {
	t.Helper()
	c := &chaptersServer{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.calls.Add(1)
		if fn == nil {
			http.NotFound(w, r)
			return
		}
		fn(w, r)
	}))
	t.Cleanup(c.Close)
	return c
}

// body serves s.
func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, s) }
}

const validChaptersJSON = `{"version":"1.2.0","chapters":[{"startTime":0,"title":"Opening"},{"startTime":1.5,"title":"Picture","toc":false},{"startTime":2,"title":"Middle"},{"startTime":3,"title":"Close"}]}`

// The chain: the audio's CHAP frames, then <podcast:chapters> JSON, then
// the show notes' stamps. A chapters GET that fails in any way falls
// through to the show notes and never fails the fetch.
func TestFetchChaptersSourceChain(t *testing.T) {
	requireProbe(t)
	notes := []podcast.Stamp{{StartMS: 1000, Title: "Welcome"}, {StartMS: 2000, Title: "Topic"}}
	for _, c := range []struct {
		name     string
		audio    string
		url      bool
		serve    http.HandlerFunc
		notes    []podcast.Stamp
		from     string
		chapters int
		gets     int32
	}{
		{"CHAP wins, no GET", "chap-v24-reverse.mp3", true, body(validChaptersJSON), notes, podcast.FromID3CHAP, 3, 0},
		{"chapters JSON", "plain.mp3", true, body(validChaptersJSON), notes, podcast.FromPodcastChapters, 3, 1},
		{"a 404 falls to the show notes", "plain.mp3", true, nil, notes, podcast.FromShowNotes, 3, 1},
		{"an oversized list falls to the show notes", "plain.mp3", true, body(`{"chapters":[{"startTime":0,"title":"A"},{"startTime":1,"title":"B"}],"pad":"` + strings.Repeat("x", chaptersMaxBytes) + `"}`), notes, podcast.FromShowNotes, 3, 1},
		{"a slow list falls to the show notes", "plain.mp3", true, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}, notes, podcast.FromShowNotes, 3, 1},
		{"a list that is not JSON falls to the show notes", "plain.mp3", true, body("<html>not chapters</html>"), notes, podcast.FromShowNotes, 3, 1},
		{"a list past the audio falls to the show notes", "plain.mp3", true, body(`{"chapters":[{"startTime":0,"title":"A"},{"startTime":90,"title":"B"}]}`), notes, podcast.FromShowNotes, 3, 1},
		{"show notes only", "plain.mp3", false, nil, notes, podcast.FromShowNotes, 3, 0},
		{"show notes past the audio: none", "plain.mp3", false, nil, []podcast.Stamp{{StartMS: 0, Title: "A"}, {StartMS: 9000, Title: "B"}}, "", 0, 0},
		{"nothing: none", "plain.mp3", true, nil, nil, "", 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, job := audioHarness(t)
			s := h.handler.s
			s.o.ChaptersTimeout = 200 * time.Millisecond
			list := newChaptersServer(t, c.serve)
			audio := data(t, c.audio)
			setAudio(h, func(w http.ResponseWriter, _ *http.Request) { w.Write(audio) })
			f := h.read("Fixture Show")
			f.Episodes[0].NotesChapters = c.notes
			if c.url {
				f.Episodes[0].ChaptersURL = list.URL + "/chapters"
			}
			root, _ := os.OpenRoot(h.mount)
			defer root.Close()
			if _, err := podcast.Write(root, "Fixture Show", f, s.o.Now()); err != nil {
				t.Fatal(err)
			}
			result, err := h.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter())
			if err != nil {
				t.Fatal(result, err)
			}
			got := result.(fetchResult)
			if got.Chapters != c.chapters || list.calls.Load() != c.gets {
				t.Fatalf("chapters %d, GETs %d", got.Chapters, list.calls.Load())
			}
			saved := podcast.ReadChapters(root, *job.Path, &got.Fetch)
			_, statErr := root.Lstat(podcast.AttachmentPath(*job.Path, ".chapters.json"))
			if c.from == "" {
				if saved != nil || statErr == nil {
					t.Fatal("chapters written", saved)
				}
				return
			}
			if saved == nil || saved.From != c.from || len(saved.Chapters) != c.chapters {
				t.Fatalf("saved %+v", saved)
			}
			if c.from == podcast.FromShowNotes && saved.Chapters[0] != (podcast.Chapter{Title: "Intro", StartMS: 0, LengthMS: 1000}) {
				t.Fatal("no leading Intro", saved.Chapters)
			}
		})
	}
}

// The chapters file's shape is the CHAP one apart from from: the server
// reads all three alike.
func TestStampChaptersFileShape(t *testing.T) {
	requireProbe(t)
	h, job := audioHarness(t)
	s := h.handler.s
	audio := data(t, "plain.mp3")
	setAudio(h, func(w http.ResponseWriter, _ *http.Request) { w.Write(audio) })
	f := h.read("Fixture Show")
	f.Episodes[0].NotesChapters = []podcast.Stamp{{StartMS: 0, Title: "Start"}, {StartMS: 2000, Title: "End"}}
	root, _ := os.OpenRoot(h.mount)
	defer root.Close()
	podcast.Write(root, "Fixture Show", f, s.o.Now())
	result, err := h.handler.FetchJob().Run(context.Background(), job, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	got := result.(fetchResult)
	raw, err := root.ReadFile(podcast.AttachmentPath(*job.Path, ".chapters.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	json.Unmarshal(raw, &fields)
	if len(fields) != 6 || string(fields["from"]) != `"show_notes"` || string(fields["generated_at"]) != `"`+got.Fetch.FetchedAt+`"` {
		t.Fatal(string(raw))
	}
	want := fmt.Sprintf(`[{"path":"%s","size":%d,"duration_ms":%d}]`, filepath.Base(*job.Path), got.Fetch.Bytes, got.Fetch.DurationMS)
	if string(fields["files"]) != want || string(fields["chapters"]) != `[{"title":"Start","start_ms":0,"length_ms":2000},{"title":"End","start_ms":2000,"length_ms":2056}]` {
		t.Fatal(string(raw))
	}
}

// A refresh never rewrites an episode's chapters file: the poll that finds
// the feed unchanged, one whose show notes changed (the chapters are the
// fetch's, made once per generation), and a fetch again of the same audio.
func TestChaptersNotRewrittenOnRefresh(t *testing.T) {
	requireProbe(t)
	h := newHarness(t)
	s := h.handler.s
	s.o.DataDir = h.data
	s.o.Wait = func(context.Context, time.Duration) error { return nil }
	audio := data(t, "plain.mp3")
	setAudio(h, func(w http.ResponseWriter, _ *http.Request) { w.Write(audio) })
	var notes atomic.Pointer[string]
	first := "<h4>00:01 Welcome</h4><ul><li>A list item</li></ul><h4>00:02 Topic</h4>"
	notes.Store(&first)
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<rss version="2.0"><channel><title>Notes Show</title><item><guid>notes-1</guid><title>One</title><pubDate>Mon, 19 Oct 2026 21:00:00 +0000</pubDate><enclosure url="%s/audio.mp3" type="audio/mpeg"/><description><![CDATA[%s]]></description></item></channel></rss>`, h.http.URL, *notes.Load())
	}))
	defer feed.Close()
	sub := h.claim(feed.URL+"/feed", false)
	res, err := h.handler.Run(context.Background(), sub, jobs.LocalReporter())
	if err != nil {
		t.Fatal(err)
	}
	h.finish(sub, res, err)
	f := h.read("Notes Show")
	e := f.Episodes[0]
	if len(e.NotesChapters) != 2 {
		t.Fatal("stamps not kept", e)
	}
	params, _ := json.Marshal(fetchParams{f.ShowID, e.ID})
	fetch := jobs.Job{ID: 90, Kind: FetchKind, LibraryID: sub.LibraryID, Path: &e.Path, Params: params, Attempt: 1}
	result, err := h.handler.FetchJob().Run(context.Background(), fetch, jobs.LocalReporter())
	if err != nil || result.(fetchResult).Chapters != 3 {
		t.Fatal(result, err)
	}
	side := filepath.Join(h.mount, filepath.FromSlash(podcast.AttachmentPath(e.Path, ".chapters.json")))
	before, err := os.ReadFile(side)
	if err != nil || !bytes.Contains(before, []byte(`"from":"show_notes"`)) {
		t.Fatal(string(before), err)
	}
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(side, old, old); err != nil {
		t.Fatal(err)
	}
	unchanged := func(step string) {
		t.Helper()
		st, err := os.Stat(side)
		after, _ := os.ReadFile(side)
		if err != nil || !st.ModTime().Equal(old) || !bytes.Equal(before, after) {
			t.Fatalf("%s rewrote the chapters file", step)
		}
	}
	show := "Notes Show"
	poll := jobs.Job{ID: 91, Kind: PollKind, LibraryID: sub.LibraryID, Path: &show, Params: json.RawMessage(`{}`)}
	if _, err := h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter()); err != nil {
		t.Fatal(err)
	}
	unchanged("an unchanged poll")
	changed := "<h4>00:00 Start</h4><h4>00:03 Later</h4>"
	notes.Store(&changed)
	if _, err := h.handler.PollJob().Run(context.Background(), poll, jobs.LocalReporter()); err != nil {
		t.Fatal(err)
	}
	if got := h.read(show).Episodes[0].NotesChapters; len(got) != 2 || got[1].Title != "Later" {
		t.Fatal("the poll kept the old stamps", got)
	}
	unchanged("a poll with new show notes")
	fetch.ID, fetch.Attempt = 92, 1
	result, err = h.handler.FetchJob().Run(context.Background(), fetch, jobs.LocalReporter())
	if err != nil || !result.(fetchResult).Reused || result.(fetchResult).Chapters != 3 {
		t.Fatal(result, err)
	}
	unchanged("a fetch again")
}

// fallbackEpisode and fallbackFetch are an episode with show-notes stamps
// and a fetch of a minute of its audio, for fallbackChapters alone.
var fallbackEpisode = podcast.Episode{Path: "Fixture Show/episode.mp3", NotesChapters: []podcast.Stamp{{StartMS: 0, Title: "A"}, {StartMS: 1000, Title: "B"}}}
var fallbackFetch = podcast.Fetch{Generation: 1, SHA256: strings.Repeat("a", 64), Bytes: 10, DurationMS: 60000, ContentType: "audio/mpeg", FetchedAt: "2026-12-09T08:00:00Z"}

// Near the fetch's ceiling the chapters GET is not made at all: a slow list
// must not take the time the publication needs (the show notes are used).
func TestFallbackChaptersSkipsTheGETNearTheCeiling(t *testing.T) {
	h := newHarness(t)
	s := h.handler.s
	s.o.ChaptersTimeout = 200 * time.Millisecond
	list := newChaptersServer(t, body(validChaptersJSON))
	got := s.fallbackChapters(context.Background(), false, fallbackEpisode, list.URL+"/chapters", fallbackFetch, 300*time.Millisecond)
	if got == nil || got.From != podcast.FromShowNotes || list.calls.Load() != 0 {
		t.Fatalf("near the ceiling: %+v, GETs %d", got, list.calls.Load())
	}
	got = s.fallbackChapters(context.Background(), false, fallbackEpisode, list.URL+"/chapters", fallbackFetch, time.Minute)
	if got == nil || got.From != podcast.FromPodcastChapters || list.calls.Load() != 1 {
		t.Fatalf("with time left: %+v, GETs %d", got, list.calls.Load())
	}
}

// A private feed's <podcast:chapters> titles are redacted as its show
// notes' are; a public feed's are kept as given.
func TestFallbackChaptersPrivateTitlesRedacted(t *testing.T) {
	h := newHarness(t)
	s := h.handler.s
	list := newChaptersServer(t, body(`{"chapters":[{"startTime":0,"title":"Opening"},{"startTime":2,"title":"See https://example.com/x?token=SECRET123"}]}`))
	private := s.fallbackChapters(context.Background(), true, fallbackEpisode, list.URL+"/chapters", fallbackFetch, time.Minute)
	if private == nil || private.From != podcast.FromPodcastChapters || strings.Contains(private.Chapters[1].Title, "SECRET123") || private.Chapters[0].Title != "Opening" {
		t.Fatalf("private %+v", private)
	}
	public := s.fallbackChapters(context.Background(), false, fallbackEpisode, list.URL+"/chapters", fallbackFetch, time.Minute)
	if public == nil || !strings.Contains(public.Chapters[1].Title, "SECRET123") {
		t.Fatalf("public %+v", public)
	}
}
