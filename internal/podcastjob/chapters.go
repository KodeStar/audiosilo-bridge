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
// notes.
func (s *service) fallbackChapters(ctx context.Context, e podcast.Episode, chaptersURL string, received podcast.Fetch) *podcast.ChapterList {
	if chaptersURL != "" && s.o.Fetcher != nil {
		if list := podcast.StampChapters(s.chaptersJSON(ctx, chaptersURL), podcast.FromPodcastChapters, e.Path, received); list != nil {
			return list
		}
	}
	return podcast.StampChapters(e.NotesChapters, podcast.FromShowNotes, e.Path, received)
}

// chaptersJSON GETs a <podcast:chapters> document and reads its stamps; nil
// on any failure, said in the log by its code only (the URL may be a
// private feed's credential).
func (s *service) chaptersJSON(ctx context.Context, raw string) []podcast.Stamp {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(s.o.ChaptersTimeout, chaptersTimeout))
	defer cancel()
	resp, err := s.o.Fetcher.Fetch(ctx, netguard.Request{URL: raw, MaxBytes: chaptersMaxBytes})
	if err != nil {
		slog.Info("podcasts: an episode's chapters list could not be read; its show notes are tried instead", "code", netguard.Classify(ctx, err).Code)
		return nil
	}
	return podcast.ChaptersJSON(resp.Body)
}
