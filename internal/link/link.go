// Package link is the Bridge's client of the AudioSilo server: the pairing
// exchange, the heartbeat, the long-poll job claim, job updates, a book's files
// for the mapping check and a targeted rescan (BRIDGE-PLAN.md Phase 0). The
// Bridge always calls the server; the server never calls the Bridge.
//
// The wire types here mirror audiosilo-server's internal/bridge (Job, Update,
// Status, LibraryStatus, Worker) and internal/api/handlers_bridge.go by hand,
// as every client of the server does (no codegen): a change there is a change
// here, with a test on both sides (CROSS-REPO.md, the Bridge section).
package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kodestar/audiosilo-bridge/internal/timeutil"
)

// ClientHeader names the Bridge on every request (CROSS-REPO.md §20).
const ClientHeader = "X-AudioSilo-Client"

// ClientName is the app part of ClientHeader.
const ClientName = "AudioSilo Bridge"

// The server's job states the Bridge reports (its migration 0047); the
// finished ones are the store's (store.JobDone, ...), the same words.
const (
	StateRunning        = "running"
	StateDone           = "done"
	StateFailed         = "failed"
	StateNeedsAttention = "needs_attention"
	StateCancelled      = "cancelled"
)

// Job is a server job (bridge_jobs) as the Bridge routes answer it.
type Job struct {
	ID        int64           `json:"id"`
	Kind      string          `json:"kind"`
	LibraryID *int64          `json:"library_id"`
	Path      *string         `json:"path"`
	Params    json.RawMessage `json:"params"`
	State     string          `json:"state"`
	Progress  json.RawMessage `json:"progress"`
	Result    json.RawMessage `json:"result"`
	Error     string          `json:"error"`
	// RequestedBy is the admin who queued the job, nil once they are deleted.
	RequestedBy *Requester `json:"requested_by"`
	Priority    int        `json:"priority"`
	Attempts    int        `json:"attempts"`
	LeaseUntil  *string    `json:"lease_until"`
	// CancelRequested asks the Bridge to stop the job: an admin's cancel, or
	// the server's own (its module turned off, an Audible account removed,
	// paused or its sync turned off, a newer request), whose reason the server
	// then keeps as Error while the job runs (jobs words the cancel by it).
	CancelRequested bool    `json:"cancel_requested"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
	ClaimedAt       *string `json:"claimed_at"`
	FinishedAt      *string `json:"finished_at"`
	// ShareOff tells the Bridge to keep the job's results local, filing nothing
	// to the community: the server's Contributions module is off while a
	// sidecars.generate job with contribute "issue" runs (server#218). On the
	// claim and report answers only; an older server sends none.
	ShareOff bool `json:"share_off,omitempty"`

	// receivedAt is when the Bridge read the answer that carried the job, and
	// serverDate that answer's Date header (zero when it sent none): what
	// LeaseExpiry reads LeaseUntil against.
	receivedAt, serverDate time.Time
}

// LeaseExpiry is the job's lease end on the Bridge's clock: the time the
// server's lease_until leaves after its answer's Date, counted from when the
// Bridge read that answer, so a Bridge clock ahead of or behind the server's
// keeps the whole lease (bridge#156). Date has a second's resolution, rounded
// down, so with clocks that agree it reads up to a second (and the answer's
// way here) behind the Bridge's: within that the server's lease_until is
// taken as it is. Read against a Date, the time left is counted from the
// latest the answer can have been made, a second after its Date, so the
// rounding never stretches the lease past the server's. No Date (a job not
// read from an answer) is lease_until as sent. Zero for no lease (a parked
// job has none) or one that can't be read.
func (j *Job) LeaseExpiry() time.Time {
	if j.LeaseUntil == nil {
		return time.Time{}
	}
	until, err := time.Parse(time.RFC3339, *j.LeaseUntil)
	if err != nil {
		return time.Time{}
	}
	if j.serverDate.IsZero() {
		return until
	}
	if skew := j.serverDate.Sub(j.receivedAt); skew > 0 || skew < -dateSlack {
		return j.receivedAt.Add(until.Sub(j.serverDate.Add(time.Second)))
	}
	return until
}

// dateSlack is how far an answer's Date may read behind the Bridge's clock
// with the two clocks agreeing: its second's resolution, rounded down, and
// the answer's time on the way.
const dateSlack = 2 * time.Second

// answered notes when the Bridge read a job's answer and the answer's Date
// (LeaseExpiry).
func (j *Job) answered(h http.Header, at time.Time) {
	j.receivedAt = at
	j.serverDate = timeutil.AnswerDate(h)
}

// Requester names the admin who queued a job.
type Requester struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// Update is the Bridge's report on a job it holds (PATCH /bridge/jobs/{id}).
// Attempt is the attempts value of its claim; nil fields keep their value.
type Update struct {
	Attempt  int             `json:"attempt"`
	State    *string         `json:"state,omitempty"`
	Progress json.RawMessage `json:"progress,omitempty"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    *string         `json:"error,omitempty"`
}

