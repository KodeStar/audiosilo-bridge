# CLAUDE.md - AudioSilo Bridge

Guidance for working in this repository. Keep this file updated as the codebase
evolves. This is a repo of the AudioSilo workspace (`~/dev/audiosilo`): read the
workspace [CLAUDE.md](../CLAUDE.md) first, then **`BRIDGE-PLAN.md`** at the
workspace root (the decisions, every phase's scope and the handoff log; it wins
over everything else while the Bridge is being built) and the Bridge section of
[CROSS-REPO.md](../CROSS-REPO.md).

## What this is

The **Bridge**: the optional, always-on companion to an AudioSilo server that
**writes** to the libraries and runs the heavy jobs, so the server stays read-only.

- **It pulls; the server never connects to it** (decision 8). Pairing exchanges a
  one-time code from the console for a `bridge` token (`POST /api/v1/bridge/pair`);
  then a heartbeat every 30 s (`PUT /bridge/status`), long-poll claims
  (`GET /bridge/jobs/next`) and progress (`PATCH /bridge/jobs/{id}`), which renews a
  2-minute lease. The server's `bridge_jobs` row is the intent and the lease; this
  repo's `server_jobs` row is the execution truth.
- **No standalone mode** (decision 2): it always pairs with a server.
- **Mappings are checked, never assumed** (decision 13): see `internal/mapping`.
- **Agents never run in this container** (decision 15): the `agent` image (the
  native claude and codex CLIs, run by `audiosilo-bridge agent-runner`) sees only the
  staging volume it shares with the Bridge and its own `/agent` volume. The Bridge
  drops typed requests there (`internal/agentproto`), never argv; slim, full and
  cuda carry no agent CLI, and config forces the supervisor's model-assisted lane
  and backend failover off. An OpenAI-compatible endpoint's runs (bridge#84) go to
  a second service of that image, `agent-runner --endpoint-only`: its own user and
  staging volume (`agent.endpoint_staging_dir`), no agent volume (docker gives it
  the image's own `/agent` as an anonymous volume, closed to its user), no
  credential, pid 1 (no tini), one run at a time.
- **Internal name** (decision 14): "Bridge" is a working name; rename it with the
  product. The repository and the images are public.

Module path: `github.com/kodestar/audiosilo-bridge`. Code is **AGPL-3.0**.

The engine (ASR, the agent pipeline, QA, spelling, contribution, the scheduler and
supervisor) came from **audiosilo-sidecars** with its history (`git log --follow`
and `git blame` reach the reliability fixes). sidecars stays usable until Phase 4,
then is archived with the manager. Phase 0 imported and tested the engine; Phase 1a
runs it (`internal/app/engine.go`) behind the `sidecars.generate` job
(`internal/generate`), which writes the results into the book's `.audiosilo/`;
Phase 1c adds the description step and the `sidecars.describe` job beside it;
Phase 1d finds a chapterless book's chapters in its narration (`chapter_detecting`,
`internal/chapterdetect`) and adds the `chapters.detect` job.

## Build / test / gate

```sh
# Go (from the repo root). The default build embeds a placeholder page, so it needs
# no Node toolchain and no generated files.
go build ./... && go vet ./... && go test -race ./... && golangci-lint run

# The page (from web/), Node 24 (export PATH="$HOME/.nvm/versions/node/v24.16.0/bin:$PATH")
cd web && npm run typecheck && npm run lint && npm run format && npm test
# NOT `npx tsc --noEmit`: the root tsconfig is references-only, so that checks nothing.

scripts/build-web.sh            # builds web/, syncs it into internal/web/dist, builds bin/ (-tags embedui)
./bin/audiosilo-bridge --data ./data   # first start prints the page's password ONCE

docker build --target slim .    # slim | cuda | agent | full (the default target)

# The Audible fake exists only behind its tag (never in a release build or image):
go vet -tags audiblefake ./internal/audible/... ./internal/audibleacct ./internal/audiblejob ./internal/audiblesync ./internal/app ./cmd/audiblefake
go test -race -tags audiblefake ./internal/audible/... ./internal/audibleacct ./internal/audiblejob ./internal/audiblesync ./cmd/audiblefake
go test -race -tags audiblefake -run Audible ./internal/app
```

