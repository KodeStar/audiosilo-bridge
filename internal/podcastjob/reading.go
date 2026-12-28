package podcastjob

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
)

// readingShared is how long one reading of a public feed (or its failure)
// serves the downloads of its episodes with no guid. One that went out on another
// download's reading asks again once it is whole (givenOn), which serves the next:
// a backlog asks its publisher once an episode, not before and after each.
const readingShared = 2 * time.Minute

// feedSilent is how long a public feed must have gone without an answer before
// its episodes with no guid are downloaded from the addresses feed.json has: a
// feed gone for good must not keep back files that are still there. The Bridge
// counts it in memory, so it is well under a day: one restarted every night (a
// NAS backup) gets there too.
const feedSilent = 12 * time.Hour

// reading is a feed's items as last read for a download (askFeed), with what a
// conditional request for them needs.
type reading struct {
	url            string
	items          *podcast.Parsed // without the show notes; nil when never read
	etag, modified string
	tag            string          // the hash of what the items are and where (placesOf)
	merges         int             // mergesOf before it was asked for: feed.json is newer once that moved on
	asked, at      time.Time       // when the last request began, and ended
	err            error           // that request's failure
	refused        *netguard.Error // the failure that asked for a wait (holdOff)
	until          time.Time       // when that is over: no request goes out before
}

// maxHoldOff bounds how long a feed's own wait (Retry-After) keeps the downloads
// from asking it again: no reading is kept longer (askFeed).
const maxHoldOff = time.Hour

// holdOff keeps the wait that err, the failure of a request that ended now, asks
// for: its Retry-After, and readingShared at least for a 429, as every download of
// a backlog asks the feed (givenOn).
func (r *reading) holdOff(err error, now time.Time) {
	r.refused, r.until = nil, time.Time{}
	var failure *netguard.Error
	if !errors.As(err, &failure) {
		return
	}
	wait := time.Duration(failure.RetryAfterSeconds) * time.Second
	if failure.Code == "http_429" {
		wait = max(wait, readingShared)
	}
	if wait > 0 {
		r.refused, r.until = failure, now.Add(min(wait, maxHoldOff))
	}
}

// heldOff is the failure of a request at now that holdOff keeps back (nil: none),
// with what is left of the wait.
func (r *reading) heldOff(now time.Time) error {
	left := r.until.Sub(now)
	if r.refused == nil || left <= 0 || left > maxHoldOff {
		return nil
	}
	failure := *r.refused
	failure.RetryAfterSeconds = int((left + time.Second - 1) / time.Second)
	return &failure
}

// readFeed reads the feed at raw for its items. last, when it has any, makes
// the request a conditional one, and is the answer to a 304.
func (s *service) readFeed(ctx context.Context, raw string, last reading) (reading, error) {
	resp, err := s.o.Fetcher.Fetch(ctx, netguard.Request{URL: raw, ETag: last.etag, LastModified: last.modified, MaxBytes: s.o.MaxFeedBytes, Patient: true})
	if err != nil {
		return last, err
	}
	if resp.Status == 304 && last.items != nil {
		return last, nil
	}
	items, err := podcast.ParseItems(resp.Body, resp.URL)
	if err != nil {
		return last, err
	}
	var is strings.Builder
	for i := range items.Episodes {
		e := &items.Episodes[i]
		e.Description = "" // most of a feed's size, and a reading is kept
		fmt.Fprintf(&is, "%q %q %q %q\n", e.GUID, e.Title, e.Published, podcast.EnclosureBase(e.Enclosure.URL))
	}
	return reading{url: raw, items: items, tag: podcast.FeedURLHash(is.String()), etag: resp.ETag, modified: resp.LastModified}, nil
}

