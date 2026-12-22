package metaops

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// saga is a five-volume series: book 1 carries community sidecars, books 2 and 3
// none, book 4 a characters sidecar, book 5 is the book being generated.
func saga() *metaServer {
	return &metaServer{
		work: map[string]workRow{
			"saga-1": {title: "Saga One", seriesName: "Saga", seriesPos: "1", c: true, r: true},
			"saga-2": {title: "Saga Two", seriesName: "Saga", seriesPos: "2"},
			"saga-3": {title: "Saga Three", seriesName: "Saga", seriesPos: "3"},
			"saga-4": {title: "Saga Four", seriesName: "Saga", seriesPos: "4", c: true},
			"saga-5": {title: "Saga Five", seriesName: "Saga", seriesPos: "5"},
		},
		seriesWorks: map[string][]string{"s": {"saga-1", "saga-2", "saga-3", "saga-4", "saga-5"}},
	}
}

func volumeIDs(vols []Volume) []string {
	ids := make([]string, len(vols))
	for i, v := range vols {
		ids[i] = v.WorkID
	}
	return ids
}

func equalIDs(got []Volume, want ...string) bool {
	ids := volumeIDs(got)
	if len(ids) != len(want) {
		return false
	}
	for i := range ids {
		if ids[i] != want[i] {
			return false
		}
	}
	return true
}

// The walk goes nearest first and stops at the first volume with sidecars.
func TestEarlierVolumesNearestFirstStopsAtSidecars(t *testing.T) {
	c, _ := newMeta(t, saga())
	vols, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 6)
	if !ok || !equalIDs(vols, "saga-4") || !vols[0].HasSidecars || vols[0].Position != "4" || vols[0].Title != "Saga Four" {
		t.Fatalf("vols = %+v ok %v, want only saga-4 with sidecars", vols, ok)
	}
}

// Volumes with no sidecars are kept, marked, so a caller can place its own
// predecessor among them; the first with sidecars ends the walk.
func TestEarlierVolumesKeepsEmptyVolumesMarked(t *testing.T) {
	s := saga()
	s.work["saga-4"] = workRow{title: "Saga Four", seriesName: "Saga", seriesPos: "4"}
	c, _ := newMeta(t, s)
	vols, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 6)
	if !ok || !equalIDs(vols, "saga-4", "saga-3", "saga-2", "saga-1") {
		t.Fatalf("vols = %v ok %v", volumeIDs(vols), ok)
	}
	for _, v := range vols[:3] {
		if v.HasSidecars {
			t.Fatalf("%s marked with sidecars", v.WorkID)
		}
	}
	if !vols[3].HasSidecars {
		t.Fatal("saga-1 not marked with sidecars")
	}
}

// The limit counts every walked volume, empty ones too.
func TestEarlierVolumesLimit(t *testing.T) {
	s := saga()
	s.work["saga-4"] = workRow{title: "Saga Four", seriesName: "Saga", seriesPos: "4"}
	c, _ := newMeta(t, s)
	vols, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 2)
	if !ok || !equalIDs(vols, "saga-4", "saga-3") {
		t.Fatalf("vols = %v ok %v, want the two nearest", volumeIDs(vols), ok)
	}
}

// A retired slug is placed under the survivor works/{id} answered with.
func TestEarlierVolumesPlacesARetiredSlugAtItsSurvivor(t *testing.T) {
	s := saga()
	if s.requests == nil {
		s.requests = map[string]int{}
	}
	inner := s.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/works/old-saga-5" {
			http.Redirect(w, r, "/api/v1/works/saga-5", http.StatusMovedPermanently)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	vols, _, ok := NewClient(srv.URL).EarlierVolumes(context.Background(), "old-saga-5", "Saga", 6)
	if !ok || !equalIDs(vols, "saga-4") {
		t.Fatalf("vols = %v ok %v", volumeIDs(vols), ok)
	}
}

// The walk is taken in the reading series (the membership with no ordering_of),
// not a variant order listed first.
func TestEarlierVolumesWalksTheReadingOrder(t *testing.T) {
	s := saga()
	s.work["saga-5"] = workRow{title: "Saga Five", memberships: []SeriesRef{
		{ID: "s-chrono", Name: "Saga (chronological)", Position: "1", OrderingOf: "s"},
		{ID: "s", Name: "Saga", Position: "5"},
	}}
	s.seriesWorks["s-chrono"] = []string{"saga-5", "saga-1", "saga-4"}
	c, _ := newMeta(t, s)
	vols, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 6)
	if !ok || !equalIDs(vols, "saga-4") {
		t.Fatalf("vols = %v ok %v, want the primary order's book 4", volumeIDs(vols), ok)
	}
}