**Before a change is done, run the gate of each side you touched**, plus an image
build for a Dockerfile change. golangci-lint is **v2** at a **green baseline**: fix
new findings, don't widen excludes. Go 1.26; a Go bump is three edits (go.mod,
`.go-version`, the Dockerfile's `golang:` tag). CI (`.github/workflows/ci.yml`) runs
both gates on every PR; `image.yml` builds the images on `v*` tags and dispatch;
`release.yml` attaches the worker archives and `checksums.txt` to the tag's release.

> Before adding code, read the workspace **[CODE-HEALTH.md](../CODE-HEALTH.md)**:
> keep logic out of the transport layer, ship a test with every feature, and give
> security-critical code an allowed AND a denied test.

The `-tags embedui` seam: `go:embed` can't reach the repo-root `web/dist`, so the
default build embeds `internal/web/dist-placeholder/` and `-tags embedui` embeds
`internal/web/dist/` (gitignored), which `scripts/build-web.sh` fills. Never commit
`internal/web/dist/`.

## Package layout

Compact map; the per-package rules and history live in [PACKAGES.md](PACKAGES.md):
**read a package's entry before changing it.**

```
cmd/audiosilo-bridge/  serve (default; --data, --listen), version, reset-password, agent-runner,
                       agent-login, worker [install|uninstall] (Phase 1b; worker.go)
internal/
  -- the shell (Phase 0) --
  app/        wiring + the page API's Backend: pairing (Conn), heartbeat (+ estimates),
              mapping checks; engine.go runs the engine (Phase 1a)
  api/        the page's HTTP API (transport only; LAN-only guard; password always;
              Phase 1a: one job, retry, engine)
  link/       client of the server's Bridge routes; hand-mirrored wire types
  mapping/    library mappings: SafeJoin, size comparison, write probe, Registry
  jobs/       generic runner: light/download/pipeline lanes, negotiated interactive
              reserve, bounded admission, claim refresh, leases, recovery and parks
  verify/     bridge.verify, the proof job
  logring/    recent log lines for the page (secrets redacted)
  web/        go:embed of the page (build-tag selected)
  secrets/    sealed-file secrets keyed by AUDIOSILO_BRIDGE_SECRET_KEY or secret.key
  -- Phase 2c-1 --
  netguard/   guarded feed/artwork GETs: public addresses or explicit allowed CIDRs
  podcast/    feed.json v1, URL helpers, parsing, stable names and merge, cadence
  podcastjob/ subscribe, poll, fetch and retain; sealed URLs, locks, recovery and rescans
  -- Phase 2b --
  ghauth/     the GitHub App device flow, refresh, revoke (injectable base URLs)
  accounts/   the Accounts tab's GitHub sign-in and agent credentials (vault-sealed)
  setup/      the setup checklist the heartbeat and the Status tab show
  correct/    meta.correct: an admin's corrections as one correction-batch issue
  config/     config.yaml + AUDIOSILO_BRIDGE_* (bridge.go: the Bridge's own settings)
  store/      SQLite, append-only migrations (0001 the engine, 0002 server_jobs,
              0003 generate_books, contrib_mode, server_id, deleted_stage_spend,
              0004 workers, 0005 books.goal, 0006 accounts, 0007 podcast_shows,
              0008 podcast_artwork_state, 0009 audible_accounts,
              0010 audible_accounts.device_profile, 0011 audible_push + sync health + refusal_kind,
              0012 audible_preorders, 0013 idx_books_unfinished,
              0014 audible_push.reasserted_ms, 0015 server_jobs.priority,
              0016 server_jobs.share_off, 0017 audible_accounts.push_at/push_error,
              0018 audible_accounts.push_reread,
              0019 books.share_skipped, 0020 audible_push.row_read,
              0021 server_jobs.pairing, 0022 audible_removals,
              0023 generate_books.server_id)
  auth/       the page's single password + hashed sessions + login limiter
  -- Phase 1a --
  generate/   sidecars.generate: server job -> engine book -> .audiosilo/ + rescan;
              sidecars.describe (Phase 1c): a description from a finished run's notes;
              chapters.detect (Phase 1d): a chapterless book's chapters, no agent;
              sidecars.contribute (Phase 2b): share kept results with the community
              readalong.align (Phase 3c-1): the ebook lined up with the narration,
              no agent, as .audiosilo/readalong.json
  agentproto/ the staging protocol shared with the agent container (a leaf)
  agentbox/   the Bridge's side: an agent.Runner over the staging dir
  agentrun/   the agent container's side: `agent-runner` (claim, run, harvestable out/)
  endpoint/   Settings > Agent's check of an OpenAI-compatible endpoint (a leaf, bridge#84)
  -- Phase 1b --
  workerproto/ the worker wire protocol (routes, version, task/result shapes; a leaf)
  workers/    the Bridge's side: the segment queue + leases + registry (Hub) and the
              engine's ASR backend (Router: remote, else local or a wait)
  worker/     `audiosilo-bridge worker`: client, run loop, spool, launchd/systemd install
  workerdist/ the worker builds the images carry + install.sh, served on /worker/install.sh
              and /worker/download/{os}/{arch} (a leaf)
  -- the engine (from audiosilo-sidecars; app/engine.go runs it) --
  toolfetch/ audio/ asr/ transcript/ ebook/ scratch/ qa/ spelling/ agent/ repair/
  pipeline/ contrib/ state/ eta/ scheduler/ supervisor/ metaops/ events/ pricing/ fsutil/
  timeutil/ context-aware sleeps and Retry-After parsing
  execfile/ (fork-safe executable writes, a leaf; the tests' fake tools)
  testwait/ (tests only, a leaf: Race and Scaled, a failed test's deadline x4 under -race)
  chapterdetect/ (Phase 1d: chapters from the narration; pure, imported by pipeline)
  epubcfi/ readalong/ (Phase 3c-1: foliate's CFIs in Go; the read-along aligner, map
                       writer and heal/snap planning; pure, imported by pipeline)
  narration/ (Phase 3d-1: the byte-deterministic EPUB made from the transcript; a leaf)
  -- Phase 4a: Audible (from audiosilo-manager, with its history) --
  audible/    the Audible client: PKCE sign-in (paste-back), register, deregister,
              signed library + lastpositions, license, resumable capped download,
              429/503 backoff, injectable endpoints; audiblefake/ (-tags audiblefake
              only): the fake and the scrubbing Recorder
  audibleacct/ the Audible accounts: paste-back sign-in (PKCE + serial in memory 15 min),
              register, vault audible_<id>, mapping on the server first, deregister on remove
  audiblejob/ audible.poll (light): library + pending preorders (orders, remembered) -> paged server books -> BookMatcher ->
              titles in calls of 500 (poll_id, final) -> unambiguous ASIN backfill;
              audible.import (Phase 4b, download lane, one per account): license ->
              resumable download -> ffmpeg decrypt -> placement -> no-replace install
              -> rescan -> ASIN enrich
  audiblesync/ Phase 4c: audible.sync (lastpositions -> furthest-only events) + the push loop (feed -> SetLastPosition)
  importjob/  BookMatcher (link.LibraryBook) + Plan: match and place against a library
  -- LibriVox L6 --
  librivoxjob/ librivox.fetch (download lane): the manifest from meta's LibriVox-shaped
              feed, the sections from archive.org only (https, every redirect checked)
              into a staging folder, Author/Title/NN - Section.mp3 + cover.jpg +
              .audiosilo/librivox.json by one no-replace rename, rescan
  transfer/   book download staging, mapping and lane waits, no-replace file install
  placement/ source/ progress/  (the manager's metadata, series position and progress helpers)
web/          the page: Vite + React 19 + TS + Tailwind v4; pure logic in src/lib
docker/       entrypoint.sh (own /bridge-data, umask 022, drop to PUID:PGID)
Dockerfile    slim | cuda | agent | full; compose.example.yaml: server, bridge, agent
```