// askFeed is public show f's feed as it is now, or as it was read within
// readingShared, if it was asked for later than after and no poll has saved
// another since. A failure is shared as long, but for one of a request made only
// for after: the reading before it still serves the show's other downloads. A feed
// that asked to be left alone for a while is (holdOff): that failure again. With
// a failure come the items last read, when feed.json is not newer (else nil).
func (s *service) askFeed(ctx context.Context, lib int64, f *podcast.Feed, after time.Time) (reading, error) {
	raw, err := s.feedURL(f.FeedURL, false, "", "The saved feed URL is invalid.")
	if err != nil {
		return reading{}, err
	}
	key := s.indexKey(lib, f.ShowID)
	unlock, err := s.acquire(ctx, key+"|reading")
	if err != nil {
		return reading{}, err
	}
	defer unlock()
	merges := s.mergesOf(lib, f.ShowID)
	s.mu.Lock()
	last := s.readings[key]
	s.mu.Unlock()
	if last.url != raw {
		last = reading{url: raw}
	}
	since := s.o.Now().Sub(last.at)
	shared := since >= 0 && since < readingShared && last.merges == merges
	if shared && last.asked.After(after) {
		return last, last.err
	}
	asked := s.o.Now()
	if err := last.heldOff(asked); err != nil {
		if last.merges != merges {
			last.items = nil
		}
		return last, err
	}
	next, err := s.readFeed(ctx, raw, last)
	if err != nil && ctx.Err() != nil {
		return reading{}, err // the job's own end, which says nothing of the feed
	}
	s.heard(ctx, lib, f.ShowID, err)
	if err != nil && shared && last.err == nil {
		last.holdOff(err, s.o.Now())
		s.mu.Lock()
		s.readings[key] = last
		s.mu.Unlock()
		return last, err
	}
	if err != nil && last.merges != merges {
		next = reading{url: raw}
	}
	if err == nil {
		s.placesOf(ctx, lib, f.ShowID, next.tag)
	}
	next.merges, next.asked, next.at, next.err = merges, asked, s.o.Now(), err
	next.holdOff(err, next.at)
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, r := range s.readings {
		if next.at.Sub(r.at) > time.Hour {
			delete(s.readings, k) // its downloads are over: a big feed's items are not kept for good
		}
	}
	s.readings[key] = next
	return next, err
}

// noteGet notes that a GET of show showID's episode id ended without its file:
// its next one needs a reading asked for after now (lastGet), as the address may
// have gone to the next episode since the shared one. The other episodes'
// downloads go on sharing that.
func (s *service) noteGet(lib int64, showID, id string) {
	now := s.o.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, at := range s.gets {
		if now.Sub(at) > time.Hour {
			delete(s.gets, k) // no reading is shared that long
		}
	}
	s.gets[s.indexKey(lib, showID)+"|"+id] = now
}

// lastGet is when noteGet last noted the episode (zero: never).
func (s *service) lastGet(lib int64, showID, id string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets[s.indexKey(lib, showID)+"|"+id]
}

// heard notes whether a show's feed answered a request (err: how it failed):
// silent holds since when it has not.
func (s *service) heard(ctx context.Context, lib int64, showID string, err error) {
	key, now := s.indexKey(lib, showID), s.o.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !mayPass(err) {
		delete(s.silent, key)
	} else if _, ok := s.silent[key]; !ok && ctx.Err() == nil {
		s.silent[key] = now
	}
}

// silentForGood reports whether a show's feed has not answered for feedSilent.
func (s *service) silentForGood(lib int64, showID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	since, ok := s.silent[s.indexKey(lib, showID)]
	return ok && s.o.Now().Sub(since) >= feedSilent
}

// mayAnswerYet reports whether a show's feed that failed (err) is to be asked
// again before its episode is downloaded or published, rather than taken as gone
// for good. So does one whose request the job's own end cut short.
func (s *service) mayAnswerYet(ctx context.Context, lib int64, showID string, err error) bool {
	return ctx.Err() != nil || mayPass(err) && !s.silentForGood(lib, showID)
}

// knownByAddress reports whether only its address tells which episode e of f is: a
// public feed's, with no guid. A private feed is read again for each download.
func knownByAddress(f *podcast.Feed, e podcast.Episode) bool { return !f.Private && e.GUID == "" }

// mayPass reports whether err is a request's failure that another attempt may
// not meet (netguard.Retryable).
func mayPass(err error) bool {
	var failure *netguard.Error
	return errors.As(err, &failure) && netguard.Retryable(failure)
}

// place is where a reading of the feed had an episode with no guid when that was
// not where feed.json has it. It is kept in the database: for a feed that can no
// longer be read, nothing else says it after a restart (bridge#224).
type place struct {
	Listed    string            `json:"listed"`             // feed.json's enclosure then (listing)
	Enclosure podcast.Enclosure `json:"enclosure,omitzero"` // the feed's
	Reused    bool              `json:"reused,omitempty"`   // it had left the feed, and another one had its address
}