// Status is the heartbeat (PUT /bridge/status).
type Status struct {
	Version   string          `json:"version"`
	Kinds     []string        `json:"kinds"`
	Libraries []LibraryStatus `json:"libraries"`
	Workers   []Worker        `json:"workers"`
	UIURL     string          `json:"ui_url"`
	// Estimates are what the console's confirmation dialog estimates a job from
	// (Phase 1a; omitted when the engine isn't running yet).
	Estimates *Estimates `json:"estimates,omitempty"`
	// Setup is the setup checklist (Phase 2b, FIRST-RUN-PLAN F2). An optional
	// block: sent only once the server's reply lists "setup" in accepts (an older
	// server refuses a heartbeat with a field it doesn't know).
	Setup *Setup `json:"setup,omitempty"`
	// InternetReachable is absent before outbound work or negotiation.
	InternetReachable *bool `json:"internet_reachable,omitempty"`
	// ReadalongNarration: this Bridge makes a read-along from the narration of a
	// book with no ebook (Phase 3d; the server's GET /server lists it in
	// bridge.features). Sent only once a reply accepts it, as the blocks above.
	ReadalongNarration bool `json:"readalong_narration,omitempty"`
	// Flags are this Bridge's optional abilities that need no block of their own
	// (FlagCarryoverCommunity), one list so a later flag needs no negotiation of
	// its own. Sent only once a reply accepts "flags" (AcceptFlags); a server
	// keeps the flags it knows and ignores the rest.
	Flags []string `json:"flags,omitempty"`
}

// Optional protocol features named in the heartbeat reply's accepts.
const (
	AcceptSetup             = "setup"
	AcceptInternetReachable = "internet_reachable"
	AcceptClaimMinPriority  = "claim_min_priority"
	// AcceptReadalongNarration names Status.ReadalongNarration (Phase 3d).
	AcceptReadalongNarration = "readalong_narration"
	// AcceptFlags names Status.Flags (v2.8.0, 21c).
	AcceptFlags = "flags"
)

// FlagCarryoverCommunity is the heartbeat flag saying a later volume's generate
// builds on an earlier volume's community recaps when this Bridge has no notes of
// its own for it (the server's bridge.FeatureCarryoverCommunity). Sent while the
// metadata client is on: without it there is no carryover from the community.
const FlagCarryoverCommunity = "carryover_community"

// Setup is the Bridge's setup checklist: what is done, what is left, whether it
// can contribute to the community now and as which GitHub user.
type Setup struct {
	Items []SetupItem `json:"items"`
	// CanContribute: a GitHub credential resolves (the server reads this before
	// estimates.sidecars.can_contribute).
	CanContribute bool `json:"can_contribute"`
	// GitHubLogin is the signed-in GitHub user ("" for none, or a token from the
	// environment); the console shows it to admins only.
	GitHubLogin string `json:"github_login,omitempty"`
	// GitHubState is why a GitHub sign-in can't be used now (bridge#25):
	// GitHubUnrefreshed (its refresh failed: it waits for GitHub, no sign-in
	// needed; GitHubLogin still names it) or GitHubRefused (sign in again);
	// omitted otherwise. Additive: the server reads the block leniently.
	GitHubState string `json:"github_state,omitempty"`
	// AgentCredential is how the Accounts tab's agent credential reaches the
	// agent container (bridge#79): AgentCredentialGroup (the Bridge's group
	// alone), AgentCredentialWorld (every uid on the staging volume until the
	// runner takes it), AgentCredentialGroupRequired (agent.require_group
	// can't be met, so nothing is handed over) or AgentCredentialFailed (the
	// Bridge couldn't give it to the runner, the agent step says why; a
	// console that doesn't know it shows no hand-off); omitted while no
	// hand-off is in play (the container's own credential, or no live
	// container).
	AgentCredential string `json:"agent_credential,omitempty"`
}

// The setup block's GitHub states (Setup.GitHubState).
const (
	GitHubUnrefreshed = "unrefreshed"
	GitHubRefused     = "refused"
)

// The setup block's agent credential hand-off modes (Setup.AgentCredential).
const (
	AgentCredentialGroup         = "group"
	AgentCredentialWorld         = "world"
	AgentCredentialGroupRequired = "group_required"
	AgentCredentialFailed        = "failed"
)