**Dependency direction:** `app -> {api, jobs, link, mapping, verify, generate,
agentbox, workers, accounts, setup, correct, store, secrets, config, auth, logring,
web, netguard, podcast, podcastjob, audibleacct, audiblejob, audiblesync, librivoxjob,
endpoint}` plus the engine it wires; `accounts -> {agent, agentproto, ghauth, secrets, store}`; `correct ->
{contrib, jobs, metaops, store}`; `setup -> link`;
`api` calls the injected Backend and the injected `auth.Manager` (login, sessions,
the password), with types from jobs/link/mapping/store/logring/endpoint; `verify -> {fsutil,
jobs, link, mapping, timeutil}`; `generate -> {jobs, link, mapping, store, scheduler, pipeline, ...}`
through its own Engine/Server interfaces; `podcastjob -> {fsutil, jobs, link, mapping, netguard, podcast, secrets, store, timeutil}`;
`podcast -> {fsutil, gofeed, x/net/html, x/text}`; `logring -> podcast`;
`audible -> {progress, source, timeutil}` (its tagged build also `audiblefake`, which never
imports `audible`); `importjob -> {link, placement, source,
audiosilo-server/pkg/match}`; `audibleacct -> {audible, link, secrets, source, store}`;
`audiblejob -> {audible, audibleacct, fsutil, importjob, jobs, link, mapping, placement,
source, store, transfer}` (app wires both); `librivoxjob -> {fsutil, importjob, jobs, link,
mapping, metaops, netguard, placement, timeutil, transfer, audiosilo-server/pkg/match}`; `audiblesync -> {audible, audibleacct, jobs, link, store}`; `transfer -> {fsutil, jobs, link, mapping, progress}`;
`jobs -> {link, store, timeutil}`; `mapping -> {fsutil, link, timeutil}`;
`link -> timeutil`; `timeutil`, `agentproto`, `endpoint` and `workerproto` are leaves; `config -> {agent,
agentproto, fsutil, ghauth, pricing, state}`; `workers -> {asr, fsutil,
scheduler, state, store, transcript, workerproto}`; `worker -> {asr, fsutil, timeutil, workerproto}`
(never `workers`; its tests drive the real `api` + `workers` in-process); `api`
reaches the hub through its own `WorkerHub` interface and `workerproto`, and
serves `workerdist` (a leaf); `agentbox` and `agentrun` each import only
`agent` + `agentproto` and the leaf helpers (agentbox `fsutil` + `timeutil`,
agentrun `fsutil`), never each other, and the engine
never knows either (agentbox is just an `agent.Runner`). The engine's directions are
in PACKAGES.md.