// placesSetting names the setting that holds a show's places, by episode id. Only
// a public feed has any, so its addresses are in feed.json too.
func (s *service) placesSetting(lib int64, showID string) string {
	return "podcast_places|" + s.indexKey(lib, showID)
}

// places is where one reading of a show's feed had its episodes, by their ids.
type places struct {
	Reading  string           `json:"reading"` // reading.tag
	Episodes map[string]place `json:"episodes"`
}

// places is what setPlace kept for the show. An error is a database that could not
// be read, never an entry that does not parse: that one holds none.
func (s *service) places(ctx context.Context, lib int64, showID string) (places, error) {
	none := places{Episodes: map[string]place{}}
	if s.o.DB == nil {
		return none, nil
	}
	raw, _, err := s.o.DB.GetSetting(ctx, s.placesSetting(lib, showID))
	if err != nil {
		slog.Warn("podcasts: where a show's feed had its episodes could not be read", "show_id", showID, "err", err)
		return none, err
	}
	var kept places
	if raw == "" || json.Unmarshal([]byte(raw), &kept) != nil || kept.Episodes == nil {
		return none, nil
	}
	return kept, nil
}

// setPlace keeps where the reading from had episode id of show showID (the zero
// place: where feed.json has it, or it was downloaded). Once a poll has read the
// feed since, feed.json is the newer, and nothing is kept.
func (s *service) setPlace(ctx context.Context, lib int64, showID, id string, from reading, at place) {
	if s.o.DB == nil {
		return
	}
	s.placeMu.Lock()
	defer s.placeMu.Unlock()
	if s.mergesOf(lib, showID) != from.merges {
		return
	}
	kept, err := s.places(ctx, lib, showID)
	if err != nil || kept.Episodes[id] == at {
		return // nothing is written over the show's other places unread
	}
	if at == (place{}) {
		delete(kept.Episodes, id)
	} else {
		if kept.Reading != from.tag {
			kept = places{Reading: from.tag, Episodes: map[string]place{}}
		}
		kept.Episodes[id] = at
	}
	if len(kept.Episodes) == 0 {
		s.deletePlaces(ctx, lib, showID)
		return
	}
	raw, err := json.Marshal(kept)
	if err == nil {
		err = s.o.DB.SetSetting(ctx, s.placesSetting(lib, showID), string(raw))
	}
	if err != nil {
		slog.Warn("podcasts: where an episode's feed has it now could not be noted", "show_id", showID, "err", err)
	}
}

// placesOf forgets the show's places unless they are of the reading tag, the
// feed's last: where an earlier one had an episode, another one may be by now.
func (s *service) placesOf(ctx context.Context, lib int64, showID, tag string) {
	s.placeMu.Lock()
	defer s.placeMu.Unlock()
	if kept, err := s.places(ctx, lib, showID); err == nil && len(kept.Episodes) > 0 && kept.Reading != tag {
		s.deletePlaces(ctx, lib, showID)
	}
}

// dropPlaces forgets the show's places: its feed.json is the newer now, and
// counted as such (current), so that no reading from before it adds one again.
func (s *service) dropPlaces(ctx context.Context, lib int64, showID string) {
	if s.o.DB == nil {
		return
	}
	s.placeMu.Lock()
	defer s.placeMu.Unlock()
	s.deletePlaces(ctx, lib, showID)
}

// deletePlaces is dropPlaces under placeMu.
func (s *service) deletePlaces(ctx context.Context, lib int64, showID string) {
	if err := s.o.DB.DeleteSetting(ctx, s.placesSetting(lib, showID)); err != nil {
		slog.Warn("podcasts: where a show's feed had its episodes could not be forgotten", "show_id", showID, "err", err)
	}
}

// asPolled is f as a poll that read items now would save it (e: one of its
// episodes, for the show's folder).
func (s *service) asPolled(f *podcast.Feed, items *podcast.Parsed, e podcast.Episode) (*podcast.Feed, error) {
	next := *f
	_, err := podcast.Merge(&next, items, path.Dir(e.Path), s.o.Now())
	return &next, err
}