// SetupItem is one checklist item: its id (paired, libraries, asr, agent,
// budget, github), whether it is done, whether it is required, a short detail,
// and for libraries the ids not yet mapped and writable.
type SetupItem struct {
	ID         string  `json:"id"`
	Done       bool    `json:"done"`
	Required   bool    `json:"required"`
	Detail     string  `json:"detail,omitempty"`
	LibraryIDs []int64 `json:"library_ids,omitempty"`
	// NeedsWorker: the step waits for an ASR worker, so it is fixed on the
	// Workers tab (bridge#28; an older server ignores the key, as it reads
	// the block leniently).
	NeedsWorker bool `json:"needs_worker,omitempty"`
}

// Estimates are the Bridge's figures for estimating jobs, by job family.
type Estimates struct {
	Sidecars *SidecarEstimates `json:"sidecars,omitempty"`
}

// SidecarEstimates estimate a sidecars.generate job: ASR time and agent cost per
// hour of audio (or per ebook) from the books this Bridge finished, the agent
// container's readiness, and the monthly budget with this month's spend.
type SidecarEstimates struct {
	// ASRSecondsPerAudioHour is ASR wall time per hour of audio (the learned rate,
	// else a seed).
	ASRSecondsPerAudioHour float64 `json:"asr_seconds_per_audio_hour"`
	// AgentUSDPerAudioHour and AgentUSDPerEbook are agent spend per hour of audio
	// and per ebook book, nil until a finished book gives one.
	AgentUSDPerAudioHour *float64 `json:"agent_usd_per_audio_hour"`
	AgentUSDPerEbook     *float64 `json:"agent_usd_per_ebook"`
	// Samples is how many finished books the figures come from.
	Samples int `json:"samples"`
	// AgentBackend is the agent CLI the Bridge uses ("" when none).
	AgentBackend string `json:"agent_backend"`
	// AgentReady: the agent container answers and has a credential the provider
	// hasn't refused.
	AgentReady bool `json:"agent_ready"`
	// Subscription: the credential is a subscription login (the cost is notional).
	Subscription bool `json:"subscription"`
	// MonthlyBudgetUSD is the monthly agent cap (0 = none); MonthSpentUSD this
	// calendar month's spend (UTC).
	MonthlyBudgetUSD float64 `json:"monthly_budget_usd"`
	MonthSpentUSD    float64 `json:"month_spent_usd"`
	// CanContribute: a GitHub token resolves, so a job with contribute=issue can
	// file its contribution (without one such a job fails at once).
	CanContribute bool `json:"can_contribute"`
}

// LibraryStatus is one library's mapping as the Bridge checked it.
type LibraryStatus struct {
	LibraryID   int64  `json:"library_id"`
	MountPath   string `json:"mount_path"`
	Mapped      bool   `json:"mapped"`
	Writable    bool   `json:"writable"`
	CheckedPath string `json:"checked_path"`
	Error       string `json:"error"`
}

// Worker is an ASR worker connected to the Bridge (Phase 1b).
type Worker struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
	LastSeen string `json:"last_seen"`
}

// Library is a server library as the heartbeat's answer lists it.
type Library struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Root string `json:"root"`
	Kind string `json:"kind"`
}

// LibraryKind treats a heartbeat from an older server as a books library.
func (l Library) LibraryKind() string {
	if l.Kind == "" {
		return "books"
	}
	return l.Kind
}

// StatusReply is the heartbeat's answer.
type StatusReply struct {
	ServerTime string    `json:"server_time"`
	Libraries  []Library `json:"libraries"`
	// Accepts names the optional blocks and claim options the server takes;
	// an older server sends none.
	Accepts []string `json:"accepts,omitempty"`
}

// Accepting reports whether the reply lists block in accepts.
func (r *StatusReply) Accepting(block string) bool {
	return r != nil && slices.Contains(r.Accepts, block)
}

// Book is an indexed book's files with the size and modification time the
// server sees now (GET /bridge/libraries/{id}/book). Info is the book's identity,
// present only when a path was asked for (never on the sample-book answer).
type Book struct {
	LibraryID int64      `json:"library_id"`
	Path      string     `json:"path"`
	Files     []BookFile `json:"files"`
	Info      *BookInfo  `json:"book,omitempty"`
}