## Conventions

- **`internal/api` is transport only.** It validates and calls the Backend; logic
  lives in `app`, `jobs`, `mapping`, `verify`, where it is unit-tested.
- **The wire to the server is hand-mirrored** (`internal/link`), as every client of
  the server does: a server change to `internal/bridge` or `handlers_bridge.go` is a
  change here, with a test on both sides (CROSS-REPO, the Bridge section). The
  `X-AudioSilo-Client` value must parse with the server's `auth.ParseClient` (a test
  holds its regex).
- **Writes into a library** (Phase 1a on): only typed operations, every path through
  `mapping.SafeJoin` against a CHECKED mapping (mapped AND writable at the mount in
  use, checked again before each write), temp file then rename, umask 022, a
  targeted rescan after, deletes to `.audiosilo-trash/`. A library that isn't mapped
  and writable refuses a new write job (a resumed one parks and waits). Today the
  book writer is `generate` (its three jobs): `characters.json`, `recaps.json`,
  `description.json` (Phase 1c), `chapters.json` (Phase 1d), `readalong.json` (Phase
  3c-1), `readalong.epub` (Phase 3d-1, the EPUB made from the narration; the one
  file a job removes outright rather than to the trash: the Bridge's own, regular
  files only, once a real ebook's map replaces it) and `bridge.json` in the book's
  `.audiosilo/` (a single-file book's prefixed `<stem>.`). `librivox.fetch` (LibriVox L6) writes whole new book folders: its own
  dot staging folder beside the destination (removed outright on a cancel or a
  failure, or by the sweep once abandoned: it holds only the job's own downloads;
  a staging-named folder no state knows goes only while it holds nothing else,
  file by file, never recursively),
  then one no-replace rename,
  never into an existing book. Podcast writers
  require a podcast-kind library and its checked marker mapping (a job claimed
  before the check waits for it, as does a write while no check stands, never
  under a show's lock in a fetch or a retain; only a download already under way
  goes on into its own partial, and its publication waits); they write only the
  root marker, show folders,
  feed.json and sniffed JPEG/PNG artwork. Book writers refuse podcast libraries.
  Episode publication and retention use recovery journals and owned trash.
- **The agent container's files are untrusted** (and the Bridge's are to it): every
  read goes through `agentproto.OpenRegular`/`ReadRegular` inside an `os.Root`, the
  harvest is capped, and the container's own credential never leaves it (only its
  kind is reported).