// itemNow is episode e, which has no guid, as the next poll of public show f
// would save it: its feed.json address may serve the next episode by now. An
// episode the feed no longer lists keeps the address it had while no other one
// took it. One listed where feed.json has a later one (podcast.MovedBack) waits
// for the next poll to say which of the two feeds is the newer. A feed that does
// not answer fails the job, to be tried again, as another episode's audio would
// be this one's for good; one that is gone (mayAnswerYet) leaves e where it was
// last read to be (place, once that reading is no longer held), or as it is when
// feed.json is the newer. asked is when the reading e is from was asked for (zero:
// none that answered).
func (s *service) itemNow(ctx context.Context, lib int64, f *podcast.Feed, e podcast.Episode) (_ podcast.Episode, asked time.Time, _ error) {
	last, err := s.askFeed(ctx, lib, f, s.lastGet(lib, f.ShowID, e.ID))
	items := last.items
	if err != nil {
		if s.mayAnswerYet(ctx, lib, f.ShowID, err) {
			return podcast.Episode{}, asked, err
		}
		slog.Info("podcasts: an episode's feed can no longer be read; the episode is downloaded from its last known address", "show", path.Dir(e.Path), "err", err)
		if items == nil {
			kept, err := s.places(ctx, lib, f.ShowID)
			if err != nil {
				// Its address may be another episode's by now: not known, not used.
				if ctx.Err() != nil {
					return podcast.Episode{}, asked, ctx.Err()
				}
				return podcast.Episode{}, asked, fail("write_failed", "The podcast download records could not be read.")
			}
			if at, ok := kept.Episodes[e.ID]; ok && at.Listed == listing(e.Enclosure) {
				if at.Reused {
					return podcast.Episode{}, asked, errAddressReused()
				}
				e.Enclosure = at.Enclosure
			}
			return e, asked, nil
		}
	}
	if last.err == nil {
		asked = last.asked
	}
	if item, ok := podcast.ItemOf(f, items, e.ID); ok {
		if podcast.MovedBack(f, &e, &item) {
			if err != nil {
				return e, asked, nil // no poll will say
			}
			return podcast.Episode{}, asked, fail("identity_changed", "The feed read has the episode at an address the saved feed gives to another one.")
		}
		var at place
		if item.Enclosure.URL != e.Enclosure.URL {
			at = place{Listed: listing(e.Enclosure), Enclosure: item.Enclosure}
		}
		s.setPlace(ctx, lib, f.ShowID, e.ID, last, at)
		return item, asked, nil
	}
	next, err := s.asPolled(f, items, e)
	if err != nil {
		return podcast.Episode{}, asked, err
	}
	e.RemovedAt = cmp.Or(e.RemovedAt, s.o.Now().UTC().Format(time.RFC3339))
	if servesAnother(next, e) {
		s.setPlace(ctx, lib, f.ShowID, e.ID, last, place{Listed: listing(e.Enclosure), Reused: true})
		return podcast.Episode{}, asked, errAddressReused()
	}
	s.setPlace(ctx, lib, f.ShowID, e.ID, last, place{})
	return e, asked, nil
}

// givenOn reports whether public show f's feed, asked for later than after (the
// end of the download), has another episode at the address episode e, which has no
// guid, was downloaded from (base, checkpoint.SourceBase): an address goes from an
// episode to the next, so the file there may have been that one's already. An
// error is a feed that did not answer; one that is gone (mayAnswerYet) says nothing
// any more, and the reading before the download stands.
func (s *service) givenOn(ctx context.Context, lib int64, f *podcast.Feed, e podcast.Episode, base string, after time.Time) (bool, error) {
	last, err := s.askFeed(ctx, lib, f, after)
	if err != nil {
		if s.mayAnswerYet(ctx, lib, f.ShowID, err) {
			return false, err
		}
		return false, nil
	}
	items := last.items
	if item, ok := podcast.ItemOf(f, items, e.ID); ok && sourceBase(item.Enclosure.URL) == base {
		return false, nil
	}
	n := slices.IndexFunc(items.Episodes, func(o podcast.Episode) bool { return sourceBase(o.Enclosure.URL) == base })
	if n < 0 {
		return false, nil
	}
	raw := items.Episodes[n].Enclosure.URL
	if podcast.GivenToLater(f, items, &e, raw) {
		return true, nil
	}
	next, err := s.asPolled(f, items, e)
	if err != nil {
		return false, err
	}
	return podcast.AddressTaken(f, next, &e, raw), nil
}

func errAddressGiven() error {
	return fail("identity_changed", "The episode's address was given to another episode while it downloaded.")
}

func errAddressReused() error {
	return fail("enclosure_missing", "The episode left the feed, and its address now serves another episode.")
}