// BookInfo is an indexed book's identity as the server holds it: authors and
// narrators split into credits, series_index as the server stores it ("" for
// none), duration in seconds, and the community work id from the server's
// metadata cache ("" when unknown).
type BookInfo struct {
	Title       string   `json:"title"`
	Authors     []string `json:"authors"`
	Narrators   []string `json:"narrators"`
	Series      string   `json:"series"`
	SeriesIndex string   `json:"series_index"`
	ASIN        string   `json:"asin"`
	ISBN        string   `json:"isbn"`
	Duration    float64  `json:"duration"`
	WorkID      string   `json:"work_id"`
	// Ebook is the book's ebook as the server indexed it (the reader's, the one a
	// readalong.align job aligns; Phase 3c), nil when it has none or the server is
	// older. Since Phase 3d it may be the one this Bridge made from the narration
	// (Source EbookSourceTranscript); a real ebook always wins.
	Ebook *Ebook `json:"ebook,omitempty"`
	// ReadalongFromNarration is the library's option (Phase 3d): a book with no
	// real ebook gets its read-along from the narration. Read live at every job
	// start (false from an older server: no narration build).
	ReadalongFromNarration bool `json:"readalong_from_narration,omitempty"`
	// Chapters are the book's effective chapters as the player gets them, Start
	// in whole-book seconds (Phase 3d; none from an older server).
	Chapters []BookChapter `json:"chapters,omitempty"`
}

// BookChapter is one of a book's chapters: its title and where it starts in the
// whole book, in seconds.
type BookChapter struct {
	Title string  `json:"title"`
	Start float64 `json:"start"`
}

// EbookSourceTranscript is Ebook.Source for the EPUB a Bridge made from the
// narration (Phase 3d).
const EbookSourceTranscript = "transcript"

// Ebook is a book's ebook: its path relative to the library root and its size.
// Source is EbookSourceTranscript for one made from the narration, "" for a
// real one.
type Ebook struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Source string `json:"source,omitempty"`
}

// FromNarration reports an ebook made from the narration (nil: none).
func (e *Ebook) FromNarration() bool { return e != nil && e.Source == EbookSourceTranscript }

// Attachments says which of a book's .audiosilo/ files the server indexed after
// an attachments rescan.
type Attachments struct {
	Characters bool `json:"characters"`
	Recaps     bool `json:"recaps"`
	// Description: description.json (Phase 1c; an older server sends none).
	Description bool `json:"description"`
	// Chapters: chapters.json (Phase 1d; an older server sends none).
	Chapters bool `json:"chapters"`
	Bridge   bool `json:"bridge"`
	// Readalong: readalong.json, a read-along map whose head checked (Phase 3c; an
	// older server sends none).
	Readalong bool `json:"readalong"`
	// NarrationEbook: readalong.epub, a readable EPUB made from the narration
	// (Phase 3d; an older server sends none).
	NarrationEbook bool `json:"narration_ebook"`
}

// LibraryBook is one book of a library's paged listing (GET
// /bridge/libraries/{id}/books?after=&limit=, Phase 4a): what Audible matching
// and placement compare against. Path is relative to the library root; authors
// and narrators are split into credits; series lists every series the book is
// in with its position as the server stores it ("" for none); duration is in
// seconds. (Book is the single-book answer, with its files.)
type LibraryBook struct {
	Path      string      `json:"path"`
	Title     string      `json:"title"`
	Authors   []string    `json:"authors"`
	Narrators []string    `json:"narrators"`
	Series    []SeriesRef `json:"series"`
	ASIN      string      `json:"asin"`
	ISBN      string      `json:"isbn"`
	Duration  float64     `json:"duration"`
}

// SeriesRef is one series a book is in and its position there ("3", "2.5", or
// "" when the server has none).
type SeriesRef struct {
	Name     string `json:"name"`
	Position string `json:"position"`
}

// LibraryBooks is one page of the paged listing. Next is the cursor for the
// following page, "" (the server sends null) on the last one.
type LibraryBooks struct {
	Books []LibraryBook `json:"books"`
	Next  string        `json:"next"`
}

// BookFile is one of a Book's files, its path relative to the library root.
// Duration is its indexed length in seconds (a single-file book's is the
// book's), which a read-along map's whole-book times are built from (Phase 3c;
// 0 from an older server).
type BookFile struct {
	Path     string  `json:"path"`
	Size     int64   `json:"size"`
	ModTime  int64   `json:"mod_time"`
	Duration float64 `json:"duration"`
}

// Paired is what the pairing exchange answers.
type Paired struct {
	Token      string `json:"token"`
	ServerID   string `json:"server_id"`
	ServerName string `json:"server_name"`
}

