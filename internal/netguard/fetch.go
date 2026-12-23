package netguard

import (
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
)

// Error deliberately contains no remote error text or URL.
type Error struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
}

func (e *Error) Error() string { return e.Message }

type Request struct {
	URL          string
	ETag         string
	LastModified string
	MaxBytes     int64
	// Allow is StreamRequest.Allow: asked about the first URL and every
	// redirect's, a refusal fails the request as blocked_host.
	Allow func(*url.URL) bool
	// Patient is a feed's request: some hosts build a large feed on demand or
	// send it slowly, so its first byte is waited for up to patientHeader and
	// a body that keeps moving (the stall bound) may take up to PatientLimit.
	Patient bool
}

// fetchLimit bounds a Fetch, every try and wait in it. PatientLimit is a
// Patient one's: at the default 32 MiB cap a feed sent at about 110 KB/s
// still arrives.
const (
	fetchLimit   = 3 * time.Minute
	PatientLimit = 5 * time.Minute
)

// headerWait and patientHeader bound the wait for an answer's headers.
// patientRetry is how long after its start a Patient fetch may still begin
// another try: a host silent for the whole wait gets one more (the feed it
// was building may be ready by then), not two.
const (
	headerWait    = 15 * time.Second
	patientHeader = time.Minute
	patientRetry  = 90 * time.Second
)

type Response struct {
	Status       int
	Body         []byte
	URL          string
	Permanent    bool
	ETag         string
	LastModified string
	CacheControl string
}

