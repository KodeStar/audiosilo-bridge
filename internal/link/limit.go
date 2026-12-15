package link

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
)

// Backoff bounds how a job waits out the server's 429s to one call: the
// answer's Retry-After when it sent one (an explicit zero asks again at once;
// inside a lease budget only the first time, zeroFloor after that), else
// First, doubling with each 429 in a row; Tries asks in all, each wait at
// most Max.
type Backoff struct {
	Tries      int
	First, Max time.Duration
	clamp      bool // wait Max for a longer Retry-After instead of giving up
	useLease   bool // use the handler's remaining lease when known
}

// Wait is the wait before asking again after the limited-th 429 (e) in a row.
// false gives the call up: Tries asks made, or a wait over Max. The doubling
// stops at the first wait over Max, so no count of 429s overflows it (a
// shift would, into a zero or negative wait asked again at once), and a
// limited below 1 counts as the first.
func (b Backoff) Wait(e *APIError, limited int) (time.Duration, bool) {
	if limited >= b.Tries {
		return 0, false
	}
	wait := e.RetryAfter
	if !e.RetryAfterSet {
		wait = b.First
		for n := 1; n < limited && wait > 0; n++ {
			if wait > b.Max/2 {
				if b.clamp {
					return b.Max, true
				}
				return 0, false // the next doubling is over Max
			}
			wait *= 2
		}
	}
	if wait > b.Max {
		if b.clamp {
			return b.Max, true
		}
		return 0, false
	}
	return wait, true
}

// zeroFloor is Do's least wait, inside a lease budget, after a 429 in a row
// whose Retry-After asks for less (an explicit zero, or a date under a second
// away read on the Bridge's clock for an answer with no Date): the budget asks
// without a bound on tries, so a server that keeps answering zero would
// otherwise be asked with no pause at all until it ends (bridge#156). Outside
// one, Tries bounds it.
const zeroFloor = time.Second

// Outside a known job lease the default allows three attempts. A handler
// that can defer work earlier supplies its own Backoff.
var requestBackoff = Backoff{Tries: 3, First: time.Second, Max: time.Minute, clamp: true, useLease: true}

// promptBackoff bounds a call a person waits for on the Bridge's page (Pair,
// Client.Prompt), whose answer must come inside the page's 60 s write timeout:
// a Retry-After over 10 s (a pairing lockout's runs to minutes) is answered
// at once rather than clamped and waited.
var promptBackoff = Backoff{Tries: 3, First: time.Second, Max: 10 * time.Second}

type retryingKey struct{}
type lastErrorKey struct{}
type retryDeadlineKey struct{}

// WithRetryDeadline supplies the end of a running job's 429 budget. Each
// refused request reads it once, so renewals benefit later requests without
// keeping one permanently limited request alive. A zero time means no known
// lease. Calls with their own Backoff keep their own policy.
func WithRetryDeadline(ctx context.Context, deadline func() time.Time) context.Context {
	return context.WithValue(ctx, retryDeadlineKey{}, deadline)
}

// leaseDeadline is the end of ctx's 429 budget (WithRetryDeadline) while it is
// still ahead; zero with none, or one already past (a lapsed lease, or, for a
// lease read from an answer with no Date, the Bridge's clock ahead of the
// server's: Job.LeaseExpiry), which leaves the ordinary budget.
func leaseDeadline(ctx context.Context) time.Time {
	deadline, _ := ctx.Value(retryDeadlineKey{}).(func() time.Time)
	if deadline == nil {
		return time.Time{}
	}
	if until := deadline(); until.After(time.Now()) {
		return until
	}
	return time.Time{}
}

// WithLastError keeps the last refusal's original message after retries.
// Server-queued handlers use it to report their usual failure to the server.
func WithLastError(ctx context.Context) context.Context {
	return context.WithValue(ctx, lastErrorKey{}, true)
}

// SingleAttempt leaves retries to the caller. The job reporter uses it while
// holding its send lock so a 429 wait cannot delay newer progress or a finish.
func SingleAttempt(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryingKey{}, true)
}

// Retry applies the link's usual 429 budget to a call that must prepare each
// attempt itself, such as a refresh that takes a fresh progress snapshot.
func Retry(ctx context.Context, call func(context.Context) error) error {
	return requestBackoff.Do(ctx, Wait, call)
}