// Errors the server's answers map to.
var (
	// ErrUnauthorized is a 401: the token was revoked (the Bridge was unpaired,
	// another Bridge paired, its admin lost the role) or a pairing code was wrong.
	ErrUnauthorized = errors.New("the server refused the Bridge's credentials")
	// ErrNotHeld is a job update's 409: the claim no longer holds the job (it
	// finished, was cancelled, or its lease ran out and it was claimed again).
	ErrNotHeld = errors.New("the job is no longer held by this claim")
	// ErrCancelledHere is ErrNotHeld for a job that ended cancelled with no
	// later claim than this one (the 409 not_held's reason "cancelled",
	// bridge#35). The server sends it for any such cancel: an admin's or its
	// own (which never says which), of a parked job (which ends at once) or a
	// working one, a move of its book onto another open job, a lease that ran
	// out after a cancel was asked, a job this claim lost to a lapsed lease and
	// that was cancelled while queued again, and one whose claim the server
	// released as undelivered though the Bridge read it, cancelled then or
	// while queued again (bridge#80). errors.Is reads it as ErrNotHeld too; an
	// older server never sends it, and its jobs read as lost as before.
	ErrCancelledHere = fmt.Errorf("%w: it was cancelled", ErrNotHeld)
	// ErrNoBook is the book lookup's 404 no_book.
	ErrNoBook   = errors.New("no indexed book there")
	ErrNoMarker = errors.New("no library marker there")
	// ErrNotIndexable is a rescan's 404 not_indexable: no indexed book there.
	ErrNotIndexable = errors.New("no indexed book at that path")
	// ErrUnusableAnswer marks a 2xx answer the Bridge couldn't use: not the
	// JSON it expects, or without what it must carry (a pairing's token).
	ErrUnusableAnswer = errors.New("the server's answer couldn't be used")
	// ErrNoHeartbeat is a claim before any heartbeat (409 no_heartbeat).
	ErrNoHeartbeat = errors.New("the server has no heartbeat from this Bridge yet")
	// ErrBadAddress is a server address that isn't an absolute http(s) URL.
	ErrBadAddress = errors.New("the server address must be an absolute http(s) URL")
)

// APIError is any other answer that isn't a success.
type APIError struct {
	Status  int
	Code    string
	Message string
	// RetryAfter is the answer's Retry-After (a 429's wait), 0 when it sent none.
	RetryAfter time.Duration
	// RetryAfterSet distinguishes a valid zero wait from an absent or invalid header.
	RetryAfterSet bool
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("server answered %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("server answered %d: %s", e.Status, e.Message)
}

// maxBody bounds what the Bridge reads of any answer.
const maxBody = 4 << 20

// requestTimeout bounds an HTTP attempt. A claim gets its poll wait plus
// claimSlack on each attempt that reaches the server.
const (
	requestTimeout = 30 * time.Second
	claimSlack     = 15 * time.Second
	// MaxWait is the longest claim wait the server holds (its bridge.MaxWait).
	MaxWait = 25 * time.Second
)

// Client calls one server with the Bridge's token.
type Client struct {
	base             *url.URL
	token            string
	client           string
	httpc            *http.Client
	timeout          time.Duration
	wait             func(context.Context, time.Duration) error
	claimMinPriority *negotiation
	// serverID is the id of the server the pairing reached (Paired.ServerID),
	// "" until WithServerID sets it.
	serverID string
	// pairing is the Bridge's pairing identity the link was made for
	// (WithPairing), recorded with every job claimed on it.
	pairing string
	// retry bounds how a 429 is waited out: requestBackoff, or promptBackoff
	// for a call a person waits for on the page (Pair, Prompt).
	retry Backoff
}

// negotiation is a pairing's claim_min_priority: accepted by its last
// heartbeat reply, unless a withdrawal came after that heartbeat was sent.
type negotiation struct {
	mu       sync.Mutex
	accepted bool
	// gen counts the withdrawals: a heartbeat records its reply only when none
	// came while it was out (bridge#13).
	gen uint64
}

// New returns a Client of the server at serverURL (an absolute http(s) URL)
// authenticating with token. version is the Bridge's, for ClientHeader.
func New(serverURL, token, version string) (*Client, error) {
	u, err := parseBase(serverURL)
	if err != nil {
		return nil, err
	}
	return &Client{base: u, token: token, client: clientValue(version), httpc: &http.Client{}, timeout: requestTimeout, wait: Wait,
		retry: requestBackoff, claimMinPriority: &negotiation{}}, nil
}

// Prompt returns a copy of the client for a call a person waits for on the
// Bridge's page: its 429s are waited out only as long as promptBackoff allows,
// so the answer comes inside the page's write timeout. The copy shares the
// client's transport and claim negotiation.
func (c *Client) Prompt() *Client {
	cp := *c
	cp.retry = promptBackoff
	return &cp
}

// clientValue is the ClientHeader value: "AudioSilo Bridge/<version> (<os>)",
// within the server's grammar (auth.ParseClient).
func clientValue(version string) string {
	v := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune(".+_-", r) {
			return r
		}
		return -1
	}, version)
	if v == "" {
		v = "dev"
	}
	if len(v) > 32 {
		v = v[:32]
	}
	return ClientName + "/" + v + " (" + runtime.GOOS + ")"
}

