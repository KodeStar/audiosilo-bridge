package podcastjob

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
)

// noStream fails the test on any episode download.
type noStream struct{ t *testing.T }

func (n noStream) Stream(_ context.Context, r netguard.StreamRequest) (*netguard.StreamResponse, error) {
	n.t.Error("an episode was downloaded again", r.URL)
	return nil, errors.New("no downloads")
}

// tree is every file and folder under dir.
func tree(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		names = append(names, strings.TrimPrefix(p, dir))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// A show folder the released Bridge v0.6.0 wrote, polled by this one with the
// feed v0.6.0 last read: testdata/bridge-v0.6.0/feed.json is that Bridge's own
// (a follow, a poll and two downloads run through its handlers), feed.xml the
// feed. Its episodes include two sharing an enclosure path, two download
// links, one with no guid, one whose guid the feed changed, one the feed
// lists twice and one it dropped. The poll writes nothing: no rename, no new
// episode, no changed id, path or download. A fetch of a downloaded episode
// makes no request.
func TestAShowOfAnEarlierBridgeIsPolledUnchanged(t *testing.T) {
	const show = "Caf\u00e9 Histories"
	saved, err := os.ReadFile("testdata/bridge-v0.6.0/feed.json")
	if err != nil {
		t.Fatal(err)
	}
	feed, err := os.ReadFile("testdata/bridge-v0.6.0/feed.xml")
	if err != nil {
		t.Fatal(err)
	}
	var before podcast.Feed
	if err := json.Unmarshal(saved, &before); err != nil {
		t.Fatal(err)
	}
	for _, onDisk := range []string{show, "Cafe\u0301 Histories"} {
		h := newHarness(t)
		s := h.handler.s
		s.o.DataDir = h.data
		s.o.Streamer = noStream{t}
		s.o.Fetcher = feedFetcher(func(_ context.Context, r netguard.Request) (*netguard.Response, error) {
			return &netguard.Response{Status: 200, Body: feed, URL: r.URL}, nil
		})
		dir := filepath.Join(h.mount, onDisk)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(h.mount, show)); err != nil {
			continue // names are kept as given (Linux): in the other form this is a folder renamed by hand
		}
		if err := os.WriteFile(filepath.Join(dir, "feed.json"), saved, 0o644); err != nil {
			t.Fatal(err)
		}
		downloaded := 0
		for _, e := range before.Episodes {
			if e.Fetch != nil {
				downloaded++
				if err := os.WriteFile(filepath.Join(h.mount, e.Path), data(t, "chap-v24-reverse.mp3"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		if downloaded != 2 || len(before.Episodes) != 8 {
			t.Fatal("the fixture changed", downloaded, len(before.Episodes))
		}
		files := tree(t, h.mount)
		lib, path := int64(3), show
		params, _ := json.Marshal(map[string]string{"show_id": before.ShowID})
		for range 2 {
			res, err := h.handler.PollJob().Run(context.Background(), jobs.Job{ID: 20, Kind: PollKind, LibraryID: &lib, Path: &path, Params: params}, jobs.LocalReporter())
			if err != nil {
				t.Fatal(res, err)
			}
			if r := fields(t, res); r["show_path"] != show || r["changed"] != false || r["new_episodes"] != float64(0) || r["episodes"] != float64(8) {
				t.Fatalf("on disk %+q: %v", onDisk, r)
			}
		}
		for i, e := range before.Episodes {
			if e.Fetch == nil {
				continue
			}
			params, _ := json.Marshal(fetchParams{before.ShowID, e.ID})
			res, err := h.handler.FetchJob().Run(context.Background(), jobs.Job{ID: int64(30 + i), Kind: FetchKind, LibraryID: &lib, Path: &e.Path, Params: params, Attempt: 1}, jobs.LocalReporter())
			if got, ok := res.(fetchResult); err != nil || !ok || !got.Reused || got.Fetch != *e.Fetch {
				t.Fatal(res, err)
			}
		}
		if after, err := os.ReadFile(filepath.Join(dir, "feed.json")); err != nil || !bytes.Equal(after, saved) {
			t.Fatal("feed.json was rewritten", err)
		}
		after := slices.DeleteFunc(tree(t, h.mount), func(p string) bool { return filepath.Base(p) == ".audiosilo" && filepath.Dir(p) != "/" })
		if !slices.Equal(after, files) {
			t.Fatalf("files changed: %+q, was %+q", after, files)
		}
	}
}
