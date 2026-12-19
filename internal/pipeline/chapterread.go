package pipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
	"github.com/kodestar/audiosilo-bridge/internal/transcript"
)

// readTries is how many times a chapter's file is read before the failure counts, and
// readRetryDelay the wait between two tries.
const (
	readTries      = 3
	readRetryDelay = time.Second
)

// readRetrySleep is the wait before another try (a test stands in one that doesn't).
var readRetrySleep = timeutil.SleepCtx

// errReadChapter marks a chapter's failed read that outlasted its tries: the file may be
// whole, so nothing is rebuilt or settled for in its place.
var errReadChapter = errors.New("read chapter")

// readFailed reports a read that gave no answer about the file (the disk, a permission,
// too many open files), so the file may be whole. One that is missing, or was read and
// holds no transcript (transcript.ErrMalformed), is an answer.
func readFailed(err error) bool {
	return err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, transcript.ErrMalformed)
}

// retryRead reads a chapter's file, again after a wait when the read failed (readFailed),
// readTries times in all. A stage that fails isn't run again by itself: the job following
// the book ends with it, and at retention 0 that deletes the transcripts, so a passing
// error must not get that far. An ended ctx ends the wait, with its error.
func retryRead[T any](ctx context.Context, read func() (T, error)) (T, error) {
	for try := 1; ; try++ {
		v, err := read()
		if !readFailed(err) || try == readTries {
			return v, err
		}
		if serr := readRetrySleep(ctx, readRetryDelay); serr != nil {
			return v, serr
		}
	}
}

// readTranscript is transcript.ReadNormalized of workDir's chapter, through retryRead.
func readTranscript(ctx context.Context, workDir string, chapter int) (transcript.Transcript, error) {
	return retryRead(ctx, func() (transcript.Transcript, error) {
		return transcript.ReadNormalized(filepath.Join(workDir, transcript.JSONDir), chapter)
	})
}

// readChapterFile is os.ReadFile of a chapter's file, through retryRead.
func readChapterFile(ctx context.Context, path string) ([]byte, error) {
	return retryRead(ctx, func() ([]byte, error) {
		return os.ReadFile(path) //nolint:gosec // path derives from the book's work dir
	})
}