- **Secrets are never logged or echoed.** The page's one-time password is printed
  once at the first start (and once by `reset-password`, to stdout, never the log);
  the server token, the GitHub sign-in (the Accounts tab's device flow: the token
  pair sealed as one value) and the agent credentials set on the Accounts tab are
  sealed in `<data>/secrets`, and the page API never returns one. `AUDIOSILO_BRIDGE_GITHUB_TOKEN` is read live and no longer sealed (a start
  deletes an earlier Bridge's `github_pat` copy). An agent credential leaves the
  Bridge only as one run's `credential/credential.json`, which the runner deletes
  before the CLI starts, and only when the agent container has none of its own
  (readable by the Bridge's group alone when the runner reports it and can take it so, else by any uid;
  only the runner's own uid's runner.json and exit.json can move it off the group, and
  agent.require_group never does, agentbox/trust.go);
  private podcast feed URLs are sealed before a claim reaches server_jobs, as
  podcast_job_<server id hash>_<job id>_<attempt> (each claim its own, never another
  server's of the same id), then podcast_feed_<show_id>.
  The job secret survives a resumable stop and is deleted at any terminal end.
  An Audible account's sign-in (tokens and the device key: full Amazon account
  access) is sealed as audible_<id> and handed only to the audible client; the
  store, job params and results, logs, the heartbeat and the agent staging dir
  never hold it (tests walk them), and the pasted sign-in page's code is never
  answered or logged.
  An Audible license's key and iv (per book) are held in memory and passed
  only in ffmpeg's argv (`-audible_key`/`-audible_iv`, visible in the container's
  process table: accepted); ffmpeg's stderr is redacted of them, and a test walks
  the import's logs, progress, result, error and files for them.
  Private feed.json files omit feed, enclosure, chapters and transcript URLs. Both
  log sinks and the page API redact URLs, including userinfo, paths and queries.
- **The page answers the local network only and always asks for its password**,
  loopback included (spike 2: an agent on the same network could reach it).
- **The worker routes (`/worker/v1/*`, Phase 1b) take only a worker token**
  (`asw_...`, made on the page, kept as its sha256 in `workers`) and the protocol
  header; the page's routes never take a worker token. Both sides are tested
  allowed and denied. A protocol change an installed worker can't follow bumps
  `workerproto.Version`; an added field doesn't (the worker routes accept unknown
  JSON fields). The worker DOWNLOADS (`/worker/install.sh`,
  `/worker/download/{os}/{arch}`) sit outside `/worker/v1` and take no
  credential at all, only the LAN guard: the program is public and the token in
  the user's command is the credential. The OS/architecture pick from a fixed set,
  never a path.
- **Every feature ships with a test**; security-critical code (the LAN guard, auth,
  SafeJoin, the vault, the claim/lease handling) has allowed AND denied tests.
- **Hyphens, never em dashes**, in docs, comments, UI copy and generated text.
- **Commits** as `KodeStar <kode@audiosilo.app>`, no trailers.

## Status

**Phase 0 (foundations), merged:** the engine import and its cleanup (the scan,
overrides and sightings removed; migrations squashed; runtime renamed; the keychain
replaced by the sealed vault), and the shell: config, store, the server link, the
mapping checks, the generic runner, the page and its API, `bridge.verify`, and the
slim/full/cuda images.

**Phase 1a (generated characters and recaps), merged (spike 1 passed, 6 of 6 books):** the engine
running behind `sidecars.generate` (the pipeline lane, parks reported to the server
and retried from the page, the job following its book's moves, results written to
`.audiosilo/` and an attachments rescan), the agent container (`agentproto`,
`agentbox`, `agentrun`, the `agent` image and compose service, credential refusals
parked as `agent_credential_refused`), the monthly budget, the transcript retention,
supervisor recoveries on by default, the heartbeat's estimates, and the page's
engine card and job view.

