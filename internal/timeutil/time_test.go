package timeutil

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func TestSleepCtx(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if err := SleepCtx(t.Context(), time.Minute); err != nil || time.Since(start) != time.Minute {
			t.Fatalf("sleep ended after %v with %v", time.Since(start), err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- SleepCtx(ctx, time.Hour) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) != time.Minute {
			t.Fatalf("cancelled sleep ended after %v with %v", time.Since(start), err)
		}

		// An ended ctx wins over a wait that is already due, every time.
		for _, d := range []time.Duration{-time.Second, 0, time.Nanosecond} {
			for range 100 {
				if err := SleepCtx(ctx, d); !errors.Is(err, context.Canceled) {
					t.Fatalf("SleepCtx(ended, %v) = %v, want the cancel", d, err)
				}
			}
		}
		if err := SleepCtx(t.Context(), -time.Second); err != nil || time.Since(start) != time.Minute {
			t.Fatalf("a negative wait waited until %v with %v", time.Since(start), err)
		}
	})
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 2, 12, 0, 0, 250_000_000, time.UTC)
	const day = 24 * time.Hour
	at := func(d time.Duration) string { return now.Add(d).Format(http.TimeFormat) }
	for _, tc := range []struct {
		header string
		wait   time.Duration
		ok     bool
	}{
		{"0", 0, true}, {" 30 ", 30 * time.Second, true}, {"00", 0, true},
		{"86401", day, true}, {"9999999999", day, true},
		{"9223372036854775807", day, true}, {"18446744073709551616", day, true},
		{"9999999999999999999999999999", day, true},
		// A date is measured from now to the date's whole second.
		{at(time.Minute), time.Minute - 250*time.Millisecond, true},
		{"  " + at(2*time.Second) + "  ", 1750 * time.Millisecond, true},
		{at(-time.Minute), 0, true}, {at(2 * day), day, true},
		// Only 1*DIGIT or an HTTP date: no sign, fraction, unit or blank.
		{"", 0, false}, {"   ", 0, false}, {"soon", 0, false},
		{"+5", 0, false}, {"-1", 0, false}, {"-0", 0, false}, {"1.5", 0, false},
		{"1e3", 0, false}, {"0x10", 0, false}, {"1_0", 0, false}, {"5s", 0, false},
		{"５", 0, false}, // a fullwidth digit is no ASCII digit
	} {
		if wait, ok := retryAfter(tc.header, now); wait != tc.wait || ok != tc.ok {
			t.Errorf("retryAfter(%q) = (%v, %t), want (%v, %t)", tc.header, wait, ok, tc.wait, tc.ok)
		}
	}
}

func TestRetryAfterAnswerDate(t *testing.T) {
	date := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	h := http.Header{"Date": {date.Format(http.TimeFormat)}}
	if got := AnswerDate(h); !got.Equal(date) {
		t.Errorf("AnswerDate(Date %s) = %v", h.Get("Date"), got)
	}
	// Whatever the Bridge's clock says, the wait is the answer's Retry-After
	// date read on the answer's own clock.
	h.Set("Retry-After", date.Add(time.Minute).Format(http.TimeFormat))
	if wait, ok := RetryAfter(h); wait != time.Minute || !ok {
		t.Errorf("a dated answer's Retry-After = (%v, %t), want a minute", wait, ok)
	}
	// With no Date to read it against, a date is read on the Bridge's clock.
	h = http.Header{"Retry-After": {time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)}}
	if wait, ok := RetryAfter(h); !ok || wait < 59*time.Minute || wait > time.Hour {
		t.Errorf("an undated answer's Retry-After = (%v, %t), want about an hour", wait, ok)
	}
	if wait, ok := RetryAfter(http.Header{}); wait != 0 || ok {
		t.Errorf("no Retry-After = (%v, %t)", wait, ok)
	}
	for _, bad := range []string{"", "yesterday"} {
		if got := AnswerDate(http.Header{"Date": {bad}}); !got.IsZero() {
			t.Errorf("AnswerDate(Date %q) = %v, want zero", bad, got)
		}
	}
}
