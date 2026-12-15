// Package timeutil provides cancellable sleeps and parses HTTP retry delays.
package timeutil

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SleepCtx waits for d or until ctx ends. A ctx that has already ended always
// wins, even over a zero or negative d, so a retry loop never goes on after its
// cancel (an expired timer would otherwise race the ended ctx in the select).
func SleepCtx(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil || d <= 0 {
		return err
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// RetryAfter reads a Retry-After value (RFC 9110 section 10.2.3): delay
// seconds (one or more ASCII digits, nothing else; a number too large for any
// wait saturates) or an HTTP date, measured from now (AnswerTime: the answer's
// own Date, so a date is read on the clock that wrote it). Either is capped at
// one day. An explicit zero and a past date both ask for a retry at once; a
// sign, a fraction or anything else unreadable is no value (false).
func RetryAfter(value string, now time.Time) (time.Duration, bool) {
	const limit = 24 * time.Hour
	trimmed := strings.TrimSpace(value)
	if trimmed != "" && strings.Trim(trimmed, "0123456789") == "" {
		// ParseUint saturates on overflow. Clamp before multiplying.
		n, _ := strconv.ParseUint(trimmed, 10, 64)
		return time.Duration(min(n, uint64(limit/time.Second))) * time.Second, true
	}
	date, err := http.ParseTime(trimmed)
	if err != nil {
		return 0, false
	}
	return min(max(date.Sub(now), 0), limit), true
}

// AnswerTime is the time an HTTP answer was made by its own clock (its Date
// header), else time.Now(): the reference an HTTP-date Retry-After in the
// same answer is measured from, so a clock skew between the two hosts does
// not stretch or shrink the wait.
func AnswerTime(h http.Header) time.Time {
	if date, err := http.ParseTime(h.Get("Date")); err == nil {
		return date
	}
	return time.Now()
}