**Phase 1b (the native ASR worker):** `audiosilo-bridge worker` (connects out to the
Bridge's page, long-polls SEGMENTS, downloads the FLAC, decodes with `internal/asr`,
uploads the raw transcript; resumes per segment from its spool), `worker
install`/`uninstall` (launchd agent, systemd user unit), worker tokens on the page,
the protocol-version refusal, and the engine's ASR as `workers.Router`: remote when a
worker is connected, else `asr.worker_fallback` (`local`, the default, which yields
to a worker that connects mid-decode; or `wait`, which parks `asr_worker_waiting`
until one connects).

**Phase 1c (own-words descriptions):** the description step
(`pipeline.Executor.Describe`, not an engine stage: its own `describing` stage run
on the book, which the reconcile and the supervisor skip, run under the
scheduler's `Hold` on the book, or inside the contributing stage) writes a spoiler-free
description from the fact notes of the book's opening chapters ONLY (the staged dir
holds `opening.md` and nothing else: no transcript, no `knowledge-final.md`, no later
chapter), validated (shape, length, voice, meta's description schema, the n-gram
check against whatever source text is left: the retention removes an audio book's
transcripts, and an ebook's text goes as it reaches done, so the contributing stage
of a book a `sidecars.generate` job follows runs it first, best effort and once,
while that text is there) and composed with the run's work
and sources. `sidecars.generate` runs it at its finish, after the characters and
recaps are saved (reusing the contributing stage's for free, its check kept; once
more at done when it first ran at a contributing park), and
writes `description.json` with them, but never fails, parks or holds for it (the
result says `description: false` and why; a regenerate that gets none keeps the
earlier file vouched for in `bridge.json`); `sidecars.describe` (advertised beside
`sidecars.generate`) writes one for a book already generated here, parking for the
agent's parks. Local only: a contribution never carries it.