// Do retries a rate-limited request within b. A job can own the wait (for
// example, to slow subsequent enrichment PUTs). Its call must use the supplied
// context so the link shares that budget. Only missing or invalid headers get
// jitter, between half and all of the exponential delay.
func (b Backoff) Do(ctx context.Context, wait func(context.Context, time.Duration) error, call func(context.Context) error) error {
	if ctx.Value(retryingKey{}) != nil {
		return call(ctx)
	}
	ctx = SingleAttempt(ctx)
	// After the first refusal, a known lease turns the budget into time:
	// callCtx ends at its deadline and the call is asked until then.
	callCtx, until := ctx, time.Time{}
	budgetOver := func() bool {
		return !until.IsZero() && ctx.Err() == nil && (callCtx.Err() != nil || !time.Now().Before(until))
	}
	var err error
	attempt := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		next := call(callCtx)
		if errors.Is(next, context.DeadlineExceeded) && budgetOver() {
			break // the lease budget ended, return the last refusal
		}
		attempt++
		err = next
		busy, limited := RateLimited(err)
		if !limited {
			return err
		}
		if attempt == 1 && b.useLease {
			if until = leaseDeadline(ctx); !until.IsZero() {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithDeadline(ctx, until)
				defer cancel()
				b.Tries = math.MaxInt
			}
		}
		delay, retry := b.Wait(busy, attempt)
		if !retry {
			break
		}
		if !until.IsZero() && busy.RetryAfterSet {
			delay = busy.RetryAfter // the lease bounds the wait, even for a Retry-After over Max
			if delay < zeroFloor && attempt > 1 {
				delay = zeroFloor
			}
		}
		if !busy.RetryAfterSet && delay > 0 {
			delay = delay/2 + rand.N(delay-delay/2) //nolint:gosec // jitter only spreads retries
		}
		if !until.IsZero() && time.Now().Add(delay).After(until) {
			break // the next ask would come after the lease budget: give up now
		}
		waitErr := wait(callCtx, delay)
		if err := ctx.Err(); err != nil {
			return err
		}
		if budgetOver() {
			break
		}
		if waitErr != nil {
			return waitErr
		}
	}
	if ctx.Value(lastErrorKey{}) != nil {
		return err
	}
	return fmt.Errorf("the server is still rate limiting the Bridge (attempt %d): %w", attempt, err)
}

// Rescan waits: RescanWait's step per attempt and its most.
const (
	rescanStep    = 5 * time.Second
	rescanWaitMax = time.Minute
)

// RescanWait is how long a job waits before asking again after its attempt-th
// rescan failed with err (a server busy or restarting): attempt x 5 s, or a
// 5xx's Retry-After when longer (a share_not_answering 503 asks for 30 s,
// bridge#156), at most a minute and never past a running job's lease budget
// (WithRetryDeadline; one already past, as in Backoff.Do, leaves the minute).
// A 429 is no rescan's to wait out: the link already spent its own budget on
// it.
func RescanWait(ctx context.Context, err error, attempt int) time.Duration {
	wait := time.Duration(max(attempt, 1)) * rescanStep
	var busy *APIError
	if errors.As(err, &busy) && busy.Status >= http.StatusInternalServerError && busy.RetryAfterSet {
		wait = max(wait, busy.RetryAfter)
	}
	wait = min(wait, rescanWaitMax)
	if until := leaseDeadline(ctx); !until.IsZero() {
		wait = min(wait, time.Until(until))
	}
	return wait
}

// Wait waits d, or until ctx ends (timeutil.SleepCtx). An ended ctx always
// wins, so a zero wait (an explicit Retry-After: 0) never lets a cancelled job
// go on.
func Wait(ctx context.Context, d time.Duration) error {
	return timeutil.SleepCtx(ctx, d)
}

// Transient reports whether the same call may be answered differently if made
// again soon: a 5xx, a 408 or a 429. Any other status is the server's answer
// however soon it is asked again.
func (e *APIError) Transient() bool {
	return e.Status >= http.StatusInternalServerError ||
		e.Status == http.StatusRequestTimeout || e.Status == http.StatusTooManyRequests
}

// RateLimited reports whether err is the server's 429 (for Backoff.Wait).
func RateLimited(err error) (*APIError, bool) {
	var e *APIError
	if errors.As(err, &e) && e.Status == http.StatusTooManyRequests {
		return e, true
	}
	return nil, false
}
