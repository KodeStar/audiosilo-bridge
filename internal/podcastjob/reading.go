package podcastjob

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"path"
	"slices"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
)

// readingShared is how long one reading of a public feed (or its failure)
// serves the downloads of its episodes with no guid: a backlog asks its
// publisher once in that time, not once per episode.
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
	merges         int       // mergesOf before it was asked for: feed.json is newer once that moved on
	asked, at      time.Time // when the last request began, and ended
	err            error     // that request's failure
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
	for i := range items.Episodes {
		items.Episodes[i].Description = "" // most of a feed's size, and a reading is kept
	}
	return reading{url: raw, items: items, etag: resp.ETag, modified: resp.LastModified}, nil
}

// askFeed is public show f's feed as it is now, or as it was read within
// readingShared, if it was asked for later than after and no poll has saved
// another since. A failure is shared as long, but for one of a request made only
// for after: the reading before it still serves the show's other downloads. With
// a failure come the items last read, when feed.json is not newer (else nil).
func (s *service) askFeed(ctx context.Context, lib int64, f *podcast.Feed, after time.Time) (*podcast.Parsed, error) {
	raw, err := s.feedURL(f.FeedURL, false, "", "The saved feed URL is invalid.")
	if err != nil {
		return nil, err
	}
	key := s.indexKey(lib, f.ShowID)
	unlock, err := s.acquire(ctx, key+"|reading")
	if err != nil {
		return nil, err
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
		return last.items, last.err
	}
	asked := s.o.Now()
	next, err := s.readFeed(ctx, raw, last)
	if err != nil && ctx.Err() != nil {
		return nil, err // the job's own end, which says nothing of the feed
	}
	s.heard(ctx, lib, f.ShowID, err)
	if err != nil && shared && last.err == nil {
		return last.items, err
	}
	if err != nil && last.merges != merges {
		next = reading{url: raw}
	}
	next.merges, next.asked, next.at, next.err = merges, asked, s.o.Now(), err
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, r := range s.readings {
		if next.at.Sub(r.at) > time.Hour {
			delete(s.readings, k) // its downloads are over: a big feed's items are not kept for good
		}
	}
	s.readings[key] = next
	return next.items, err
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

// mayPass reports whether err is a request's failure that another attempt may
// not meet (netguard.Retryable).
func mayPass(err error) bool {
	var failure *netguard.Error
	return errors.As(err, &failure) && netguard.Retryable(failure)
}

// itemNow is episode e, which has no guid, as the next poll of public show f
// would save it: its feed.json address may serve the next episode by now. An
// episode the feed no longer lists keeps the address it had while no other one
// took it. One listed where feed.json has a later one, or had until a poll that
// may have read an earlier copy (podcast.MovedBack), waits for the next poll to
// say which of the two feeds is the newer. A feed that does
// not answer fails the job, to be tried again, as another episode's audio would
// be this one's for good; one that is gone (a 404, no longer a feed), or silent
// for feedSilent, leaves e where it was last read to be, or as it is when
// feed.json is the newer.
func (s *service) itemNow(ctx context.Context, lib int64, f *podcast.Feed, e podcast.Episode) (podcast.Episode, error) {
	items, err := s.askFeed(ctx, lib, f, s.lastGet(lib, f.ShowID, e.ID))
	if err != nil {
		if ctx.Err() != nil || mayPass(err) && !s.silentForGood(lib, f.ShowID) {
			return podcast.Episode{}, err
		}
		slog.Info("podcasts: an episode's feed can no longer be read; the episode is downloaded from its last known address", "show", path.Dir(e.Path), "err", err)
		if items == nil {
			return e, nil
		}
	}
	if item, ok := podcast.ItemOf(f, items, e.ID); ok {
		if podcast.MovedBack(f, items, &e, &item, s.o.Now()) {
			if err != nil {
				return e, nil // no poll will say
			}
			return podcast.Episode{}, fail("identity_changed", "The feed read has the episode at an address the saved feed gives to another one.")
		}
		return item, nil
	}
	next := *f
	if _, err := podcast.Merge(&next, items, path.Dir(e.Path), s.o.Now()); err != nil {
		return podcast.Episode{}, err
	}
	e.RemovedAt = cmp.Or(e.RemovedAt, s.o.Now().UTC().Format(time.RFC3339))
	if servesAnother(&next, e) {
		return podcast.Episode{}, errAddressReused()
	}
	return e, nil
}

// readBefore reports whether the show's last reading of its public feed answered
// and was asked for before at: one shared with an earlier download.
func (s *service) readBefore(lib int64, showID string, at time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, ok := s.readings[s.indexKey(lib, showID)]
	return ok && last.err == nil && last.asked.Before(at)
}

// givenOn reports whether public show f's feed, asked for later than after (the
// end of the download), has another episode at the address episode e, which has no
// guid, was downloaded from (base, checkpoint.SourceBase): an address goes from an
// episode to the next, so the file there may have been that one's already. An
// error is a feed that did not answer; one that is gone, or silent for feedSilent,
// says nothing any more, and the reading before the download stands.
func (s *service) givenOn(ctx context.Context, lib int64, f *podcast.Feed, e podcast.Episode, base string, after time.Time) (bool, error) {
	items, err := s.askFeed(ctx, lib, f, after)
	if err != nil {
		if ctx.Err() != nil || mayPass(err) && !s.silentForGood(lib, f.ShowID) {
			return false, err
		}
		return false, nil
	}
	if item, ok := podcast.ItemOf(f, items, e.ID); ok && sourceBase(item.Enclosure.URL) == base {
		return false, nil
	}
	n := slices.IndexFunc(items.Episodes, func(o podcast.Episode) bool { return sourceBase(o.Enclosure.URL) == base })
	if n < 0 {
		return false, nil
	}
	next := *f
	if _, err := podcast.Merge(&next, items, path.Dir(e.Path), s.o.Now()); err != nil {
		return false, err
	}
	return podcast.AddressTaken(f, &next, &e, items.Episodes[n].Enclosure.URL), nil
}

func errAddressReused() error {
	return fail("enclosure_missing", "The episode left the feed, and its address now serves another episode.")
}