// watch is a work listed in two series, Discworld (as book 15) and City Watch (as
// book 2), each with an earlier volume carrying sidecars.
func watch() *metaServer {
	return &metaServer{
		work: map[string]workRow{
			"dw-14": {title: "Pyramids", seriesName: "Discworld", seriesPos: "14", c: true},
			"cw-1":  {title: "Guards! Guards!", seriesName: "City Watch", seriesPos: "1", r: true},
			"cw-2": {title: "Men at Arms", memberships: []SeriesRef{
				{ID: "dw", Name: "Discworld", Position: "15"},
				{ID: "cw", Name: "City Watch", Position: "2"},
			}},
		},
		seriesWorks: map[string][]string{"dw": {"dw-14", "cw-2"}, "cw": {"cw-1", "cw-2"}},
	}
}

// A work in two series walks the one the book is stored under, by the tolerant
// series-name rule (case, punctuation, a leading article, a trailing "Series"),
// never the work's first membership.
func TestEarlierVolumesWalksTheBooksSeries(t *testing.T) {
	c, _ := newMeta(t, watch())
	for stored, want := range map[string]string{
		"City Watch": "cw-1", "the city-watch series": "cw-1", "CITY WATCH": "cw-1",
		"Discworld": "dw-14", "Discworld Series": "dw-14",
	} {
		vols, inSeries, ok := c.EarlierVolumes(context.Background(), "cw-2", stored, 6)
		if !ok || !inSeries || !equalIDs(vols, want) {
			t.Errorf("stored as %q: vols = %v inSeries %v ok %v, want %s", stored, volumeIDs(vols), inSeries, ok, want)
		}
	}
}

// A book stored in a series none of the work's memberships is named after walks
// nothing, and says so (inSeries false), as does a work with no series at all.
func TestEarlierVolumesNoMembershipOfTheBooksSeries(t *testing.T) {
	s := watch()
	s.work["loner"] = workRow{title: "Loner", c: true}
	c, _ := newMeta(t, s)
	for _, tc := range []struct{ id, stored string }{
		{"cw-2", "Ankh-Morpork Tales"}, {"cw-2", ""}, {"cw-2", "!!"}, {"loner", "City Watch"}, {"missing", "City Watch"},
	} {
		vols, inSeries, ok := c.EarlierVolumes(context.Background(), tc.id, tc.stored, 6)
		if !ok || inSeries || vols != nil {
			t.Errorf("%q stored as %q: vols = %v inSeries %v ok %v, want nothing, not in series", tc.id, tc.stored, volumeIDs(vols), inSeries, ok)
		}
	}
	if got := s.reqCount("series"); got != 0 {
		t.Errorf("a series listing was read %d times for a book in none of the work's series", got)
	}
}

// A single-series work walks as before when the stored name matches it.
func TestEarlierVolumesSingleSeriesUnchanged(t *testing.T) {
	c, _ := newMeta(t, saga())
	vols, inSeries, ok := c.EarlierVolumes(context.Background(), "saga-5", "saga", 6)
	if !ok || !inSeries || !equalIDs(vols, "saga-4") {
		t.Fatalf("vols = %v inSeries %v ok %v, want saga-4", volumeIDs(vols), inSeries, ok)
	}
}

// The spoiler bound: metaserve sorts a listing by each position's numeric start,
// so an omnibus reaching the work, a same-position copy of it and a member with no
// numeric position (sorted first) all come before it. None is ever read; the walk
// goes past them to the volumes that end before the work starts.
func TestEarlierVolumesSkipsMembersThatReachTheWork(t *testing.T) {
	s := saga()
	s.work["guide"] = workRow{title: "Saga Companion", seriesName: "Saga", seriesPos: "x", c: true, r: true}
	s.work["omnibus"] = workRow{title: "Saga 1-6", seriesName: "Saga", seriesPos: "1-6", c: true, r: true}
	s.work["saga-5b"] = workRow{title: "Saga Five (another edition)", seriesName: "Saga", seriesPos: "5", c: true, r: true}
	s.work["saga-4"] = workRow{title: "Saga Four", seriesName: "Saga", seriesPos: "4"}
	s.seriesWorks["s"] = []string{"guide", "saga-1", "omnibus", "saga-2", "saga-3", "saga-4", "saga-5b", "saga-5"}
	var mu sync.Mutex
	read := map[string]bool{}
	s.onWorks = func(id string) {
		mu.Lock()
		read[id] = true
		mu.Unlock()
	}
	c, _ := newMeta(t, s)
	vols, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 6)
	if !ok || !equalIDs(vols, "saga-4", "saga-3", "saga-2", "saga-1") {
		t.Fatalf("vols = %v ok %v, want saga-4 back to saga-1 and nothing that reaches book 5", volumeIDs(vols), ok)
	}
	mu.Lock()
	reached := read["omnibus"] || read["saga-5b"] || read["guide"]
	mu.Unlock()
	if reached {
		t.Fatalf("a member reaching the work was read: %v", read)
	}
	// A work whose own position has no number can't be placed: nothing earlier.
	s.work["saga-5"] = workRow{title: "Saga Five", seriesName: "Saga", seriesPos: "x"}
	c, _ = newMeta(t, s)
	if vols, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 6); !ok || len(vols) != 0 {
		t.Fatalf("an unplaced work: vols = %v ok %v", volumeIDs(vols), ok)
	}
}

