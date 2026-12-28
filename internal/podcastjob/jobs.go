// Package podcastjob runs the light podcast.subscribe and podcast.poll jobs.
package podcastjob

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/fsutil"
	"github.com/kodestar/audiosilo-bridge/internal/jobs"
	"github.com/kodestar/audiosilo-bridge/internal/link"
	"github.com/kodestar/audiosilo-bridge/internal/mapping"
	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
	"github.com/kodestar/audiosilo-bridge/internal/secrets"
	"github.com/kodestar/audiosilo-bridge/internal/store"
	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
)

const SubscribeKind = "podcast.subscribe"
const PollKind = "podcast.poll"

type Libraries interface {
	Library(int64) (link.Library, bool)
	Status(int64) (link.LibraryStatus, bool)
	Statuses() []link.LibraryStatus
}
type Server interface {
	RescanPodcast(context.Context, int64, string) (*link.PodcastRescan, error)
}
type Fetcher interface {
	Fetch(context.Context, netguard.Request) (*netguard.Response, error)
}
type Options struct {
	DB              *store.DB
	Libraries       Libraries
	Mount           mapping.MountFunc
	Server          func() Server
	Vault           secrets.Store
	Fetcher         Fetcher
	MaxFeedBytes    int64
	MaxEpisodeBytes int64
	DataDir         string
	Probe           ProbeFunc
	Streamer        Streamer
	// ChaptersTimeout bounds the GET of an episode's <podcast:chapters>
	// JSON (default chaptersTimeout).
	ChaptersTimeout time.Duration
	Wait            func(context.Context, time.Duration) error
	Fault           podcast.Boundary // the journal's boundaries, "load" when a resume's start checks its partial (loadCheckpoint), "partial" when a resume checks it before the ranged GET, "append" before the append opens it, and "rehash" before a download is read back (written)
	BudgetNow       func() time.Time
	AfterFunc       func(time.Duration, func()) Timer
	Version         string
	ServerID        func() string
	Now             func() time.Time
	// CheckPoll is how often a job claimed before its library's mapping check
	// looks for the result (default 1 s), and how often one waiting for a
	// check that stands, or a folder that answers, looks again.
	CheckPoll time.Duration
	// WriteProbe probes a folder for writing (default mapping.ProbeWritable,
	// bounded by mapping.LookTimeout).
	WriteProbe func(dir string) error
}

// service is the podcast jobs' shared work: o, and the state every run shares
// (shared). A job's run works through its own view (forJob).
type service struct {
	o Options
	*shared
	// claimHash is the pairing hash a fetch's claim was made under
	// (recorded at its claim by SealParams; a run started
	// without one pins the hash it starts under): its download records are
	// that pairing's (pairHash), so a job whose pairing has ended since is
	// still released where its records are. "" for every other view.
	claimHash string
}
type shared struct {
	mu    sync.Mutex
	locks map[string]*lock
	// indexed holds the shows whose current feed.json the server indexed since
	// this start: a poll asks for a rescan of any other, so an index update a
	// failed job left owed is not lost when the feed stays the same.
	indexed map[string]bool
	// asks counts the requests for a feed since this start, in the order they go
	// out (ask), and saved holds, per show (its id), that of the poll or follow
	// whose answer its feed.json is (current): a poll, which fetches without the
	// show's lock, never saves its answer over a later one a follow saved meanwhile.
	asks  int64
	saved map[string]int64
	// swept is when SweepPartials last started a whole-library sweep.
	swept time.Time
	// recMu guards migrated, the pairings whose records an older Bridge
	// named by path alone were renamed by show this start (migrateRecords).
	recMu    sync.Mutex
	migrated map[string]bool
	// unfound holds, until when, the show folders that could not be read and
	// whose show no other folder held (lockShow): the next jobs there fail
	// without searching the whole library again.
	unfound map[string]time.Time
	// owners is, per library folder, the show each show folder's feed.json
	// named when relocate last searched there in vain. An inner map never
	// changes once set.
	owners map[string]map[string]owner
	// readings holds, per show, its public feed as last read for a download
	// (askFeed), silent since when a show's feed has not answered (heard), and
	// gets when an episode's last GET ended without its file (noteGet).
	readings map[string]reading
	silent   map[string]time.Time
	gets     map[string]time.Time
	// placeMu guards the shows' places in the database (setPlaces).
	placeMu sync.Mutex
}

// owner is a feed.json as it was right before it was read, and the show it
// names.
type owner struct {
	file os.FileInfo
	show string
}

// forJob is the service as job's run sees it: its show rows, artwork, locks
// and download records keyed by the job's own server (jobs.Job.KeyServer),
// never the pairing's now, and the server's link and libraries only while the
// link reaches that server (jobs.Link). A job of a server the Bridge is no
// longer paired with writes nothing under the new pairing, nor sends it
// anything (BR-LINK-RULE). The service itself for a job no runner claimed.
func (s *service) forJob(job jobs.Job) *service {
	id := job.ServerID()
	// A view's own (a run's, which may have pinned the pairing it started
	// under over its claim's) wins over the one sealed in the params.
	hash := s.claimHash
	if hash == "" {
		hash = claimHashOf(job)
	}
	if id == "" {
		if hash == s.claimHash {
			return s
		}
		v := *s
		v.claimHash = hash
		return &v
	}
	o := s.o
	o.ServerID = func() string { return id }
	server := s.o.Server
	reaches := func() bool { return server != nil && jobs.Link(job, server()) != nil }
	if server != nil {
		// The link is read once: checked and then read again, a pairing with
		// another server in between would hand the job that server's link.
		o.Server = func() Server { return jobs.Link(job, server()) }
	}
	if s.o.Libraries != nil {
		o.Libraries = jobLibraries{s.o.Libraries, reaches}
	}
	return &service{o: o, shared: s.shared, claimHash: hash}
}

// jobLibraries are a job's view of the server's libraries: none while the
// link doesn't reach the job's server (another server's libraries share ids
// with its own).
type jobLibraries struct {
	Libraries
	reaches func() bool
}

func (l jobLibraries) Library(id int64) (link.Library, bool) {
	if !l.reaches() {
		return link.Library{}, false
	}
	return l.Libraries.Library(id)
}

func (l jobLibraries) Status(id int64) (link.LibraryStatus, bool) {
	if !l.reaches() {
		return link.LibraryStatus{}, false
	}
	return l.Libraries.Status(id)
}

func (l jobLibraries) Statuses() []link.LibraryStatus {
	if !l.reaches() {
		return nil
	}
	return l.Libraries.Statuses()
}

type lock struct {
	gate  chan struct{}
	users int
}
type Subscribe struct{ s *service }
type Poll struct{ s *service }

