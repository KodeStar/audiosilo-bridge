package transfer

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/link"
)

// waitLibraries is a mapping registry a test changes between MappingWait's
// looks.
type waitLibraries struct {
	lib     link.Library
	listed  bool
	st      link.LibraryStatus
	checked bool
}

func (l *waitLibraries) Library(int64) (link.Library, bool)      { return l.lib, l.listed }
func (l *waitLibraries) Status(int64) (link.LibraryStatus, bool) { return l.st, l.checked }

// mappingWaitTest is a MappingWait over libs whose Wait records each wait and
// returns next's error (no next: an unexpected wait); said lists the progress
// codes it reported.
type mappingWaitTest struct {
	libs    *waitLibraries
	pairing jobs.Pairing
	waits   []time.Duration
	said    []string
	next    func(n int) error
}

var (
	errTestGone        = errors.New("pairing gone")
	errTestNotWritable = errors.New("not writable")
)

func (x *mappingWaitTest) wait() MappingWait {
	return MappingWait{
		Libraries:   x.libs,
		Mount:       func(int64, string) (string, bool) { return "/mnt/books", true },
		Pairing:     func() jobs.Pairing { return x.pairing },
		PairingGone: errTestGone,
		NotWritable: func(why string) error { return errors.Join(errTestNotWritable, errors.New(why)) },
		Wait: func(_ context.Context, d time.Duration) error {
			x.waits = append(x.waits, d)
			if x.next == nil {
				return errors.New("an unexpected wait")
			}
			return x.next(len(x.waits))
		},
		Report: func(_ *jobs.Reporter, pr jobs.Progress) { x.said = append(x.said, pr.Code) },
	}
}

func newMappingWaitTest() *mappingWaitTest {
	return &mappingWaitTest{
		libs: &waitLibraries{lib: link.Library{ID: 3, Name: "Books", Root: "/srv/books"}, listed: true,
			st:      link.LibraryStatus{LibraryID: 3, MountPath: "/mnt/books", Mapped: true, Writable: true},
			checked: true},
		pairing: jobs.Pairing{ID: "p1", ServerID: "srv"},
	}
}

var waitJob = jobs.ClaimedUnder(jobs.Job{ID: 9, Kind: "audible.import"}, "srv", "p1")

// A checked, writable mapping under the claim's pairing is handed over at
// once; anything else the job may never write to is refused before it looks
// at the mapping again.
func TestMappingWaitMapped(t *testing.T) {
	x := newMappingWaitTest()
	lib, mount, err := x.wait().Mapped(t.Context(), waitJob, 3, jobs.LocalReporter(), "placing", true)
	if err != nil || lib.ID != 3 || mount != "/mnt/books" || len(x.waits) != 0 {
		t.Fatalf("Mapped = %v, %q, %v after waits %v", lib, mount, err, x.waits)
	}

	for name, change := range map[string]func(x *mappingWaitTest){
		"another pairing":    func(x *mappingWaitTest) { x.pairing.ID = "p2" },
		"another server":     func(x *mappingWaitTest) { x.pairing.ServerID = "other" },
		"no such library":    func(x *mappingWaitTest) { x.libs.listed = false },
		"a podcast library":  func(x *mappingWaitTest) { x.libs.lib.Kind = "podcasts" },
		"strict, unwritable": func(x *mappingWaitTest) { x.libs.st.Writable = false },
	} {
		x := newMappingWaitTest()
		change(x)
		_, mount, err := x.wait().Mapped(t.Context(), waitJob, 3, jobs.LocalReporter(), "placing", true)
		want := errTestNotWritable
		if name == "another pairing" || name == "another server" {
			want = errTestGone
		}
		if !errors.Is(err, want) || mount != "" || len(x.waits) != 0 {
			t.Errorf("%s: Mapped = %q, %v after waits %v, want %v at once", name, mount, err, x.waits, want)
		}
	}
}

// A job that may wait parks not_writable and gives its slot back while its
// library can't be written, then takes a slot again and is handed the mount
// once it can.
func TestMappingWaitParksAndReclaims(t *testing.T) {
	x := newMappingWaitTest()
	x.libs.st.Writable = false
	rep := jobs.LocalReporter()
	x.next = func(n int) error {
		if !rep.Yielded() {
			t.Errorf("wait %d: the job kept its slot while parked", n)
		}
		if n == 2 {
			x.libs.st.Writable = true
		}
		return nil
	}
	lib, mount, err := x.wait().Mapped(t.Context(), waitJob, 3, rep, "placing", false)
	if err != nil || lib.ID != 3 || mount != "/mnt/books" {
		t.Fatalf("Mapped = %v, %q, %v", lib, mount, err)
	}
	if !slices.Equal(x.waits, []time.Duration{MappingPoll, MappingPoll}) {
		t.Errorf("waits %v, want two of MappingPoll", x.waits)
	}
	want := []string{jobs.SayLibraryNotWritable, jobs.SayLibraryNotWritable, jobs.SayDownloadWait}
	if !slices.Equal(x.said, want) {
		t.Errorf("said %v, want %v", x.said, want)
	}
	if rep.Yielded() || !rep.HoldsSlot() {
		t.Error("the job went on without its slot back")
	}
}

// A check that hasn't come, or doesn't stand, is waited for: the slot is
// given back only for one that failed (an outage may last), and a wait that
// ends (the job's cancel) ends the job.
func TestMappingWaitWaitsForTheCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		st    link.LibraryStatus
		yield bool
	}{
		{"no check yet", link.LibraryStatus{}, false},
		{"a check that failed", link.LibraryStatus{Error: "the server didn't answer"}, true},
	} {
		x := newMappingWaitTest()
		x.libs.st, x.libs.checked = tc.st, false
		rep := jobs.LocalReporter()
		cancelled := errors.New("cancelled")
		x.next = func(int) error {
			if rep.Yielded() != tc.yield {
				t.Errorf("%s: yielded %t, want %t", tc.name, rep.Yielded(), tc.yield)
			}
			return cancelled
		}
		if _, _, err := x.wait().Mapped(t.Context(), waitJob, 3, rep, "placing", true); !errors.Is(err, cancelled) {
			t.Errorf("%s: Mapped = %v, want the wait's error", tc.name, err)
		}
		if !slices.Equal(x.said, []string{jobs.SayMappingWait}) {
			t.Errorf("%s: said %v", tc.name, x.said)
		}
	}
}