func TestPositionSpan(t *testing.T) {
	for pos, want := range map[string][3]float64{"3": {3, 3, 1}, " 2.5 ": {2.5, 2.5, 1}, "1-3.5": {1, 3.5, 1}, "0.5-4": {0.5, 4, 1},
		"": {}, "x": {}, "3a": {}, "4-2": {}, "1-": {}, "-3": {}} {
		start, end, ok := positionSpan(pos)
		if ok != (want[2] == 1) || ok && (start != want[0] || end != want[1]) {
			t.Errorf("positionSpan(%q) = %v, %v, %v; want %v", pos, start, end, ok, want)
		}
	}
}

// Nothing earlier is a settled answer: a first volume, a work with no series, a
// work its listing doesn't name, an unknown work, a disabled client.
func TestEarlierVolumesNothingEarlier(t *testing.T) {
	s := saga()
	s.work["loner"] = workRow{title: "Loner", c: true}
	s.work["stray"] = workRow{title: "Stray", seriesName: "Saga", seriesPos: "9"}
	c, _ := newMeta(t, s)
	for _, id := range []string{"saga-1", "loner", "stray", "missing", ""} {
		if vols, _, ok := c.EarlierVolumes(context.Background(), id, "Saga", 6); !ok || len(vols) != 0 {
			t.Errorf("%q: vols = %v ok %v, want none, ok", id, volumeIDs(vols), ok)
		}
	}
	if vols, _, ok := NewClient("").EarlierVolumes(context.Background(), "saga-5", "Saga", 6); !ok || vols != nil {
		t.Errorf("disabled: vols = %v ok %v", vols, ok)
	}
}

// A walked volume that can't be read fails the walk (never a guess past it),
// and nothing is remembered: the next walk, the volume back, answers.
func TestEarlierVolumesFailedVolumeIsNotOK(t *testing.T) {
	s := saga()
	s.work["saga-4"] = workRow{title: "Saga Four", seriesName: "Saga", seriesPos: "4", fail: true}
	c, _ := newMeta(t, s)
	if vols, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 6); ok || vols != nil {
		t.Fatalf("vols = %v ok %v, want a failed walk", volumeIDs(vols), ok)
	}
	s.work["saga-4"] = workRow{title: "Saga Four", seriesName: "Saga", seriesPos: "4", c: true}
	if vols, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 6); !ok || !equalIDs(vols, "saga-4") {
		t.Fatalf("after recovery: vols = %v ok %v", volumeIDs(vols), ok)
	}
}

// A series listing that can't be read fails the walk too.
func TestEarlierVolumesFailedSeriesIsNotOK(t *testing.T) {
	s := saga()
	s.seriesWorks = nil // the listing 404s
	c, _ := newMeta(t, s)
	if _, _, ok := c.EarlierVolumes(context.Background(), "saga-5", "Saga", 6); ok {
		t.Fatal("an unreadable listing walked ok")
	}
}

func TestCarryoverSidecarsReadsTheFullCards(t *testing.T) {
	s := saga()
	s.work["saga-1"] = workRow{title: "Saga One", seriesName: "Saga", seriesPos: "1", sidecars: `"characters":[` +
		`{"id":"a","name":"Ana","aliases":["The Smith"],"role":"protagonist","reveal":{"chapter":1},"description":"A smith."}],` +
		`"recaps":[{"through":{"chapter":0},"scope":"series","text":"Before."},{"through":{"chapter":9},"text":"After nine."}],` +
		`"recap_summary":{"in_short":"Short.","ending":"Ana wins."}`}
	c, _ := newMeta(t, s)
	got, err := c.CarryoverSidecars(context.Background(), "saga-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.WorkID != "saga-1" || got.Title != "Saga One" || len(got.Characters) != 1 || got.Characters[0].Role != "protagonist" ||
		got.Characters[0].Description != "A smith." || got.Characters[0].Aliases[0] != "The Smith" ||
		len(got.Recaps) != 2 || got.Recaps[0].Scope != "series" || got.Recaps[1].Through != 9 ||
		got.InShort != "Short." || got.Ending != "Ana wins." || got.Empty() {
		t.Fatalf("sidecars = %+v", got)
	}
	// Uncached: a second read asks again.
	before := s.reqCount("works")
	if _, err := c.CarryoverSidecars(context.Background(), "saga-1"); err != nil || s.reqCount("works") != before+1 {
		t.Fatalf("second read: err %v, works requests %d -> %d", err, before, s.reqCount("works"))
	}
	if _, err := c.CarryoverSidecars(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: err = %v", err)
	}
	if _, err := NewClient("").CarryoverSidecars(context.Background(), "saga-1"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled: err = %v", err)
	}
	if (VolumeSidecars{}).Empty() == false {
		t.Fatal("zero sidecars not empty")
	}
}
