package podcastjob

import (
	"cmp"
	"context"
	"log/slog"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/netguard"
	"github.com/kodestar/audiosilo-bridge/internal/podcast"
)

// chaptersTimeout (Options.ChaptersTimeout when set) and chaptersMaxBytes
// bound the GET of an episode's <podcast:chapters> JSON: a slow or
// oversized list is no chapters, never the fetch's failure.
const (
	chaptersTimeout  = 10 * time.Second
	chaptersMaxBytes = 1 << 20
)

// fallbackChapters is the chapter list of episode e's fetch received when
// its audio has no ID3 CHAP frames: the feed item's <podcast:chapters> JSON
// at chaptersURL (through the guarded client, capped in size and time), else
// the stamps its show notes start their lines with. nil when neither gives a
// valid list; a failed, refused or oversized GET falls through to the show
// notes. left is the time the fetch has before its ceiling: the GET runs
// only while at least twice its timeout is left, so a slow list never takes
// the time the publication after it needs (a fetch past its ceiling fails,
// its download with it). A private feed's titles are redacted as its show
// notes' are in feed.json (podcast.RedactStamps).
func (s *service) fallbackChapters(ctx context.Context, private bool, e podcast.Episode, chaptersURL string, received podcast.Fetch, left time.Duration) *podcast.ChapterList {
	if timeout := cmp.Or(s.o.ChaptersTimeout, chaptersTimeout); chaptersURL != "" && left >= 2*timeout {
		stamps := s.chaptersJSON(ctx, chaptersURL, timeout)
		if private {
			podcast.RedactStamps(stamps)
		}
		if list := podcast.StampChapters(stamps, podcast.FromPodcastChapters, e.Path, received); list != nil {
			return list
		}
	}
	return podcast.StampChapters(e.NotesChapters, podcast.FromShowNotes, e.Path, received)
}

// chaptersJSON GETs a <podcast:chapters> document within timeout and reads
// its stamps; nil on any failure, said in the log by its code only (the URL
// may be a private feed's credential).
func (s *service) chaptersJSON(ctx context.Context, raw string, timeout time.Duration) []podcast.Stamp {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := s.o.Fetcher.Fetch(ctx, netguard.Request{URL: raw, MaxBytes: chaptersMaxBytes})
	if err != nil {
		slog.Info("podcasts: an episode's chapters list could not be read; its show notes are tried instead", "code", netguard.Classify(ctx, err).Code)
		return nil
	}
	return podcast.ChaptersJSON(resp.Body)
}