func New(o Options) *Subscribe {
	if o.MaxFeedBytes <= 0 {
		o.MaxFeedBytes = 32 << 20
	}
	if o.BudgetNow == nil {
		o.BudgetNow = time.Now
	}
	if o.AfterFunc == nil {
		o.AfterFunc = func(d time.Duration, fn func()) Timer { return time.AfterFunc(d, fn) }
	}
	if o.MaxEpisodeBytes <= 0 {
		o.MaxEpisodeBytes = 1024 << 20
	}
	if o.Wait == nil {
		o.Wait = timeutil.SleepCtx
	}
	if o.Probe == nil {
		o.Probe = LocalProbe("ffprobe")
	}
	if o.Streamer == nil {
		o.Streamer, _ = o.Fetcher.(Streamer)
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.ServerID == nil {
		o.ServerID = func() string { return "" }
	}
	if o.CheckPoll <= 0 {
		o.CheckPoll = time.Second
	}
	if o.WriteProbe == nil {
		o.WriteProbe = mapping.ProbeWritable
	}
	return &Subscribe{s: &service{o: o, shared: &shared{locks: map[string]*lock{}, indexed: map[string]bool{}, saved: map[string]int64{}, migrated: map[string]bool{}, unfound: map[string]time.Time{}, owners: map[string]map[string]owner{}, readings: map[string]reading{}, silent: map[string]time.Time{}, gets: map[string]time.Time{}}}}
}
func (h *Subscribe) PollJob() *Poll { return &Poll{s: h.s} }
func (h *Subscribe) Kind() string   { return SubscribeKind }
func (h *Subscribe) Lane() string   { return jobs.LaneLight }
func (h *Poll) Kind() string        { return PollKind }
func (h *Poll) Lane() string        { return jobs.LaneLight }

// ServerQueued: the server queues and schedules podcast jobs again itself.
func (h *Subscribe) ServerQueued() bool { return true }
func (h *Poll) ServerQueued() bool      { return true }

type subscribeParams struct {
	FeedURL       string `json:"feed_url"`
	FeedURLSHA256 string `json:"feed_url_sha256"`
	FeedHost      string `json:"feed_host"`
	Private       bool   `json:"private"`
	ShowPath      string `json:"show_path"`
	ShowID        string `json:"show_id,omitempty"`
}

// SealParams is called before RecordClaim. Run receives only the sealed form.
func (h *Subscribe) SealParams(job jobs.Job) (json.RawMessage, error) {
	var p subscribeParams
	if json.Unmarshal(job.Params, &p) != nil {
		return nil, &jobs.SealFailure{Code: "invalid_feed_url", Message: "The feed request is invalid."}
	}
	norm, err := podcast.NormalizeFeedURL(p.FeedURL)
	if err != nil {
		return nil, &jobs.SealFailure{Code: "invalid_feed_url", Message: "The feed URL is invalid."}
	}
	p.FeedURL = norm
	p.Private = p.Private || podcast.IsPrivateFeedURL(norm)
	p.FeedURLSHA256 = podcast.FeedURLHash(norm)
	p.FeedHost = podcast.FeedHost(norm)
	if p.Private {
		if err := h.s.o.Vault.Set(h.s.jobSecret(job), norm); err != nil {
			return nil, &jobs.SealFailure{Code: "write_failed", Message: "The private feed credentials could not be sealed."}
		}
		p.FeedURL = ""
	}
	return json.Marshal(p)
}

// Abandon deletes the job's sealed feed URL: its own server's, and the
// legacy name's only when the URL sealed there is the job's own (a public
// feed's job sealed none there).
func (h *Subscribe) Abandon(_ context.Context, job jobs.Job) {
	_ = h.s.o.Vault.Delete(h.s.jobSecret(job))
	var p subscribeParams
	if json.Unmarshal(job.Params, &p) == nil && p.Private {
		if legacy := h.s.legacyJobSecret(job, p.FeedURLSHA256); legacy != "" {
			_ = h.s.o.Vault.Delete(legacy)
		}
	}
}

// jobSecret names job's sealed feed URL, keyed by the job's own server
// (KeyServer): another server's job of the same id and attempt seals, reads
// and deletes its own.
func (s *service) jobSecret(job jobs.Job) string {
	return secrets.PodcastJobName(job.KeyServer(s.o.ServerID()), job.ID, job.Attempt)
}

// legacyJobSecret is the name an earlier Bridge sealed job's feed URL under
// (its id and attempt, no server), when the URL sealed there is job's own:
// hash, the sealed params' feed_url_sha256, is that URL's. Only then is it
// read (a claim sealed before an upgrade, resumed after it) or deleted for
// job: another server's job of the same id and attempt sealed its own URL
// there. "" when it isn't job's, or is jobSecret.
func (s *service) legacyJobSecret(job jobs.Job, hash string) string {
	name := secrets.PodcastLegacyJobName(job.ID, job.Attempt)
	if hash == "" || name == s.jobSecret(job) {
		return ""
	}
	if v, err := s.o.Vault.Get(name); err != nil || v == "" || podcast.FeedURLHash(v) != hash {
		return ""
	}
	return name
}

// sealedJobSecret is where job's private feed URL is sealed: jobSecret, or,
// with nothing there, the legacy name when it holds the job's own URL.
func (s *service) sealedJobSecret(job jobs.Job, hash string) string {
	name := s.jobSecret(job)
	if v, err := s.o.Vault.Get(name); err == nil && v == "" {
		if legacy := s.legacyJobSecret(job, hash); legacy != "" {
			return legacy
		}
	}
	return name
}

func (h *Subscribe) Run(parent context.Context, job jobs.Job, rep *jobs.Reporter) (any, error) {
	defer func() {
		if parent.Err() == nil || !jobs.Resumes(parent) {
			h.Abandon(parent, job)
		}
	}()
	return outcome((&Subscribe{s: h.s.forJob(job)}).run(parent, job, rep))
}
func (h *Poll) Run(parent context.Context, job jobs.Job, rep *jobs.Reporter) (any, error) {
	return outcome((&Poll{s: h.s.forJob(job)}).run(parent, job, rep))
}

// ceiling bounds a subscribe's or a poll's work before and after its feed's
// fetch, which has a bound of its own (netguard.PatientLimit: a slow feed that
// keeps moving), so a slow feed never leaves its save short of time: a
// subscribe's starts once it holds its lock and again once it has the feed, a
// poll's once it has the feed and its show's lock again (that wait has a
// ceiling of its own). The wait for the library's mapping check is bounded by
// one more ceiling, which a poll's first wait for its show shares (a
// subscribe's for its library waits on that follow's own ceiling). No job holds
// a show's lock while it fetches a feed. A retain's covers its whole run.
const ceiling = 3 * time.Minute

func (s *service) acquire(ctx context.Context, key string) (func(), error) {
	s.mu.Lock()
	l := s.locks[key]
	if l == nil {
		l = &lock{gate: make(chan struct{}, 1)}
		s.locks[key] = l
	}
	l.users++
	s.mu.Unlock()
	drop := func() {
		s.mu.Lock()
		l.users--
		if l.users == 0 {
			delete(s.locks, key)
		}
		s.mu.Unlock()
	}
	select {
	case l.gate <- struct{}{}:
		return func() { <-l.gate; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

// library is the job's podcast library and the mount it writes at. A job
// claimed before the library's mapping check has a result for that mount (the
// first claims after a start run beside the first check) waits for it, as
// generate's waitMapped does, within the job's ceiling, and so does one whose
// check doesn't stand (errMappingUnknown).
func (s *service) library(ctx context.Context, job jobs.Job, rep *jobs.Reporter) (link.Library, string, error) {
	return s.libraryFor(ctx, false, job, rep)
}

// libraryFor is library; slot (a podcast.fetch) gives the job's lane slot back
// while its wait may last (yieldSlot), for the caller to take again.
func (s *service) libraryFor(ctx context.Context, slot bool, job jobs.Job, rep *jobs.Reporter) (link.Library, string, error) {
	if job.LibraryID == nil {
		return link.Library{}, "", fail("not_podcast_library", "This job needs a podcast library.")
	}
	for {
		lib, ok := s.o.Libraries.Library(*job.LibraryID)
		if !ok || lib.LibraryKind() != "podcasts" {
			return lib, "", fail("not_podcast_library", "This job needs a podcast library.")
		}
		mount, _ := s.o.Mount(lib.ID, lib.Root)
		err := s.writable(lib, mount)
		if !errors.Is(err, errMappingUnknown) {
			return lib, mount, err
		}
		rep.Progress(waitingFor(err))
		if slot {
			s.yieldSlot(rep, lib, err)
		}
		if err := timeutil.SleepCtx(ctx, s.o.CheckPoll); err != nil {
			return lib, "", err
		}
	}
}

// fetchLibrary is library for a podcast.fetch, which holds the lane's one
// download slot: it gives the slot back while its wait may last, and takes one
// again before it goes on, then looks at the mapping again (the wait for the
// slot may have been long), each look's wait within a ceiling of its own.
func (s *service) fetchLibrary(ctx context.Context, job jobs.Job, rep *jobs.Reporter) (link.Library, string, error) {
	for {
		wait, stop := context.WithTimeout(ctx, ceiling)
		lib, mount, err := s.libraryFor(wait, true, job, rep)
		stop()
		if err != nil || !rep.Yielded() {
			return lib, mount, err
		}
		if err := s.reclaim(ctx, rep); err != nil {
			return lib, "", err
		}
	}
}

// yieldSlot gives a podcast.fetch's lane slot back (jobs.Reporter.Yield) while
// it waits on undecided, a wait that may last as long as an outage does: a
// folder that doesn't answer, or a mapping whose last check doesn't stand (the
// server or the folder didn't answer it, or it is too old). The lane holds one
// download, so an Audible import or a LibriVox recording into another library
// runs meanwhile, as it does beside a waiting librivox.fetch. Not while the
// library merely has no check yet (the first one after a start is seconds
// away): the fetch would only queue behind a download claimed after it.
func (s *service) yieldSlot(rep *jobs.Reporter, lib link.Library, undecided error) {
	if !errors.Is(undecided, errFolderSlow) {
		if st, stands := s.o.Libraries.Status(lib.ID); stands || st.Error == "" {
			return
		}
	}
	rep.Yield()
}

// reclaim takes a lane slot again after yieldSlot, before the fetch goes on,
// so downloads still go one at a time. ctx is the job's own, not a wait's
// ceiling: the Bridge's other download may take long.
func (s *service) reclaim(ctx context.Context, rep *jobs.Reporter) error {
	rep.Progress(jobs.Progress{Step: "waiting", Code: jobs.SayDownloadWait})
	return rep.Reclaim(ctx)
}

// errMappingUnknown is writable's answer while no check of the library's
// mapping stands at the mount the job writes at (none yet, one the server
// didn't answer, one whose look at the folder timed out, or one too old:
// mapping.Registry.Status), which says nothing about the mapping: a job waits
// for one (library, beforeWrite, lockForWrite), a sweep skips the library.
var errMappingUnknown = fail("library_not_writable", "The podcast library's mapping has no check that stands yet.")

// errFolderSlow is writeNow's answer when a folder gave its write probe no
// answer within mapping.LookTimeout (a disk spinning up, a mount that hangs),
// which says nothing about the folder: a job waits and probes again.
var errFolderSlow = fail("library_not_writable", "The podcast folder did not answer in time.")

// undecided reports whether err says nothing either way about a write
// (errMappingUnknown, errFolderSlow): the job waits and looks again.
func undecided(err error) bool {
	return errors.Is(err, errMappingUnknown) || errors.Is(err, errFolderSlow)
}

// writable is nil when the library is still a podcast library at mount, its
// check standing, mapped and writable there; errMappingUnknown while no check
// stands; else the job's failure.
func (s *service) writable(lib link.Library, mount string) error {
	current, ok := s.o.Libraries.Library(lib.ID)
	if !ok || current.LibraryKind() != "podcasts" {
		return fail("not_podcast_library", "This job needs a podcast library.")
	}
	now, _ := s.o.Mount(lib.ID, current.Root)
	if now != mount {
		return fail("library_not_writable", "The podcast library must be checked, mapped and writable.")
	}
	st, ok := s.o.Libraries.Status(lib.ID)
	switch {
	case !ok || st.MountPath != mount:
		return errMappingUnknown
	case !st.Mapped || !st.Writable:
		return fail("library_not_writable", "The podcast library must be checked, mapped and writable.")
	}
	return nil
}

// writeNow is one look at whether rel's folder may be written, without a wait:
// writable, then a write probe of the folder. It is nil, the job's failure (a
// standing "not mapped" or "not writable", a probe the folder refused), or,
// when nothing says either way, errMappingUnknown or errFolderSlow (undecided).
func (s *service) writeNow(lib link.Library, mount, rel string) error {
	full, err := mapping.SafeJoin(mount, rel)
	if err != nil {
		return fail("write_failed", "The podcast path is invalid.")
	}
	if err := s.writable(lib, mount); err != nil {
		return err
	}
	switch err := s.o.WriteProbe(full); {
	case err == nil:
		return nil
	case errors.Is(err, fsutil.ErrStatTimeout):
		return errFolderSlow
	}
	return fail("library_not_writable", "The podcast folder is not writable.")
}

// beforeWrite is writeNow, looked at again every CheckPoll while it is
// undecided, for at most a ceiling within ctx: neither a mapping with no check
// standing nor a probe the folder doesn't answer in time says anything, so
// only a standing "not mapped" or "not writable", or a refused probe, fails
// the job. A wait that ends unanswered is ctx's error (bridge_lost, outcome),
// not library_not_writable. A caller that holds a show's lock keeps it through
// the wait, so only the jobs whose time under that lock one ceiling bounds
// anyway wait here (a follow's and a poll's save); a fetch, whose work is
// bounded by its episode's hours, and a retain wait without the lock
// (lockForWrite), and so does every job whose show's read takes a renamed
// folder in (adopt, lockShowToWrite).
func (s *service) beforeWrite(ctx context.Context, lib link.Library, mount, rel string) error {
	return s.awaitWrite(ctx, nil, lib, mount, rel)
}

// awaitWrite is beforeWrite for a job that may hold a lane slot worth giving
// back: slot is a podcast.fetch's reporter (nil for the light jobs), whose
// slot is given back while the wait may last (yieldSlot) and taken again
// before the job goes on (reclaim, within ctx, the job's own), the folder then
// looked at once more, with a ceiling of its own. The slot's job reports a
// waiting step while it waits (waitingFor), and the step it was at again once
// the folder may be written.
func (s *service) awaitWrite(ctx context.Context, slot *jobs.Reporter, lib link.Library, mount, rel string) error {
	var was jobs.Progress
	if slot != nil {
		was = slot.Last()
	}
	for {
		err := s.writeDecided(ctx, slot, lib, mount, rel)
		if err != nil || slot == nil {
			return err
		}
		if !slot.Yielded() {
			// A wait it was at (the library's, fetchLibrary's) is over: it
			// isn't reported again.
			if was.Step != "" && was.Step != "waiting" {
				slot.Progress(was) // the same progress again is no change (Reporter.Progress)
			}
			return nil
		}
		if err := s.reclaim(ctx, slot); err != nil {
			return err
		}
	}
}

// writeDecided waits until writeNow is decided, at most a ceiling within ctx.
func (s *service) writeDecided(ctx context.Context, slot *jobs.Reporter, lib link.Library, mount, rel string) error {
	wait, stop := context.WithTimeout(ctx, ceiling)
	defer stop()
	for {
		err := s.writeNow(lib, mount, rel)
		if !undecided(err) {
			return err
		}
		if slot != nil {
			slot.Progress(waitingFor(err))
			s.yieldSlot(slot, lib, err)
		}
		if err := timeutil.SleepCtx(wait, s.o.CheckPoll); err != nil {
			return err
		}
	}
}

// waitingFor is the progress of a job waiting on undecided: the folder's
// answer (the page's "Waiting for the folder" too), or a mapping check that
// stands, as library reports it.
func waitingFor(undecided error) jobs.Progress {
	if errors.Is(undecided, errFolderSlow) {
		return jobs.Progress{Step: "waiting", Code: jobs.SayFolderWait}
	}
	return jobs.Progress{Step: "waiting", Code: jobs.SayMappingWait}
}

// lockForWrite takes the lock at key (a show's, or a fetch's own) once rel's
// folder may be written, and never waits for that under the lock, where every
// other job of the show would wait behind it: it waits without the lock
// (awaitWrite), takes the lock, and looks once more under it (writeNow);
// undecided again, it lets the lock go and waits again. slot is as
// awaitWrite's: a fetch never holds the lock while it waits for a lane slot
// either.
func (s *service) lockForWrite(ctx context.Context, slot *jobs.Reporter, key string, lib link.Library, mount, rel string) (unlock func(), _ error) {
	for {
		if err := s.awaitWrite(ctx, slot, lib, mount, rel); err != nil {
			return nil, err
		}
		unlock, err := s.acquire(ctx, key)
		if err != nil {
			return nil, err
		}
		if err = s.writeNow(lib, mount, rel); err == nil {
			return unlock, nil
		}
		unlock()
		if !undecided(err) {
			return nil, err
		}
		if err := timeutil.SleepCtx(ctx, s.o.CheckPoll); err != nil {
			return nil, err
		}
	}
}

// feedURL is a job's normalized feed URL: plain, or the vault entry secret
// when the show is private.
func (s *service) feedURL(plain string, private bool, secret, invalid string) (string, error) {
	if private {
		v, err := s.o.Vault.Get(secret)
		if err != nil || v == "" {
			return "", fail("feed_secret_missing", "The private feed secret is missing. Follow the feed again.")
		}
		plain = v
	}
	norm, err := podcast.NormalizeFeedURL(plain)
	if err != nil {
		return "", fail("invalid_feed_url", invalid)
	}
	return norm, nil
}

func (h *Subscribe) run(parent context.Context, job jobs.Job, rep *jobs.Reporter) (any, error) {
	s := h.s
	wait, stop := context.WithTimeout(parent, ceiling)
	lib, mount, err := s.library(wait, job, rep)
	stop()
	if err != nil {
		return nil, err
	}
	// A follow queued behind another one into the same library waits its turn
	// (that one is bounded by its own ceilings and its feed's), then gets a
	// whole ceiling: the wait never times it out unfetched.
	unlock, err := s.acquire(parent, s.o.ServerID()+"|"+lib.Root)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(parent, ceiling)
	defer cancel()
	var p subscribeParams
	if json.Unmarshal(job.Params, &p) != nil {
		return nil, fail("invalid_feed_url", "The feed request is invalid.")
	}
	secret := ""
	if p.Private {
		secret = s.sealedJobSecret(job, p.FeedURLSHA256)
	}
	feedURL, err := s.feedURL(p.FeedURL, p.Private, secret, "The feed URL is invalid.")
	if err != nil {
		return nil, err
	}
	if p.FeedURLSHA256 != "" && podcast.FeedURLHash(feedURL) != p.FeedURLSHA256 {
		return nil, fail("feed_secret_missing", "The private feed secret does not match this request.")
	}
	root, err := os.OpenRoot(mount)
	if err != nil {
		return nil, fail("library_not_writable", "The podcast library could not be opened.")
	}
	defer func() { _ = root.Close() }()
	entries, err := readDir(root)
	if err != nil {
		return nil, fail("write_failed", "The podcast library could not be read.")
	}
	rows, err := s.cache(ctx, root, lib, entries)
	if err != nil {
		return nil, fail("write_failed", "The podcast cache could not be rebuilt.")
	}
	show, f, renamed, err := s.find(root, entries, rows, p, feedURL)
	if err != nil {
		return nil, err
	}
	created, done := f == nil, false
	asked := "" // the address a followed show had as its feed was asked for
	if !created {
		asked = f.FeedURLSHA256
		current := f.FeedURL
		if f.Private {
			current, _ = s.o.Vault.Get(secrets.PodcastFeedName(f.ShowID))
		}
		if norm, e := podcast.NormalizeFeedURL(current); e == nil && podcast.FeedURLHash(norm) == f.FeedURLSHA256 {
			feedURL = norm
		}
	}
	rep.Progress(jobs.Progress{Step: "fetching", Code: jobs.SayFetchingFeed})
	ask := s.ask()
	resp, err := s.o.Fetcher.Fetch(parent, netguard.Request{URL: feedURL, MaxBytes: s.o.MaxFeedBytes, Patient: true})
	if err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		return nil, fail("not_a_feed", "The feed returned no podcast data.")
	}
	cancel()
	ctx, cancel = context.WithTimeout(parent, ceiling) // the save's own
	defer cancel()
	rep.Progress(jobs.Progress{Step: "parsing", Code: jobs.SayReadingFeed})
	parse := podcast.Parse
	if !created {
		parse = podcast.ParseExisting
	}
	parsed, err := parse(resp.Body, resp.URL)
	if err != nil {
		return nil, err
	}
	if created {
		// The names a new show cannot take: every entry's, and the old name of
		// every folder renamed by hand and not taken in yet, which the server
		// still indexes as that show until its rescan: a new show there would
		// stand in for it, and its jobs would find another show at that name.
		names := renamed
		for _, e := range entries {
			names = append(names, e.Name())
		}
		title := parsed.Show.Title
		if p.Private || podcast.IsPrivateFeedURL(feedURL) || (parsed.NewFeedURL != "" && podcast.IsPrivateFeedURL(parsed.NewFeedURL)) || (resp.Permanent && podcast.IsPrivateFeedURL(resp.URL)) {
			title = podcast.RedactText(title)
		}
		show = podcast.ShowName(title, names)
		if err := s.beforeWrite(ctx, lib, mount, ""); err != nil {
			return nil, err
		}
		if _, err := mapping.SafeJoin(mount, show); err != nil {
			return nil, fail("write_failed", "The show path is invalid.")
		}
		if err := root.Mkdir(show, 0o755); err != nil {
			return nil, fail("write_failed", "The show folder could not be created.")
		}
		// A follow that fails before its feed.json is written takes back the
		// folder it made (and its artwork), or each retry would add "Title (2)".
		defer func() {
			if done {
				return
			}
			if _, err := root.Lstat(show + "/feed.json"); errors.Is(err, os.ErrNotExist) {
				_ = root.Remove(show + "/cover.jpg")
				_ = root.Remove(show + "/cover.png")
				_ = root.Remove(show)
			}
		}()
		if err := root.Chmod(show, 0o755); err != nil {
			return nil, fail("write_failed", "The show folder permissions could not be set.")
		}
		var random [8]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, fail("write_failed", "The show identity could not be created.")
		}
		// moveURL below sets FeedURL and FeedHost.
		f = &podcast.Feed{Version: 1, Generator: "audiosilo-bridge/" + s.o.Version, ShowID: hex.EncodeToString(random[:]), FeedURLSHA256: podcast.FeedURLHash(feedURL), PreviousFeedURLSHA256: []string{}, Private: p.Private || podcast.IsPrivateFeedURL(feedURL), SubscribedAt: s.o.Now().UTC().Format(time.RFC3339), Episodes: []podcast.Episode{}}
	}
	var unlockShow func()
	if created {
		unlockShow, err = s.acquire(ctx, s.showKey(mount, show))
	} else {
		// A poll may have updated it while subscribe was fetching: it is read
		// again under the show's lock, as the show find matched (a folder
		// renamed by hand meanwhile is followed, another show moved to its
		// name is identity_changed), and a take-in there (adopt) that cannot
		// tell whether the folder may be written is waited for without the
		// lock (lockShowToWrite).
		show, f, unlockShow, err = s.lockShowToWrite(ctx, root, lib, mount, show, f.ShowID, nil)
	}
	if err != nil {
		return nil, err
	}
	defer unlockShow()
	if p.ShowID != "" && f.ShowID != p.ShowID {
		return nil, fail("identity_changed", "The podcast show identity changed.")
	}
	if !created && f.FeedURLSHA256 != asked {
		// A poll moved the feed to another address meanwhile and saved it: this
		// answer, the old address's, would move it back.
		return nil, errFeedMoved()
	}
	f.Private = f.Private || p.Private
	newURL, _ := moveURL(f, feedURL, resp, parsed)
	rep.Progress(jobs.Progress{Step: "writing", Code: jobs.SaySavingShow})
	if _, _, err := s.persist(ctx, root, lib, mount, show, f, parsed, newURL, ask); err != nil {
		return nil, err
	}
	done = true
	rep.Progress(jobs.Progress{Step: "indexing", Code: jobs.SayIndexingShow})
	if err := s.rescan(ctx, lib.ID, show, false); err != nil {
		return nil, err
	}
	return map[string]any{"library_id": lib.ID, "show_path": show, "show_id": f.ShowID, "created": created, "private": f.Private, "episodes": len(f.Episodes), "skipped": parsed.Skipped, "status": resp.Status, "etag": resp.ETag, "last_modified": resp.LastModified, "next_poll_seconds": podcast.NextPoll(f, resp.CacheControl, s.o.Now())}, nil
}

func (h *Poll) run(parent context.Context, job jobs.Job, rep *jobs.Reporter) (any, error) {
	s := h.s
	wait, stop := context.WithTimeout(parent, ceiling)
	defer stop()
	lib, mount, err := s.library(wait, job, rep)
	if err != nil {
		return nil, err
	}
	// The faults before the fetch are the Bridge's or the library's, never
	// the feed's (write_failed): the server counts only the feed's toward a
	// failing feed.
	if job.Path == nil || !podcast.ValidShow(*job.Path) {
		return nil, fail("write_failed", "The podcast show path is invalid.")
	}
	var params struct {
		ShowID       string `json:"show_id"`
		ETag         string `json:"etag"`
		LastModified string `json:"last_modified"`
	}
	if len(job.Params) > 0 && json.Unmarshal(job.Params, &params) != nil || len(params.ETag) > 512 || len(params.LastModified) > 512 {
		return nil, fail("write_failed", "The feed check parameters are invalid.")
	}
	show := *job.Path
	if _, err := mapping.SafeJoin(mount, show); err != nil {
		return nil, fail("write_failed", "The show path is invalid.")
	}
	root, err := os.OpenRoot(mount)
	if err != nil {
		return nil, fail("library_not_writable", "The podcast library could not be opened.")
	}
	defer func() { _ = root.Close() }()
	// A show folder renamed by hand is polled where it is now: the server still
	// names the old folder until the rescan below indexes the new one.
	show, f, unlock, err := s.lockShowToWrite(wait, root, lib, mount, show, params.ShowID, nil)
	if err != nil {
		return nil, err
	}
	// The feed is fetched without the show's lock: it may take minutes
	// (netguard.PatientLimit), longer than a download waiting to be published,
	// a retention check or a follow of the show has left.
	unlock()
	feedURL, err := s.feedURL(f.FeedURL, f.Private, secrets.PodcastFeedName(f.ShowID), "The saved feed URL is invalid.")
	if err != nil {
		return nil, err
	}
	if params.ShowID != "" && params.ShowID != f.ShowID {
		return nil, fail("identity_changed", "The podcast show identity changed.")
	}
	rep.Progress(jobs.Progress{Step: "fetching", Code: jobs.SayCheckingFeed})
	ask := s.ask()
	resp, err := s.o.Fetcher.Fetch(parent, netguard.Request{URL: feedURL, ETag: params.ETag, LastModified: params.LastModified, MaxBytes: s.o.MaxFeedBytes, Patient: true})
	s.heard(parent, lib.ID, f.ShowID, err)
	if err != nil {
		return nil, err
	}
	// Asked once: a download published after this look has the server index the
	// show itself, and this check then neither locks nor rescans it.
	idle := resp.Status == 304 && s.isIndexed(lib.ID, show)
	if !idle {
		// The show as it is now, where it is now: what a download or a
		// retention check saved in it meanwhile is never written over.
		asked := f.FeedURLSHA256
		again, stop := context.WithTimeout(parent, ceiling)
		show, f, unlock, err = s.lockShowToWrite(again, root, lib, mount, show, f.ShowID, nil)
		stop()
		if err != nil {
			return nil, err
		}
		defer unlock()
		if f.FeedURLSHA256 != asked {
			// A follow moved the feed to another address meanwhile and saved
			// it: this answer, the old address's, would move it back.
			return nil, errFeedMoved()
		}
		if resp.Status != 304 && s.savedAsk(lib.ID, f.ShowID) > ask {
			// A follow that asked later saved its answer meanwhile: this one may
			// be older, and would mark that one's new episodes gone.
			return nil, fail("bridge_lost", "The show was saved again while its feed was checked. Check the feed again.")
		}
	}
	ctx, cancel := context.WithTimeout(parent, ceiling) // the save's own
	defer cancel()
	changed, moved := false, false
	added, skipped := 0, 0
	if resp.Status == 304 {
		s.current(ctx, lib.ID, f.ShowID, ask)
	} else {
		entries, err := readDir(root)
		if err != nil {
			return nil, err
		}
		if _, err := s.cache(ctx, root, lib, entries); err != nil {
			return nil, err
		}
		rep.Progress(jobs.Progress{Step: "parsing", Code: jobs.SayReadingFeed})
		parsed, err := podcast.ParseExisting(resp.Body, resp.URL)
		if err != nil {
			return nil, err
		}
		skipped = parsed.Skipped
		feedURL, moved = moveURL(f, feedURL, resp, parsed)
		rep.Progress(jobs.Progress{Step: "writing", Code: jobs.SaySavingShowChanges})
		added, changed, err = s.persist(ctx, root, lib, mount, show, f, parsed, feedURL, ask)
		if err != nil {
			return nil, err
		}
	}
	if !idle && !s.isIndexed(lib.ID, show) {
		rep.Progress(jobs.Progress{Step: "indexing", Code: jobs.SayIndexingShow})
		if err := s.rescan(ctx, lib.ID, show, true); err != nil {
			return nil, err
		}
	}
	return map[string]any{"library_id": lib.ID, "show_path": show, "show_id": f.ShowID, "status": resp.Status, "changed": changed, "new_episodes": added, "episodes": len(f.Episodes), "skipped": skipped, "moved": moved, "etag": resp.ETag, "last_modified": resp.LastModified, "next_poll_seconds": podcast.NextPoll(f, resp.CacheControl, s.o.Now())}, nil
}

// errFeedMoved is the failure of a follow or a poll whose show was saved with
// another feed address while it asked the old one.
func errFeedMoved() error {
	return fail("bridge_lost", "The feed's address changed while it was checked. Check the feed again.")
}

// moveURL applies a permanent redirect or an itunes:new-feed-url to f and
// answers the URL to fetch from now on. A new-feed-url counts only when it
// names neither the URL fetched nor where that redirected, nor a URL the show
// already moved away from (one that redirects back would otherwise flip the
// show on every poll), and never takes an https feed to http.
func moveURL(f *podcast.Feed, original string, resp *netguard.Response, p *podcast.Parsed) (string, bool) {
	current := original
	if resp.Permanent {
		if norm, err := podcast.NormalizeFeedURL(resp.URL); err == nil {
			current = norm
		}
	}
	if norm, err := podcast.NormalizeFeedURL(p.NewFeedURL); err == nil && norm != original && norm != current &&
		!slices.Contains(f.PreviousFeedURLSHA256, podcast.FeedURLHash(norm)) && !downgrade(current, norm) {
		current = norm
	}
	hash := podcast.FeedURLHash(current)
	moved := hash != f.FeedURLSHA256
	if moved {
		// The hashes it moved away from, newest first, each once and never
		// the current one.
		previous := []string{f.FeedURLSHA256}
		for _, h := range f.PreviousFeedURLSHA256 {
			if h != hash && !slices.Contains(previous, h) {
				previous = append(previous, h)
			}
		}
		f.PreviousFeedURLSHA256 = previous[:min(len(previous), 5)]
		f.FeedURLSHA256 = hash
	}
	f.Private = f.Private || podcast.IsPrivateFeedURL(current)
	f.FeedURL = current
	f.FeedHost = podcast.FeedHost(current)
	f.ScrubPrivate()
	return current, moved
}

// downgrade reports whether a move from one feed URL to another drops TLS.
func downgrade(from, to string) bool {
	return strings.HasPrefix(from, "https://") && strings.HasPrefix(to, "http://")
}

func (s *service) save(ctx context.Context, lib link.Library, show string, f *podcast.Feed, feedURL string) error {
	if f.Private {
		if err := s.o.Vault.Set(secrets.PodcastFeedName(f.ShowID), feedURL); err != nil {
			return fail("write_failed", "The private feed credentials could not be saved.")
		}
	}
	return s.o.DB.UpsertPodcastShow(ctx, s.showRow(lib, show, f))
}

// showRow is the lookup cache row for a show's feed.json.
func (s *service) showRow(lib link.Library, show string, f *podcast.Feed) store.PodcastShow {
	return store.PodcastShow{ServerID: s.o.ServerID(), LibraryID: lib.ID, ShowID: f.ShowID, ShowPath: show, FeedURLSHA256: f.FeedURLSHA256, Private: f.Private, CreatedAt: f.SubscribedAt}
}

// persist merges a parsed feed, the answer to request ask, into f, refreshes the
// artwork and saves feed.json, the vault entry and the cache row. It answers the
// number of new episodes and whether feed.json changed.
func (s *service) persist(ctx context.Context, root *os.Root, lib link.Library, mount, show string, f *podcast.Feed, parsed *podcast.Parsed, feedURL string, ask int64) (int, bool, error) {
	added, err := s.merge(root, f, parsed, show)
	if err != nil {
		return 0, false, err
	}
	s.artwork(ctx, root, lib, mount, show, f, parsed.ImageURL) // looks at writability before its own write
	if err := s.beforeWrite(ctx, lib, mount, show); err != nil {
		return 0, false, err
	}
	changed, err := podcast.Write(root, show, f, s.o.Now())
	if err != nil {
		return 0, false, err
	}
	if changed {
		s.setIndexed(lib.ID, show, false) // before anything else can fail
	}
	s.current(ctx, lib.ID, f.ShowID, ask)
	if err := s.save(ctx, lib, show, f, feedURL); err != nil {
		return 0, false, err
	}
	return added, changed, nil
}

// rescan marks the show indexed once the server accepts it. A poll can defer
// indexing a saved feed until its next run, even if that poll receives a 304.
func (s *service) rescan(ctx context.Context, id int64, show string, deferOnLimit bool) error {
	srv := s.o.Server()
	if srv == nil {
		return fail("write_failed", "The server is unavailable for indexing. Check the feed again.")
	}
	var err error
	if deferOnLimit {
		err = s.askRescan(ctx, srv, id, show) // the next poll can finish indexing a saved feed
	} else {
		_, err = srv.RescanPodcast(ctx, id, show)
	}
	if err != nil {
		if _, limited := link.RateLimited(err); limited && deferOnLimit {
			slog.Info("podcasts: the server asked the Bridge to slow down; the next poll will index the show", "library", id, "show", show)
			return nil
		}
		return fail("write_failed", "The server could not index the podcast show. Check the feed again.")
	}
	s.setIndexed(id, show, true)
	return nil
}

// isIndexed reports whether the server indexed the show's current feed.json
// since this start (setIndexed marks it after a rescan and drops it when
// feed.json changes, before the rescan that follows can fail).
func (s *service) isIndexed(id int64, show string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.indexed[s.indexKey(id, show)]
}
func (s *service) setIndexed(id int64, show string, indexed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if indexed {
		s.indexed[s.indexKey(id, show)] = true
	} else {
		delete(s.indexed, s.indexKey(id, show))
	}
}

// ask numbers a request for a feed that is about to go out (asks).
func (s *service) ask() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asks++
	return s.asks
}

// savedAsk is the request whose answer the show's feed.json is (saved; 0: none
// since this start).
func (s *service) savedAsk(id int64, showID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved[s.indexKey(id, showID)]
}

// current notes that show showID's feed.json is its feed as a poll or a follow
// read it with request ask, whether that changed it or not: what an earlier
// reading for a download said (askFeed, place) is the older by now, and what a
// later one said is not.
func (s *service) current(ctx context.Context, id int64, showID string, ask int64) {
	key := s.indexKey(id, showID)
	s.placeMu.Lock()
	defer s.placeMu.Unlock()
	s.mu.Lock()
	s.saved[key] = max(s.saved[key], ask)
	later := s.readings[key].read > ask
	s.mu.Unlock()
	if !later && s.o.DB != nil {
		s.deletePlaces(ctx, id, showID)
	}
}
func (s *service) indexKey(id int64, show string) string {
	return s.o.ServerID() + "|" + strconv.FormatInt(id, 10) + "|" + show
}

// readDir is root's own entries by name: a folder a job picks among several
// that would do (relocate, find) never depends on the order the filesystem
// lists them in.
func readDir(root *os.Root) ([]os.DirEntry, error) {
	entries, err := listDir(root, ".")
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, err
}

func (s *service) merge(root *os.Root, f *podcast.Feed, p *podcast.Parsed, show string) (int, error) {
	dir, err := root.Open(show)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return podcast.Merge(f, p, show, s.o.Now(), names...)
}

// cache is the library's show cache rows, rebuilt from every show folder's
// feed.json when the library has none.
func (s *service) cache(ctx context.Context, root *os.Root, lib link.Library, entries []os.DirEntry) ([]store.PodcastShow, error) {
	shows, err := s.o.DB.PodcastShows(ctx, s.o.ServerID(), lib.ID)
	if err != nil || len(shows) > 0 {
		return shows, err
	}
	for _, e := range entries {
		if !e.IsDir() || !podcast.ValidShow(e.Name()) {
			continue
		}
		f, _, err := readMoved(root, e.Name())
		if err != nil {
			continue
		}
		row := s.showRow(lib, podcast.FeedFolder(root, f, e.Name()), f)
		if err := s.o.DB.UpsertPodcastShow(ctx, row); err != nil {
			return nil, err
		}
		shows = append(shows, row)
	}
	return shows, nil
}

// find is the show folder a follow of feedURL joins, with its feed, or "" for
// a new show. The folders the cache rows name for the feed (or for the named
// show's id) are read first, every other show folder only when none of those
// holds it (a show copied in by hand, a feed URL the show moved from). A
// folder renamed by hand counts (ReadMoved), so it is never followed again as
// a new show. A follow naming its show (p.ShowPath: a private feed's secret
// entered again) joins that folder, or the one holding its id when that folder
// was renamed.
//
// It also answers the old names of the folders it read that were renamed by
// hand and are not taken in yet: for a new show every show folder was read, so
// these are all the names it must not take.
func (s *service) find(root *os.Root, entries []os.DirEntry, rows []store.PodcastShow, p subscribeParams, feedURL string) (string, *podcast.Feed, []string, error) {
	hash := podcast.FeedURLHash(feedURL)
	missing := fail("feed_secret_missing", "The show no longer matches this private feed. Follow the feed again.")
	gone := false
	if p.ShowPath != "" {
		var err error
		p.ShowPath, err = podcast.RealName(root, p.ShowPath)
		gone = errors.Is(err, os.ErrNotExist)
		if gone && p.ShowID == "" {
			return "", nil, nil, missing // no id to find the renamed folder by
		}
	}
	var renamed []string
	// match answers the folder name, as its feed spells it (a normalising
	// filesystem may list or open it in another normal form, FeedFolder),
	// with its feed when it holds the show the follow joins.
	match := func(name string) (string, *podcast.Feed) {
		if !podcast.ValidShow(name) {
			return "", nil
		}
		f, from, err := readMoved(root, name)
		if err == nil && from != "" {
			renamed = append(renamed, from)
		}
		if err != nil || f.FeedURLSHA256 != hash && !slices.Contains(f.PreviousFeedURLSHA256, hash) {
			return "", nil
		}
		if gone && f.ShowID != p.ShowID {
			return "", nil
		}
		return podcast.FeedFolder(root, f, name), f
	}
	if p.ShowPath != "" && !gone {
		if show, f := match(p.ShowPath); f != nil {
			return show, f, nil, nil
		}
		return "", nil, nil, missing
	}
	var read []string
	// tried reports whether name's folder was read above, also under another
	// spelling: a row may spell a folder in another normal form than the
	// listing does (SameFolder, never by the name alone: on a filesystem that
	// keeps names as given those are two folders).
	tried := func(name string) bool {
		return slices.ContainsFunc(read, func(at string) bool { return podcast.SameFolder(root, at, name) })
	}
	for _, r := range rows {
		if r.FeedURLSHA256 == hash || p.ShowID != "" && r.ShowID == p.ShowID {
			at, _ := podcast.RealName(root, r.ShowPath) // spelt as on disk, as entries are
			if tried(at) {
				continue
			}
			read = append(read, at)
			if show, f := match(at); f != nil {
				return show, f, nil, nil
			}
		}
	}
	for _, e := range entries {
		if e.IsDir() && !tried(e.Name()) {
			if show, f := match(e.Name()); f != nil {
				return show, f, nil, nil
			}
		}
	}
	if p.ShowPath != "" {
		return "", nil, nil, missing
	}
	return "", nil, renamed, nil
}

// lockShow takes the lock of the folder a job naming show, the server's name
// for show id (kept until its rescan), works in, and reads that folder
// (readShow), running guard first when given. It is show, or the folder
// holding id now when show was renamed by hand (relocate): show is gone, holds
// another show (names swapped by hand, or another show moved to its old name)
// or cannot be read (a feed.json the Bridge cannot read, or a copy of another
// show adopt refuses). A show folder that reads as id's but cannot be taken in
// (a copy of it, refused) is never left for another: its read's failure
// stands. A job never holds two show locks: show's is released before the
// other folder's is taken, and id is checked again under it. identity_changed
// when show holds another show and no other folder holds id; show's read
// failure when it cannot be read and none does. An invalid id (a poll's may
// be empty) reads show as it is. A take-in (adopt) or guard that cannot tell
// whether the folder may be written (undecided) is returned at once, the lock
// let go, for the caller to wait without it (lockShowToWrite). unlock
// releases the lock held; it is nil on an error.
func (s *service) lockShow(ctx context.Context, root *os.Root, lib link.Library, mount, show, id string, guard func(string) error) (_ string, _ *podcast.Feed, unlock func(), _ error) {
	// Keyed and read under its spelling on disk (a case-only rename by hand).
	show, lerr := podcast.RealName(root, show)
	valid := podcast.ValidID(id)
	// searched: show is gone and no folder holds id, so the read of show that
	// then fails does not search every folder a second time.
	searched := false
	if valid && errors.Is(lerr, os.ErrNotExist) {
		if moved := s.relocate(ctx, root, lib, id); moved != "" {
			show = moved
		} else {
			searched = true
		}
	}
	// open reports, with an error, whether it was show's read that failed.
	open := func(show string) (*podcast.Feed, func(), bool, error) {
		unlock, err := s.acquire(ctx, s.showKey(mount, show))
		if err != nil {
			return nil, nil, false, err
		}
		if guard != nil {
			if err := guard(show); err != nil {
				unlock()
				return nil, nil, false, err
			}
		}
		f, err := s.readShow(ctx, root, lib, mount, show)
		if err != nil {
			unlock()
			return nil, nil, true, err
		}
		return f, unlock, false, nil
	}
	changed := fail("identity_changed", "The podcast show identity changed.")
	f, unlock, unread, err := open(show)
	switch {
	case err == nil && (!valid || f.ShowID == id):
		return show, f, unlock, nil
	case err == nil:
		unlock()
		err = changed
	case !valid || !unread || searched || ctx.Err() != nil || undecided(err) || holds(root, show, id) == show || s.wasUnfound(lib.ID, show, id):
		return "", nil, nil, err
	}
	moved := s.relocate(ctx, root, lib, id)
	if moved == "" || moved == show {
		if unread { // the only failure wasUnfound answers for
			s.markUnfound(lib.ID, show, id)
		}
		return "", nil, nil, err
	}
	if f, unlock, _, err = open(moved); err != nil {
		return "", nil, nil, err
	}
	if f.ShowID != id {
		unlock()
		return "", nil, nil, changed // moved again since relocate read it
	}
	return moved, f, unlock, nil
}

// lockShowToWrite is lockShow for a job that may write the show, and never
// waits under the show's lock for its folder to say whether it may be
// written: a take-in (adopt) or guard that cannot tell (undecided) lets the
// lock go, the wait is made without it (beforeWrite, at the folder last
// looked at), and the show is found and read again, so the show's other jobs
// go on meanwhile. A folder renamed or removed during that wait is found
// again (lockShow) rather than failing the probe of its old name, and a look
// undecided again under the lock right after a wait that stood waits
// CheckPoll before the next, as lockForWrite does.
func (s *service) lockShowToWrite(ctx context.Context, root *os.Root, lib link.Library, mount, show, id string, guard func(string) error) (string, *podcast.Feed, func(), error) {
	for again := false; ; again = true {
		at := show // the folder lockShow last looked at
		got, f, unlock, err := s.lockShow(ctx, root, lib, mount, show, id, func(folder string) error {
			at = folder
			if guard != nil {
				return guard(folder)
			}
			return nil
		})
		if !undecided(err) {
			return got, f, unlock, err
		}
		show = at // lockShow still finds the show elsewhere if at lost it
		if again {
			if err := timeutil.SleepCtx(ctx, s.o.CheckPoll); err != nil {
				return "", nil, nil, err
			}
		}
		if err := s.beforeWrite(ctx, lib, mount, at); err != nil {
			if _, gone := root.Lstat(at); ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && errors.Is(gone, os.ErrNotExist) {
				continue // renamed or removed while waited for: found again
			}
			return "", nil, nil, err
		}
	}
}

// unfoundFor is how long a show folder that could not be read, its show held
// by no other folder, fails its jobs without a search of the library: a
// feed.json the Bridge cannot read would otherwise cost every job of the
// show (a fetch per episode) a listing of the library and a look at every
// show's feed.json (a read of those new or changed since: owners).
const unfoundFor = time.Minute

// wasUnfound reports whether lockShow searched the library for show id within
// unfoundFor, its folder show unreadable, and no folder held it.
func (s *service) wasUnfound(lib int64, show, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.unfound[s.unfoundKey(lib, show, id)]
	return ok && s.o.BudgetNow().Before(until)
}

// markUnfound records such a search, dropping the records past their time.
func (s *service) markUnfound(lib int64, show, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.o.BudgetNow() // the monotonic clock: a clock set back never extends one
	for k, until := range s.unfound {
		if !now.Before(until) {
			delete(s.unfound, k)
		}
	}
	s.unfound[s.unfoundKey(lib, show, id)] = now.Add(unfoundFor)
}

func (s *service) unfoundKey(lib int64, show, id string) string {
	return s.o.ServerID() + "|" + strconv.FormatInt(lib, 10) + "|" + show + "|" + id
}

// holds is the folder show, as its feed.json spells it (podcast.FeedFolder),
// when that feed.json, read as a folder that may have been renamed by hand
// (podcast.ReadMoved), names show id; "" when it does not. A folder its feed
// spells in another normal form than show is read under that spelling
// (lockShow relocates to it).
func holds(root *os.Root, show, id string) string {
	f, _, err := readMoved(root, show)
	if err != nil || f.ShowID != id {
		return ""
	}
	return podcast.FeedFolder(root, f, show)
}

// readFolderHook, when a test sets it, is called once per show folder
// readMoved reads.
var readFolderHook func(show string)

// readMoved is podcast.ReadMoved, a refusal because of the old folder's files
// logged (warnHeld).
func readMoved(root *os.Root, show string) (*podcast.Feed, string, error) {
	if readFolderHook != nil {
		readFolderHook(show)
	}
	f, from, err := podcast.ReadMoved(root, show)
	warnHeld(show, from, err)
	return f, from, err
}

// warnHeld logs a show folder podcast.ReadMoved refused because held, the
// folder its feed.json names, is still there with no feed.json, holding audio
// or a partial (podcast.ErrHeld). Nothing sweeps a folder with no feed.json,
// so the refusal stands until someone acts on it: without the log a rename by
// hand that left such a file behind would never be taken in, with no word why.
func warnHeld(show, held string, err error) {
	if errors.Is(err, podcast.ErrHeld) {
		slog.Warn("podcasts: a show folder names an old folder that is still there without a feed.json, holding audio or a download's partial; it is not taken in until those files are removed or that folder has its feed.json again", "show", show, "holds", held)
	}
}

// searchHook, when a test sets it, is called once per library search
// (relocate reading every show folder).
var searchHook func()

// relocate is the folder holding show id, for a job whose show folder is gone,
// holds another show or cannot be read: one renamed by hand. The folder its
// cache row names is read first, every show folder only when that one does
// not hold it. "" when none does.
//
// A show folder deleted by hand is searched for at every poll of its show, so
// a search remembers which show each feed.json named (owners) and the next one
// reads only the files that are new or changed since (podcast.SameStat: the
// same file, size and time under the same folder name). A folder renamed or
// moved in by hand since is under a new name or holds another file, and is
// read. Only a file that read as another show's is passed over: one that could
// not be read, or was refused, is read again every time.
func (s *service) relocate(ctx context.Context, root *os.Root, lib link.Library, id string) string {
	tried := ""
	if row, ok, err := s.o.DB.PodcastShowByID(ctx, s.o.ServerID(), id); err == nil && ok && row.LibraryID == lib.ID {
		// A row written before a case-only rename by hand names the folder
		// under its old spelling, which still opens it.
		at, _ := podcast.RealName(root, row.ShowPath)
		if held := holds(root, at, id); held != "" {
			return held
		}
		tried = at
	}
	if searchHook != nil {
		searchHook()
	}
	entries, err := readDir(root)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	known := s.owners[root.Name()]
	s.mu.Unlock()
	now := map[string]owner{}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || !podcast.ValidShow(name) || podcast.SameFolder(root, tried, name) {
			continue
		}
		st, err := root.Lstat(name + "/feed.json") // before the read: a file replaced meanwhile differs from it
		if err != nil {
			continue
		}
		if o, ok := known[name]; ok && o.show != id && podcast.SameStat(o.file, st) {
			now[name] = o
			continue
		}
		f, _, err := readMoved(root, name)
		if err != nil {
			continue
		}
		if f.ShowID == id {
			return podcast.FeedFolder(root, f, name) // as its feed spells it, which a normalising filesystem may list otherwise
		}
		now[name] = owner{st, f.ShowID}
	}
	s.mu.Lock()
	s.owners[root.Name()] = now
	s.mu.Unlock()
	return ""
}