// parseBase checks a server address: absolute http(s), a host, no credentials,
// query or fragment.
func parseBase(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%w (with no credentials, query or fragment): %q", ErrBadAddress, raw)
	}
	return u, nil
}

// Pair trades a pairing code for the Bridge's token (POST /bridge/pair, no
// credentials). A wrong, used or expired code is ErrUnauthorized.
func Pair(ctx context.Context, serverURL, code, version string) (*Paired, error) {
	c, err := New(serverURL, "", version)
	if err != nil {
		return nil, err
	}
	// A person waits on the page (or a start waits to serve it), and a
	// pairing lockout's Retry-After runs to minutes: never waited out.
	c = c.Prompt()
	var out Paired
	if err := c.do(ctx, http.MethodPost, "/api/v1/bridge/pair", nil, map[string]string{"code": strings.TrimSpace(code)}, &out); err != nil {
		return nil, err
	}
	if out.Token == "" {
		return nil, unusableError{errors.New("the server's pairing answer carried no token")}
	}
	return &out, nil
}

// Heartbeat sends the Bridge's status (PUT /bridge/status) and returns the
// server's libraries.
func (c *Client) Heartbeat(ctx context.Context, st Status) (*StatusReply, error) {
	n := c.claimMinPriority
	n.mu.Lock()
	gen := n.gen
	n.mu.Unlock()
	var out StatusReply
	if err := c.do(ctx, http.MethodPut, "/api/v1/bridge/status", nil, st, &out); err != nil {
		return nil, err
	}
	// A withdrawal while the heartbeat was out (an ignored filter, a pairing
	// change) stands: the reply was written before it, so only the next
	// heartbeat's reply may enable filtered claims again (bridge#13).
	n.mu.Lock()
	if n.gen == gen {
		n.accepted = out.Accepting(AcceptClaimMinPriority)
	}
	n.mu.Unlock()
	return &out, nil
}

// SupportsClaimMinPriority is true only after this pairing's heartbeat accepted it.
func (c *Client) SupportsClaimMinPriority() bool {
	n := c.claimMinPriority
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.accepted
}

// WithdrawClaimMinPriority forgets negotiation after an ignored filter or a
// pairing change. Only the reply to a heartbeat sent after it can enable
// filtered claims again.
func (c *Client) WithdrawClaimMinPriority() {
	n := c.claimMinPriority
	n.mu.Lock()
	n.accepted = false
	n.gen++
	n.mu.Unlock()
}

// Claim asks for the next queued job of one of kinds, waiting up to wait for
// one (at most MaxWait). It returns nil when none came.
func (c *Client) Claim(ctx context.Context, kinds []string, wait time.Duration) (*Job, error) {
	return c.claim(ctx, kinds, wait, nil)
}

// ClaimMinPriority requests a filtered claim only after negotiation. Claim keeps
// the ordinary request unchanged, including on older servers.
func (c *Client) ClaimMinPriority(ctx context.Context, kinds []string, wait time.Duration, priority int32) (*Job, error) {
	if !c.SupportsClaimMinPriority() {
		return nil, errors.New("the server has not accepted min_priority claims")
	}
	return c.claim(ctx, kinds, wait, &priority)
}

func (c *Client) claim(ctx context.Context, kinds []string, wait time.Duration, priority *int32) (*Job, error) {
	wait = min(max(wait, 0), MaxWait)
	// share_off=1: this Bridge honours a job's ShareOff, so the server may hand
	// it a generate-and-share job while its Contributions module is off (it
	// holds one from a claim without it). An older server ignores it.
	q := url.Values{"wait": {strconv.Itoa(int(wait / time.Second))}, "share_off": {"1"}}
	if priority != nil {
		q.Set("min_priority", strconv.FormatInt(int64(*priority), 10))
	}
	for _, k := range kinds {
		q.Add("kind", k)
	}
	var out Job
	cc := *c
	cc.timeout = wait + claimSlack
	status, err := cc.doStatus(ctx, http.MethodGet, "/api/v1/bridge/jobs/next", q, nil, &out)
	if err != nil || status == http.StatusNoContent {
		return nil, err
	}
	return &out, nil
}