// Fetch retries only transient failures, enforcing the limit on decoded bytes.
func (c *Client) Fetch(ctx context.Context, in Request) (*Response, error) {
	if !validURL(in.URL) {
		return nil, &Error{Code: "invalid_feed_url", Message: "The feed URL is invalid."}
	}
	if in.MaxBytes <= 0 {
		return nil, &Error{Code: "too_large", Message: "The response size limit is invalid."}
	}
	if !allowedBy(in.Allow, in.URL) {
		return nil, blockedHost()
	}
	limit := fetchLimit
	if in.Patient {
		limit = PatientLimit
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	for attempt := 0; ; attempt++ {
		out, err := c.once(ctx, in)
		if err == nil {
			return out, nil
		}
		failure := classify(ctx, err)
		if attempt >= 2 || !retryable(failure) || failure.RetryAfterSeconds > 10 || ctx.Err() != nil || in.Patient && time.Since(start) > c.patientRetry {
			return nil, failure
		}
		// A wait the deadline cuts short ends on what the feed last answered,
		// not on a timeout of the Bridge's own.
		if c.wait(ctx, RetryDelay(attempt, failure.RetryAfterSeconds)) != nil {
			return nil, failure
		}
	}
}

func (c *Client) once(ctx context.Context, in Request) (*Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// permanent: every redirect followed was a 301 or 308. A response that
	// followed none is no move, even when URL.String spells the URL another
	// way (it re-encodes userinfo that NormalizeFeedURL keeps as given).
	permanent, redirected := true, false
	transport := c.transport
	if in.Patient {
		transport = c.patient
	}
	httpc := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 10 {
			return &Error{Code: "redirect_loop", Message: "The feed redirected too many times."}
		}
		if !validURL(req.URL.String()) {
			return &Error{Code: "invalid_feed_url", Message: "The feed redirected to an invalid URL."}
		}
		if !allows(in.Allow, req.URL) {
			return blockedHost()
		}
		stripRedirectCredentials(req, via)
		redirected = true
		if req.Response.StatusCode != 301 && req.Response.StatusCode != 308 {
			permanent = false
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
	if err != nil {
		return nil, &Error{Code: "invalid_feed_url", Message: "The feed URL is invalid."}
	}
	req.Header.Set("User-Agent", c.userAgent())
	req.Header.Set("Accept-Encoding", "gzip")
	if in.ETag != "" {
		req.Header.Set("If-None-Match", in.ETag)
	}
	if in.LastModified != "" {
		req.Header.Set("If-Modified-Since", in.LastModified)
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out := &Response{Status: resp.StatusCode, URL: resp.Request.URL.String(), Permanent: redirected && permanent && resp.Request.URL.String() != in.URL && resp.StatusCode == 200, ETag: header(resp.Header.Get("ETag")), LastModified: header(resp.Header.Get("Last-Modified")), CacheControl: resp.Header.Get("Cache-Control")}
	if resp.StatusCode == 304 {
		return out, nil
	}
	if resp.StatusCode != 200 {
		return nil, StatusError("feed", resp.StatusCode, retryAfterSeconds(resp.Header))
	}
	if resp.ContentLength > in.MaxBytes {
		return nil, &Error{Code: "too_large", Message: "The response exceeds the size limit."}
	}
	// Cancel a blocked network read after a gap with no body progress. A
	// Patient one's is twice as long, as a host may answer its headers first
	// and build the feed after.
	stall := c.stall
	if in.Patient {
		stall *= 2
	}
	timer := time.AfterFunc(stall, cancel)
	defer timer.Stop()
	rd := io.Reader(&progressReader{r: resp.Body, timer: timer, stall: stall})
	encoding := strings.TrimSpace(strings.ToLower(resp.Header.Get("Content-Encoding")))
	if encoding == "gzip" {
		gz, e := gzip.NewReader(rd)
		if e != nil {
			if corrupt(e) {
				return nil, &Error{Code: "not_a_feed", Message: "The response has invalid gzip data."}
			}
			if ctx.Err() != nil {
				return nil, &Error{Code: "timeout", Message: "The feed stopped responding."}
			}
			return nil, e // the connection's fault (classify): retried
		}
		defer func() { _ = gz.Close() }()
		rd = gz
	} else if encoding != "" && encoding != "identity" {
		return nil, &Error{Code: "not_a_feed", Message: "The response uses an unsupported encoding."}
	}
	out.Body, err = io.ReadAll(io.LimitReader(rd, in.MaxBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, &Error{Code: "timeout", Message: "The feed stopped responding."}
		}
		if corrupt(err) {
			return nil, &Error{Code: "not_a_feed", Message: "The response has invalid gzip data."}
		}
		return nil, err
	}
	if int64(len(out.Body)) > in.MaxBytes {
		return nil, &Error{Code: "too_large", Message: "The response exceeds the size limit."}
	}
	return out, nil
}

// statusCode is a host's HTTP status as a failure code: gone for a 410 (the
// server words it as no longer available), else http_<status>.
func statusCode(status int) string {
	if status == 410 {
		return "gone"
	}
	return "http_" + strconv.Itoa(status)
}

// StatusError is a host's unwanted HTTP answer as the failure a guarded fetch
// reports: statusCode's code, a message naming what was asked for (the feed,
// the episode; never its URL) and the Retry-After the host sent, in seconds.
func StatusError(what string, status, retryAfterSeconds int) *Error {
	return &Error{Code: statusCode(status), Message: "The " + what + " returned HTTP " + strconv.Itoa(status) + ".", RetryAfterSeconds: retryAfterSeconds}
}

// stripRedirectCredentials keeps source credentials within their original origin.
func stripRedirectCredentials(req *http.Request, via []*http.Request) {
	// The HTTP client can copy the initial headers again on each hop. Once the
	// chain crosses an origin, later redirects must not restore those credentials.
	target := origin(req.URL)
	for _, previous := range via {
		if origin(previous.URL) != target {
			req.Header.Del("Authorization")
			req.Header.Del("Cookie")
			req.URL.User = nil
			return
		}
	}
}

// origin is a URL's scheme, host and effective port, so an explicit default port
// (feed.example:443) is the same origin as none.
func origin(u *url.URL) string {
	scheme, port := strings.ToLower(u.Scheme), u.Port()
	if port == "" && scheme == "http" {
		port = "80"
	} else if port == "" && scheme == "https" {
		port = "443"
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// corrupt reports whether a gzip error is the data's fault (an empty body, a
// bad header, checksum or stream), which fails at once; a read the connection
// broke is retried.
func corrupt(err error) bool {
	var stream flate.CorruptInputError
	return errors.Is(err, io.EOF) || errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.As(err, &stream)
}

type progressReader struct {
	r     io.Reader
	timer *time.Timer
	stall time.Duration
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, e := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(r.stall)
	}
	return n, e
}

func (c *Client) userAgent() string {
	return "AudioSilo-Bridge/" + c.version + " (+https://audiosilo.app)"
}

func header(s string) string {
	// Validators are persisted by the server. A URL-valued validator could
	// reflect a private request URL back into its database and job results.
	lower := strings.ToLower(s)
	if len(s) > 512 || strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
		return ""
	}
	return s
}

// retryAfterSeconds is the whole-second delay an answer's Retry-After asks
// for (an HTTP date read against the answer's Date). Unreadable headers give
// no wait.
func retryAfterSeconds(h http.Header) int {
	wait, _ := timeutil.RetryAfter(h)
	return int(wait / time.Second)
}

func retryable(e *Error) bool {
	return e.Code == "dns" || e.Code == "timeout" || e.Code == "network" || e.Code == "http_408" || e.Code == "http_429" || strings.HasPrefix(e.Code, "http_5")
}

// classify names a failed request's code. A request whose context ended (its
// deadline, the job's cancel or ceiling) is a timeout, never a network failure:
// net/http reports a context cancelled with a cause as that cause, not as
// context.Canceled, so ctx itself is checked too. The server counts a
// cancelled poll's network as the feed's failure (BR-CANCEL-RACE).
func classify(ctx context.Context, err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, ErrBlocked) {
		return &Error{Code: "blocked_address", Message: "The feed address is not public or explicitly allowed."}
	}
	var ne net.Error
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || (errors.As(err, &ne) && ne.Timeout()) {
		return &Error{Code: "timeout", Message: "The feed did not respond in time."}
	}
	var cert *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &cert) || errors.As(err, &unknown) {
		return &Error{Code: "tls", Message: "The feed's secure connection could not be verified."}
	}
	return &Error{Code: "network", Message: "The feed could not be reached."}
}

func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + rand.Float64()*0.4)) //nolint:gosec // retry jitter is not a credential
}