// readShow recovers show's pending journals and reads its feed.json, under
// the show's lock. A folder renamed by hand, whose feed.json and journals
// still name the old folder, is adopted first (adopt). Only a show either
// refuses pays for that: the common read parses feed.json once.
func (s *service) readShow(ctx context.Context, root *os.Root, lib link.Library, mount, show string) (*podcast.Feed, error) {
	read := func() (*podcast.Feed, error) {
		if err := podcast.RecoverShow(root, show, s.o.Now(), s.o.Fault); err != nil {
			return nil, err
		}
		return podcast.Read(root, show)
	}
	f, err := read()
	if errors.Is(err, podcast.ErrInvalidFile) {
		adopted, aerr := s.adopt(ctx, root, lib, mount, show)
		if aerr != nil {
			return nil, aerr
		}
		if adopted {
			f, err = read()
		}
	}
	if errors.Is(err, podcast.ErrTooLarge) {
		return nil, err // too_large (outcome), not a write fault
	}
	if err != nil {
		return nil, fail("write_failed", "The saved podcast feed could not be read.")
	}
	return f, nil
}

// adopt takes in show when it is a folder renamed by hand (podcast.Adopt):
// the episodes, their downloads and the show's state stay, the records of its
// interrupted downloads (adoptCheckpoints, first: a stop before feed.json
// moves takes the folder in again) and the cache row follow, and the server
// is asked to index the folder again. It reports whether show was such a
// folder. A folder that cannot say whether it may be written is undecided
// (writeNow), never waited for here.
func (s *service) adopt(ctx context.Context, root *os.Root, lib link.Library, mount, show string) (bool, error) {
	f, from, err := readMoved(root, show)
	if err != nil || from == "" {
		return false, nil
	}
	// A copy of a renamed folder made before either was taken in also names
	// the gone folder: once one of them holds the show in its own right (the
	// folder its cache row names), the other is a copy, never taken in (two
	// folders would hold one show). A row naming this very folder under its
	// old spelling (a case-only rename by hand, which that spelling still
	// opens) names no other folder: resolved as it is spelt on disk first.
	if row, ok, err := s.o.DB.PodcastShowByID(ctx, s.o.ServerID(), f.ShowID); err == nil && ok && row.LibraryID == lib.ID {
		if at, _ := podcast.RealName(root, row.ShowPath); at != show {
			if held, err := podcast.Read(root, at); err == nil && held.ShowID == f.ShowID {
				slog.Warn("podcasts: a show folder naming a gone folder is a copy of a show another folder holds; it is not taken in", "library", lib.ID, "show", show, "holder", at)
				return false, nil
			}
		}
	}
	// One look, no wait: the caller holds the show's lock, and an undecided
	// one is waited for without it (lockShowToWrite).
	if err := s.writeNow(lib, mount, show); err != nil {
		return false, err
	}
	if err := s.adoptCheckpoints(ctx, root, lib, show, from, f.ShowID, jobs.Job{}); err != nil {
		slog.Warn("podcasts: the download records of a show folder renamed by hand could not be read; it is taken in later", "library", lib.ID, "show", show, "err", err)
		return false, nil
	}
	if err := podcast.Adopt(root, show, from, f, s.o.Now()); err != nil {
		slog.Warn("podcasts: a show folder renamed by hand could not be taken in", "library", lib.ID, "show", show, "err", err)
		return false, nil
	}
	s.setIndexed(lib.ID, show, false)
	if err := s.o.DB.UpsertPodcastShow(ctx, s.showRow(lib, show, f)); err != nil {
		slog.Warn("podcasts: the show cache could not record a renamed show folder", "library", lib.ID, "err", err)
	}
	slog.Info("podcasts: took in a show folder renamed by hand", "library", lib.ID, "show", show, "from", from)
	return true, nil
}
func (s *service) artwork(ctx context.Context, root *os.Root, lib link.Library, mount, show string, f *podcast.Feed, imageURL string) {
	if imageURL == "" {
		return
	}
	hash := podcast.FeedURLHash(imageURL)
	if f.Show.Image != nil && f.Show.Image.SourceSHA256 == hash {
		// Fetched already, unless its file is gone (deleted by hand): then the
		// show would have no artwork until the feed's image changed.
		if _, err := root.Lstat(show + "/" + f.Show.Image.File); err == nil {
			return
		}
	}
	state, err := s.o.DB.PodcastArtwork(ctx, s.o.ServerID(), lib.ID, f.ShowID)
	if err != nil {
		return
	}
	if state.SourceSHA256 != hash {
		state = store.PodcastArtworkState{SourceSHA256: hash}
	} else if due, e := time.Parse(time.RFC3339, state.NextAttemptAt); e == nil && s.o.Now().Before(due) {
		return
	}
	// One look, no wait under the show's lock its caller holds: a folder that
	// cannot say whether it may be written leaves the image for the next poll,
	// no failure counted toward its backoff (the feed's save waits for it), and
	// nothing is downloaded meanwhile.
	werr := s.writeNow(lib, mount, show)
	if undecided(werr) {
		return
	}
	success := false
	defer func() {
		if success {
			state.Failures = 0
			state.NextAttemptAt = ""
		} else {
			state.Failures = min(state.Failures+1, 25)
			delay := time.Hour * time.Duration(1<<min(state.Failures-1, 5))
			delay = min(delay, 24*time.Hour)
			state.NextAttemptAt = s.o.Now().Add(delay).UTC().Format(time.RFC3339)
		}
		_ = s.o.DB.SavePodcastArtwork(ctx, s.o.ServerID(), lib.ID, f.ShowID, state)
	}()
	if werr != nil {
		return
	}
	// Best effort: at most a minute, and half of what the job has left, so a
	// slow image host can't use up the time feed.json, the cache and the
	// rescan still need.
	budget := time.Minute
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/2)
	}
	actx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	resp, err := s.o.Fetcher.Fetch(actx, netguard.Request{URL: imageURL, MaxBytes: 10 << 20})
	if err != nil || resp.Status != 200 {
		return
	}
	name := ""
	switch http.DetectContentType(resp.Body) {
	case "image/jpeg":
		name = "cover.jpg"
	case "image/png":
		name = "cover.png"
	default:
		return
	}
	if podcast.WriteAtomic(root, show, name, resp.Body) != nil {
		return
	}
	if f.Show.Image != nil && f.Show.Image.File != name && (f.Show.Image.File == "cover.jpg" || f.Show.Image.File == "cover.png") {
		_ = root.Remove(show + "/" + f.Show.Image.File)
	}
	success = true
	f.Show.Image = &podcast.Image{File: name, SourceSHA256: hash, FetchedAt: s.o.Now().UTC().Format(time.RFC3339)}
}
func fail(code, message string) *netguard.Error { return &netguard.Error{Code: code, Message: message} }
func outcome(result any, err error) (any, error) {
	if err == nil {
		return result, nil
	}
	var failure *netguard.Error
	if errors.As(err, &failure) {
		return failure, failure
	}
	switch {
	case errors.Is(err, podcast.ErrInvalidFeedURL):
		failure = fail("invalid_feed_url", "The feed URL is invalid.")
	case errors.Is(err, podcast.ErrNotFeed):
		failure = fail("not_a_feed", "The response is not a feed.")
	case errors.Is(err, podcast.ErrNotPodcast):
		failure = fail("not_a_podcast", "The feed has no supported podcast episodes.")
	case errors.Is(err, podcast.ErrSavedTooLarge):
		// The show's own file, not the feed: a retention check reads no feed at
		// all. The code stays the one the server knows.
		failure = fail("too_large", "The show's saved feed.json is larger than the Bridge can read (32 MB).")
	case errors.Is(err, podcast.ErrTooLarge):
		failure = fail("too_large", "The podcast feed exceeds its size or episode limit.")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The Bridge's own deadline or stop outside the feed's fetch (that
		// one's is the netguard's timeout): no fault of the feed's. Every
		// podcast job reports through here, so the message names none.
		failure = fail("bridge_lost", "The Bridge stopped the job before it finished.")
	default:
		// A cause the job's message doesn't name (a filesystem error, mostly):
		// the log keeps it for an admin.
		slog.Warn("podcasts: a job failed", "err", err)
		failure = fail("write_failed", "The podcast show could not be saved.")
	}
	return failure, failure
}

var _ jobs.ParamSealer = (*Subscribe)(nil)
var _ jobs.Abandoner = (*Subscribe)(nil)