**Phase 1d (chapterless books):** a single file with no usable chapter markers (none,
or one covering the whole file) gets a WINDOWS manifest at inspect (windows of about
25 minutes cut in silences, straight to splitting, which hears each window's
silences in the same decode), is transcribed window by window, then
`chapter_detecting` (after asr, mechanical) finds the chapters in the narration
(`internal/chapterdetect`: spoken headings after a pause, the spike's rules), moves
the window layer into `windows/`, writes the DETECTED manifest, one synthesized raw
per chapter and `chapters_detected.json` (the player's list, grouped by logical
position), cuts the chapter FLACs from the window FLACs (the source only for what
they can't give), and the book carries on as an ordinary chaptered one. A detection
that isn't confident parks `chapters_not_detected` (human only).
`books.goal = chapters` (migration 0005) stops a book there: the `chapters.detect`
job (speech recognition and detection only, no agent, no series lock) writes
`chapters.json` at its done; `sidecars.generate` writes it as soon as the chapters
are found and continues a chapters run rather than transcribing again
(`store.ContinueChapters`, with the job's identity): a finished one from splitting, or
one cancelled at `chapter_detecting` (the server cancels a parked
`chapters.detect` job as it queues the generate job, which waits for it to give way)
going on there to detect again from its kept windows (one that failed there is
cleared, never continued); a new chapters job takes up a
chapters run cancelled (never one that failed) at asr or `chapter_detecting` the same way (BRIDGE-09). **Entry k of the list is logical
position k by construction**: the classification it is grouped by is kept
(`positions_detected.json`) and is the one the later stages use, its positions the
entries' ordinals. chapters.json is never written beside characters and recaps made
without chapters found in the narration (their positions would move), and a
chapters job never clears a finished whole run (nor runs on a file it can't window:
it fails saying why, one marker over only part of it or no length). A chapter's
heading number is the detector's, whatever follows it. Titles found in the
narration are never verified spelling evidence (a detected manifest's
`marker_titles.txt` is empty, and the manifest staged to the spelling agent goes
without them).

**Phase 2b (contributions, Bridge side):** the Accounts tab (`#/accounts`): a GitHub
sign-in with the audiosilo-contributions App's device flow (`ghauth`, `accounts`;
expiring tokens refreshed single-flight and persisted before use, sign-out revokes)
that contributions file with (env, then the sign-in, then `gh`), and agent
credentials handed to the agent container for each run. Two light jobs that write
nothing into a library: `sidecars.contribute` (share a book's kept characters and
recaps) and `meta.correct` (an admin's corrections as one meta correction-batch
issue, guarded per request: a resumed job, or a new one asking for the same
changes whatever its evidence within a day, adopts the issue an interrupted filing
made). The setup checklist (`setup`) on the Status tab's "Get set up" card and in
the heartbeat,
sent only once the server's reply `accepts` it. The monthly agent budget is
editable on the page and applies live.
**Phase 2c-1 (podcast shows, Bridge side):** light podcast.subscribe and
podcast.poll jobs write feed.json v1 and show artwork, then request a targeted
rescan. A library's kind comes from the heartbeat (missing means books); empty
podcast libraries map through .audiosilo/library.json and the marker route.
Stable episode identities and assigned paths survive feed edits and removals;
304 responses do not write. Permanent redirects and itunes:new-feed-url retain
the prior URL hashes; temporary redirects do not change the saved URL. Private
URLs live in the vault only. The guarded client checks every resolved address
and redirect, disables environment proxies, and bounds decoded bodies and stalls.
Spike 5 covered 14 distinct real feeds: gofeed retains podcast extensions and
their attributes, including multiple transcripts, so parsing uses Extensions
with prefixes resolved by namespace URI. Set podcasts.allow_networks (env
AUDIOSILO_BRIDGE_PODCASTS_ALLOW_NETWORKS, comma CIDRs) only for trusted LAN feed
hosts; a non-empty list warns at start and on Status. podcasts.max_feed_mb
(AUDIOSILO_BRIDGE_PODCASTS_MAX_FEED_MB) defaults to 32, accepts 1-64, and applies
at the next start. Neither audio fetching nor player views are part of 2c-1.

**Phase 2c-2a (podcast episodes on disk, Bridge side):** podcast.fetch runs in a
separate download lane of two, podcast.retain in the light lane. Streaming guarded
GETs enforce the episode cap, exact strong-validator resume and one absolute
budget covering probe and publication. The local audio probe sets duration and
codec; bounded ID3 CHAP parsing writes a direct id3_chap attachment. Generations
are pinned and journaled across audio, chapter and feed writes. Retention needs a
matching server aggregate within five seconds of request dispatch on the Bridge's
monotonic clock, journals owned payload into trash, keeps Fetch tombstones and
requests a targeted rescan. Recovery aborts delete journals until audio has moved
into trash. Keep is a soft window: unfinished, favourited, queued, streaming and
fetching episodes remain protected. Retention
policy is API-only; Phase 2c-2b adds on-demand dispatch below.
podcasts.max_episode_mb (AUDIOSILO_BRIDGE_PODCASTS_MAX_EPISODE_MB) defaults to
1024, accepts 1-4096 MiB and applies at the next start. Artwork failure backoff
survives restarts in migration 0008. Marker absence and nonce mismatch are distinct
from a server verification outage; transient errors preserve existing markers.

**Phase 2c-2b (on-demand dispatch, Bridge side):** heartbeat negotiation of
`claim_min_priority` enables a generic opt-in interactive pool (1) and ordinary
download pool (1), with `podcast.fetch` the first participant. Older servers keep
download capacity 2 and receive ordinary claims only. Claims cancel and join when
eligibility changes; recovered jobs renew leases while waiting for bounded admission.

**Phase 3c-1 (read-along, Bridge side):** `readalong.align` lines the book's ebook
(the server's `book.ebook`) up with its narration, sentence by sentence, with no
agent: engine goal `readalong` (inspect windows an unusable marker table; one
mechanical loop-repair round, `qa.MechanicalPlan`), then `readalong_aligning` (ASR
lane: the chapter FLACs a purge took cut again, align, heal the gaps by NoContext
re-transcription, align again, snap the starts to speech onsets) and the map
(`audiosilo-readalong/v1`, CFIs that match foliate's) written as
`.audiosilo/readalong.json` unless under 50% of the text lined up. An earlier engine
run of the same audio is reused by the reuse table (never a whole run cleared), and
a generate job continues a done read-along run at qa_sweep. An ebook run is never
continued, converted nor cleared by a read-along or chapters job: they run in the
audio run beside it (`store.AudioRunKey`), which describe never reads.

**Phase 4a (Audible), stage A:** the manager's `audible`, `importjob`, `placement`,
`progress`, `source` and `transfer` imported with their history (registry dropped:
the vault and the server's columns replace it); the client's deregister, resumable
capped download, `last_updated`, backoff and endpoints; `link.LibraryBook` for the
server's paged listing; the Audible fake behind `-tags audiblefake`
(`AUDIOSILO_BRIDGE_AUDIBLE_FAKE_URL`, `cmd/audiblefake`).

**Phase 4a (Audible), stage B:** the Accounts tab's Audible section (pick the
store, open Amazon's sign-in, paste back the page it lands on, map the account to
a person and a books library with a policy; sign in again, change, remove), the
accounts (`audibleacct`, migration 0009, the vault's `audible_<id>`; the mapping
recorded on the server first; a failed sign-in deregisters its device; removal
forgets locally first, then the server, then Amazon, with pending server removals
retried on the heartbeat), `audible.poll`
(`audiblejob`, light lane: so the heartbeat's features gain `audible`), the link's
Audible routes, and the optional `audible` setup item. The server's Audible routes
are not behind the console's module toggle (the podcasts precedent): the page
signs in either way and, when the server's capabilities report the module off,
says it must be on for the server to poll (bridge#158). Nothing
downloads yet (4b), and places don't sync yet (4c).

**Phase 4b (Audible acquisition):** `audible.import` (`audiblejob/import.go`,
download lane, one per account): the title checked, a license (denials as
`not_released`/`no_rights`/`audible_refused`), the AAXC downloaded to
`<data>/audible/tmp` with a resumable, validated, capped download (If-Range
against the partial's state file; 2.2x free there, 1.1x in the library, else
`disk_full`; one new license on an expired URL, then `offline_url_expired`),
decrypted by ffmpeg `-c copy` to .m4b, placed (the `dest_path`, else the
template, else Auto from the server's books listing; spelled as the disk spells
the folders that exist; never a hidden segment), installed with `transfer.Local`
(never replacing: `exists`; nor joining a book the library has: a destination
in a listed book's folder, or one holding audio, is `exists` before the
download), a rescan and the ASIN enriched (paced on 429 like the poll; a file a
dest_path puts in a disc folder of a book enriches it only under the poll's
matcher and `SpanMismatch` rule). A stop, or a lost claim the server hands out again,
keeps the partial for the next run (swept after 7 days), a cancel or failure
deletes it; a resumed job, or one at the place step, whose library isn't
writable parks `not_writable` and waits for it. The fake
serves a plain .m4b as the AAXC (ffmpeg passes an unencrypted MP4 through with the
key set) with Range, a cut and an expiry. No migration.

**Phase 4c (Audible position sync):** `audible.sync` and the push loop
(`audiblesync`, migration 0011): Audible's places to the server furthest only, the
server's still places back to Audible; a refused account neither syncs nor pushes,
a sync error never refuses one; the page's sync switch went (the console owns it).

**LibriVox L6-1 (Add from LibriVox, Bridge side):** `librivox.fetch`
(`librivoxjob`, LIBRIVOX-PLAN.md L6): the manifest from the Bridge's own meta base,
the sections from archive.org only (`AllowedURL` on every URL and redirect through
netguard's new per-request `Allow`), staged in the library and placed by one
no-replace rename with `cover.jpg` and `.audiosilo/librivox.json`, then rescanned;
resumable per section, its plan and placement marker in `<data>/librivox/`. The
server records the book's LibriVox identity from the job's result (its fold).

See BRIDGE-PLAN.md's Status table for what is next.

Operative caveats carried from sidecars (PACKAGES.md has the detail):
- **audiosilo-meta is pinned** and the schema drift guard
  (`internal/pipeline/schema_drift_test.go`) is strict.
- **whisper.cpp binaries ship on their own cadence** from this repository's
  releases (`toolfetch.WhisperCLIReleaseTag`; the images pin the same tag and
  check each asset's sha256 against that release's `checksums.txt`, which is
  not a pin: a release replaced whole would pass).
- **The engine's book identity is `books.source_path`** (an absolute Bridge path):
  `generate` maps the server's `(library_id, rel_path)` onto it through the checked
  mount, and `generate_books` maps the server job to the engine book (a resumed job
  follows the same one; a mapping is a job's own only for the same library and
  path, since server job ids repeat across servers).
- **Server job ids are only meaningful on their server:** every claim records the
  pairing's `server_id`, and a start drops another server's open jobs.