// UpdateJob reports on a job the Bridge holds and returns it as stored (its
// CancelRequested asks the Bridge to stop). A claim that no longer holds it is
// ErrNotHeld (ErrCancelledHere when the job was cancelled while it held it).
func (c *Client) UpdateJob(ctx context.Context, id int64, u Update) (*Job, error) {
	var out Job
	if err := c.do(ctx, http.MethodPatch, "/api/v1/bridge/jobs/"+strconv.FormatInt(id, 10), nil, u, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Book returns an indexed book's files (path "" for the library's first book,
// the mapping check's sample). No indexed book there is ErrNoBook.
func (c *Client) Book(ctx context.Context, libraryID int64, path string) (*Book, error) {
	var q url.Values
	if path != "" {
		q = url.Values{"path": {path}}
	}
	var out Book
	if err := c.do(ctx, http.MethodGet, "/api/v1/bridge/libraries/"+strconv.FormatInt(libraryID, 10)+"/book", q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Rescan asks the server to read one path again (POST /bridge/rescan) and
// returns the indexed book's path.
func (c *Client) Rescan(ctx context.Context, libraryID int64, path string) (string, error) {
	var out struct {
		Path string `json:"path"`
	}
	body := map[string]any{"library_id": libraryID, "path": path}
	if err := c.do(ctx, http.MethodPost, "/api/v1/bridge/rescan", nil, body, &out); err != nil {
		return "", err
	}
	return out.Path, nil
}

// Marker reads the nonce the server sees at the library root.
func (c *Client) Marker(ctx context.Context, libraryID int64) (string, error) {
	var out struct {
		Nonce string `json:"nonce"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/bridge/libraries/"+strconv.FormatInt(libraryID, 10)+"/marker", nil, nil, &out); err != nil {
		return "", err
	}
	return out.Nonce, nil
}

type PodcastRescan struct {
	Path     string `json:"path"`
	Episodes int    `json:"episodes"`
}

// RescanPodcast indexes feed.json and answers its indexed episode count.
func (c *Client) RescanPodcast(ctx context.Context, libraryID int64, path string) (*PodcastRescan, error) {
	var out PodcastRescan
	if err := c.do(ctx, http.MethodPost, "/api/v1/bridge/rescan", nil, map[string]any{"library_id": libraryID, "path": path}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RescanAttachments asks the server to re-read only the book's .audiosilo/ files
// (POST /bridge/rescan, mode attachments), never its audio, and returns what is
// now indexed. No indexed book at path is ErrNotIndexable.
func (c *Client) RescanAttachments(ctx context.Context, libraryID int64, path string) (*Attachments, error) {
	var out struct {
		Attachments Attachments `json:"attachments"`
	}
	body := map[string]any{"library_id": libraryID, "path": path, "mode": "attachments"}
	if err := c.do(ctx, http.MethodPost, "/api/v1/bridge/rescan", nil, body, &out); err != nil {
		return nil, err
	}
	return &out.Attachments, nil
}

// HeldTranscript is a book whose transcripts this Bridge keeps until Until
// (Phase 3d): a read-along from the narration made before then needs no new
// speech recognition.
type HeldTranscript struct {
	LibraryID int64
	Path      string
	Until     time.Time
}

// MaxHeldTranscripts bounds PutTranscripts' list, and MaxHeldTranscriptsBytes
// its body (the server refuses more, either way the whole list).
const (
	MaxHeldTranscripts      = 20000
	MaxHeldTranscriptsBytes = 16 << 20
)

// PutTranscripts replaces the server's list of the books whose transcripts this
// Bridge keeps (PUT /bridge/transcripts, until in UTC to the second): the
// estimate's hint, never the job's truth.
func (c *Client) PutTranscripts(ctx context.Context, books []HeldTranscript) error {
	type row struct {
		LibraryID int64  `json:"library_id"`
		Path      string `json:"path"`
		Until     string `json:"until"`
	}
	rows := make([]row, 0, len(books))
	for _, b := range books {
		rows = append(rows, row{LibraryID: b.LibraryID, Path: b.Path, Until: b.Until.UTC().Format(time.RFC3339)})
	}
	return c.do(ctx, http.MethodPut, "/api/v1/bridge/transcripts", nil, struct {
		Books []row `json:"books"`
	}{rows}, nil)
}

// do makes a call whose caller only needs its decoded answer or error.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	_, err := c.doStatus(ctx, method, path, q, body, out)
	return err
}

// doStatus returns the last HTTP status (zero without a response) and retries
// only an explicit 429. The server's limiter refuses the
// request before the route runs, so even consuming a pairing code, claiming
// a job, updating its lease, rescanning or posting listening events is safe
// to retry. A lost response gives no such assurance. How long a 429 is
// waited out is the client's retry (a page call's is shorter: Prompt).
func (c *Client) doStatus(ctx context.Context, method, path string, q url.Values, body, out any) (int, error) {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = q.Encode()
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return 0, err
		}
	}
	var status int
	err := c.retry.Do(ctx, c.wait, func(ctx context.Context) error {
		var err error
		status, err = c.attempt(ctx, method, &u, payload, out)
		return err
	})
	return status, err
}

func (c *Client) attempt(ctx context.Context, method string, u *url.URL, payload []byte, out any) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set(ClientHeader, c.client)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil && resp.StatusCode != http.StatusTooManyRequests {
		return resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil {
			return resp.StatusCode, nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return resp.StatusCode, unusableError{fmt.Errorf("decode the server's answer to %s %s: %w", method, u.Path, err)}
		}
		if job, ok := out.(*Job); ok {
			job.answered(resp.Header, time.Now())
		}
		return resp.StatusCode, nil
	}
	err = answerError(resp.StatusCode, raw)
	var ae *APIError
	if errors.As(err, &ae) {
		ae.RetryAfter, ae.RetryAfterSet = timeutil.RetryAfter(resp.Header)
	}
	return resp.StatusCode, err
}

// unusableError is an answer the Bridge couldn't use (ErrUnusableAnswer),
// worded as its cause.
type unusableError struct{ err error }

func (e unusableError) Error() string   { return e.err.Error() }
func (e unusableError) Unwrap() []error { return []error{e.err, ErrUnusableAnswer} }

// answerError maps a failed answer to its sentinel or an APIError.
func answerError(status int, raw []byte) error {
	var e struct {
		Error  string `json:"error"`
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(raw, &e)
	switch {
	case status == http.StatusUnauthorized:
		return ErrUnauthorized
	case status == http.StatusConflict && e.Code == "not_held" && e.Reason == "cancelled":
		return ErrCancelledHere
	case status == http.StatusConflict && (e.Code == "not_held" || e.Code == "finished"):
		return ErrNotHeld
	case status == http.StatusConflict && e.Code == "no_heartbeat":
		return ErrNoHeartbeat
	case status == http.StatusNotFound && e.Code == "no_book":
		return ErrNoBook
	case status == http.StatusNotFound && e.Code == "no_marker":
		return ErrNoMarker
	case status == http.StatusNotFound && e.Code == "not_indexable":
		return ErrNotIndexable
	}
	msg := e.Error
	if msg == "" {
		msg = http.StatusText(status)
	}
	if len(msg) > 300 {
		msg = strings.ToValidUTF8(msg[:300], "") // cut at a character's boundary
	}
	return &APIError{Status: status, Code: e.Code, Message: msg}
}

// BaseURL is the server address the client calls (normalised: no trailing
// slash).
func (c *Client) BaseURL() string { return c.base.String() }

// WithServerID returns a copy of the client that knows the id of the server it
// reaches (the pairing's server_id), so the link and its server's identity are
// read together (the job runner's one rule for which jobs are this link's).
// The copy shares the client's transport and claim negotiation.
func (c *Client) WithServerID(id string) *Client {
	cp := *c
	cp.serverID = id
	return &cp
}

// ServerID is the id of the server the client reaches ("" when unknown).
func (c *Client) ServerID() string { return c.serverID }

// WithPairing returns a copy of the client made for the Bridge's pairing id
// (the app's pairing.id setting), so a job claimed on the link is recorded
// under the pairing that claimed it, never under one a re-pair made since. The
// copy shares the client's transport and claim negotiation, as WithServerID's.
func (c *Client) WithPairing(id string) *Client {
	cp := *c
	cp.pairing = id
	return &cp
}

// PairingID is the Bridge's pairing the client was made for ("" for none).
func (c *Client) PairingID() string { return c.pairing }

// ServerInfo is the part of the server's public info (GET /api/v1/server) the
// Bridge reads: its id (the one its pairing answer carries) and the Audible
// module's flag (the console's toggle AND its Bridge requirement; nil when the
// server sent none: an older server, or one with no Audible module).
type ServerInfo struct {
	ServerID     string `json:"server_id"`
	Capabilities struct {
		Audible *bool `json:"audible"`
	} `json:"capabilities"`
}

// ServerInfo asks the server for its public info (GET /api/v1/server, sent
// to anyone): a pairing stored without an id learns it here before its link
// counts, and the Accounts tab reads whether the Audible module is on.
func (c *Client) ServerInfo(ctx context.Context) (*ServerInfo, error) {
	var out ServerInfo
	if err := c.do(ctx, http.MethodGet, "/api/v1/server", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
