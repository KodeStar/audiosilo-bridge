# PACKAGES.md - AudioSilo Bridge per-package internals

The full annotated package map: per-package invariants, incident history, and
load-bearing rules. **Read the entry for any package you touch before changing
it.** CLAUDE.md keeps the compact tree and the dependency direction; this file is
the detail.

The engine packages (toolfetch through supervisor, metaops, events) came from
audiosilo-sidecars with their history (`git log --follow` reaches it), and their
entries keep sidecars' milestone names (M1-M9) and incident history: "the daemon"
there is the Bridge now, and the folder scan, its overrides and the library
sightings they mention were not carried over (the server's index is the library).
The shell (link, mapping, jobs, verify, app, api, logring, web, cmd) is new, and so
are Phase 1a's generate (the sidecars.generate job) and the agent container's three
(agentproto, agentbox, agentrun). Phase 4a imported audiosilo-manager's audible,
importjob, placement, progress, source (source.go), transfer (Local) and registry
(BlobStore, overrides) the same way, with their history; registry went in the same
change (the vault and the server's audible_titles columns hold its jobs).


```
cmd/audiosilo-bridge/     entrypoint, its subcommands: `serve` (the default; --data
                          ($AUDIOSILO_BRIDGE_DATA, else ~/.audiosilo-bridge), --listen; prints the
                          page's one-time password once on the first start, never logged),
                          `version`, `reset-password` (--data; app.ResetPassword: a new
                          generated password printed once and every session signed out,
                          the pairing and secrets kept; refuses a folder with no bridge.db
                          and root in a folder another user owns), `agent-runner` (the
                          agent container's entrypoint: agentrun.Main; --staging /staging,
                          --home /agent, --slots 1) and
                          `agent-login claude|codex` (agentrun.Login, run once inside the agent
                          container; --home /agent). `help` prints the usage.
cmd/audiblefake/          Phase 4a, ONLY with -tags audiblefake: serves the Audible fake
                          (--listen 127.0.0.1:8099, --lastpositions-max 10) for a live check.
internal/
  config/   config.yaml in <data>/ + AUDIOSILO_BRIDGE_* env overrides; Load/Save/Validate.
            bridge#84: agent.backend takes openai-compatible; agent.openai_compatible
            {base_url, model, models} (AgentEndpointConfig) is its endpoint, LIVE
            unlike the rest of agent.* (the box reads the address per run, the
            engine takes EndpointModels() on a save). Validate: the address by
            agentproto.CheckBaseURL whenever set, model names by ValidModel, models'
            keys by state.RoutesModel, and with that backend an address and a model
            for every stage (ModelStages: the agent stages, then describing): a
            rule config.yaml alone can't answer when the environment sets one, so a
            file-only load (fileOnly) leaves it out and SaveFile checks its bytes as
            the next start reads them (decode with the environment) before writing.
            normalizeBridge trims them (the address without its trailing slashes, a
            blank stage model dropped). AUDIOSILO_BRIDGE_AGENT_BACKEND now goes
            through applyBridgeEnv (locks the page; empty = unset, as the others),
            as do ..._OPENAI_COMPATIBLE_BASE_URL and ..._OPENAI_COMPATIBLE_MODEL.
            agent.endpoint_staging_dir (AUDIOSILO_BRIDGE_AGENT_ENDPOINT_STAGING_DIR,
            absolute, cleaned, restart-to-apply, "" = none) is the endpoint's own
            agent service's staging dir; AgentRunsDir is where the configured
            backend's runs go (that dir for openai-compatible, else
            AgentStagingDir). Sharing a dir with agent.staging_dir is refused by
            agentbox's Status, not Validate (a Bridge that won't start is worse). The
            key is a vault secret (secrets.EndpointAPIKey), never config.
            Phase 2c-1: podcasts.allow_networks (CIDR strings, default empty;
            AUDIOSILO_BRIDGE_PODCASTS_ALLOW_NETWORKS comma-separated) and
            podcasts.max_feed_mb (1-64, default 32;
            AUDIOSILO_BRIDGE_PODCASTS_MAX_FEED_MB). Both apply at restart.
            Phase 2c-2a: podcasts.max_episode_mb (1-4096, default 1024;
            AUDIOSILO_BRIDGE_PODCASTS_MAX_EPISODE_MB) is a separate audio cap.
            The Bridge's own settings are bridge.go: server.url, public_url (the page
            as the LAN reaches it, sent as the heartbeat's ui_url), libraries (library
            id -> the folder the Bridge sees it at; MountFor falls back to the
            server's own root path, so a compose stack mounting the libraries at the
            same path needs none) and mapping.check_minutes (default 10: a check
            stats files and writes a probe, so not every 30 s heartbeat, which would
            keep Unraid array disks awake). AUDIOSILO_BRIDGE_LIBRARIES is
            "<id>=<path>;..." (a path may hold a comma). A value the environment sets
            is recorded (EnvSet) and locked on the page; SaveFile edits config.yaml's
            OWN values (loaded without the environment), and an edit (app's
            SaveSettings) never assigns a locked setting, which the page sends back
            unchanged, so a save never writes an env value into the file. A
            malformed env value fails the start rather than being ignored; an EMPTY
            one (compose's ${VAR} of an unset variable, a blank template field)
            counts as unset: it neither locks the page nor fails the start. The
            engine's settings below are restart-to-apply, except asr.worker_fallback
            (Phase 1b, AUDIOSILO_BRIDGE_ASR_WORKER_FALLBACK, local|wait, default
            local, normalized lower-case): the router reads it per segment and the
            page edits it.
            Engine history: metadata.base_url; agent.queue_concurrency controls
            agent-lane books and
            agent.max_agents_per_book controls safe within-book fan-out; legacy
            agent.concurrency retains its historical global cap. M2 added tools.
            {ffmpeg_path,ffprobe_path,auto_download} - the SINGLE source of truth for
            tool paths. M3a made asr.* live: backend
            (auto|mlx-whisper|whisper-cpp), model, language, whisper_cli_path (the
            full and cuda images set it to their baked /opt/whisper/whisper-cli). There
            is no asr.device knob (no backend honors an override yet). Changing
            asr.backend or the tool paths takes effect only on a RESTART (the backend
            is resolved once at startup). M5 made agent.*
            LIVE: backend (""|claude|codex), capacity, claude_path/codex_path,
            timeout_minutes, and the per-stage claude/openai model maps (keys are agent
            stage names, and Phase 1c's description step, "describing":
            state.RoutesModel). Validate rejects an unknown backend, an unknown model-map key,
            or timeout_minutes < 1; Default() seeds the claude map ("describing":
            sonnet). M7 added
            contribution.{mode [issue|local], core_repo (add-work), community_repo
            (sidecars), auto_purge, poll_minutes, api_base_url} (restart-to-apply;
            api_base_url for tests/GHE). Retired settings load via
            foldLegacyContribution + Config.Deprecations: `repo` -> core_repo (an
            explicit core_repo wins), mode `pr` -> issue. The reliability round added
            agent.book_budget_usd (default 75; 0 in yaml normalizes to the default, so
            set a very large value to effectively disable; Validate rejects negative;
            env AUDIOSILO_BRIDGE_AGENT_BOOK_BUDGET_USD; restart-to-apply like the
            rest of agent.*) - the per-book agent-spend cap runAgent enforces.
            Phase 1a (bridge.go, each with an AUDIOSILO_BRIDGE_* variable that locks
            it like the rest): agent.staging_dir (the dir shared with the agent
            container; absolute or "", which AgentStagingDir reads as <data>/staging
            without writing it into the config, so a saved file doesn't pin the data
            dir), agent.claim_timeout_seconds (default 120, 10-3600: how long a run
            waits for the container to claim it before the book parks
            agent_unavailable), agent.monthly_budget_usd (default 100, decision 7; 0
            is NO cap and is kept as written, unlike book_budget_usd; negative, NaN
            and Inf refused) and transcripts.retention_days (default 30, 0-3650; 0
            deletes a finished book's transcripts when its job ends). An env integer
            that doesn't parse becomes -1, which Validate refuses (envInt).
            agent.backend "" now means claude (the app maps it; the engine's own
            agent.Select, which read "" as auto, is never called on the Bridge).
            supervisor.automatic_actions defaults ON (the Bridge's jobs are pressed and
            left to run; each recovery is capped per book per day), and
            normalizeBridge forces supervisor.model_assisted,
            model_automatic_actions and allow_backend_failover OFF whatever the file
            or the environment says (decision 15: each would run an agent CLI in the
            Bridge), so what the config shows is what runs. On the Bridge the agent
            concurrency comes from the agent container's --slots (runner.json), so
            agent.concurrency/queue_concurrency/max_agents_per_book and
            claude_path/codex_path are read and validated but inert, and
            contribution.mode is overridden per book by the job's contribute param.
            Each inert setting (those, the three forced-off supervisor switches and
            the settings only the model lanes read) set to a non-default value is a
            Config.Ignored notice ("<key> is ignored on the Bridge: <why>",
            ignoredOnBridge, taken before normalizeBridge), which app logs once at
            the start beside Config.Deprecations.
  toolfetch/ fetches the three external artifact families, all gated by
            tools.auto_download and confined to <data>/tools: ffmpeg/ffprobe static
            builds (explicit path -> next to the binary -> $PATH -> HTTPS download,
            in-process extraction w/ per-entry name sanitization, -version
            self-check; ported from audiosilo-server; Linux and Windows BtbN's
            master build, macOS (bridge#187, the server's server#697) Martin Riedl's
            native 8.1.2 build per arch, each zip SHA-256 pinned (macSpec, the
            server's pins: move both together), any download's redirect to plain
            http refused; the images use their distro's ffmpeg: Debian's, Ubuntu's in `cuda`, none in `agent`); the whisper-cli release
            binaries (EnsureWhisperCLI uses the platform and device to select an asset
            from this repository's WhisperCLIReleaseTag, sha256 verified against the release's
            checksums.txt, temp-dir extraction under a hard size budget, --help
            self-check, atomic install + .meta written last; CPU fallback on
            accelerated self-check failure, device-aware cache hit, an install
            from an older tag kept when the new checksums.txt lists the same
            archive sha256 (one manifest fetch, the .meta re-stamped), stale-cache
            degrade when a refresh fails); and ggml ASR models (EnsureModel: size
            floor + .meta sidecar + atomic rename). LocateBinary is the shared
            no-download lookup. A missing artifact degrades gracefully (the stage
            parks/fails that book; the daemon keeps working).
            A downloaded binary's first run never fails with ETXTBSY (bridge#12,
            #16): every tool is written unlocked (writeMode; ffmpeg/ffprobe copied
            out of the temp extract dir by copyExec, a plain atomic copy;
            whisper-cli chmodded where it was extracted), and runSelfCheck, every
            downloaded tool's first run, retries a run refused as busy
            (busyRetries) until the child forked mid-write has exec'd. No install
            holds the fork lock: every fork in the process would wait for it.
  timeutil/ SleepCtx waits for a duration or context cancellation. Audible,
            agent and pipeline retries, generate, GitHub sign-in, the job
            runner and worker, verify, the scheduler, agentbox, toolfetch,
            netguard, mapping and the podcast and LibriVox jobs use it, and
            link.Wait is it. It checks cancellation first, even for a zero or
            negative delay, so an ended context never loses a race to an
            expired timer.
            RetryAfter(header) is the one Retry-After parser (RFC 9110,
            bridge#161): delay seconds as 1*DIGIT (an oversized number
            saturates; no sign, fraction or other spelling) or an HTTP date,
            either capped at 24 h. A date is read against the answer's own Date
            (AnswerDate), else the Bridge's now, so a clock skew between the
            hosts doesn't change the wait. The server link, the Audible client
            and the feed fetches all use it; the feed rounds the wait down to
            whole seconds. AnswerDate is also what link's lease reads (zero
            with no Date). Each client sets its own limit on how long to wait.
  fsutil/   small filesystem helpers shared by the engine and the writers
            (WriteFileAtomic, ...). Phase 4b: install*.go (moved from podcast)
            InstallNoReplace(root, temp, name, link): an exclusive hard link (it
            reports linked: the caller removes the temp), falling back where hard
            links are unsupported (LinkUnsupported) to RenameNoReplace (renameat2
            RENAME_NOREPLACE on Linux) or RenameIfAbsent; an existing target is
            ErrExists (fs.ErrExist). free_*.go: FreeBytes(path) on Linux, macOS,
            FreeBSD, DragonFly, AIX and Windows (a BSD's negative count, inside the
            root reserve, is 0; another Unix answers errors.ErrUnsupported, which
            callers read as unknown); nospace_unix.go / free_windows.go: IsNoSpace(err)
            (ENOSPC/EDQUOT; Windows' disk-full errors) and IsReadOnly(err) (EROFS,
            which fs.ErrPermission doesn't match; ERROR_WRITE_PROTECT).
            v2.7.0 (bridge#24): StatWithin(path, d) is os.Stat bounded by d
            (ErrStatTimeout, wrapped in a PathError) with one stat in flight per path:
            a later ask of a path still out waits on that one, so a poll over a hung
            SMB mount never piles up blocked stats. The detected list's CheckCurrent
            stats the audio through it (pipeline.SourceStatWait, 10 s), and so does a
            generate job's look at where the book is now before it (bookFileNow).
            bridge#65: ReadDirWithin(path, d) is os.ReadDir bounded the same way (one
            read in flight per path; each caller gets its own copy of the entries,
            as from ReadDirNWithin), and audio.ResolveSourceWithin resolves a book's
            audio through both, as the generate job's markersFile does.
            BR-OPENAI-2: LstatWithin(path, d) is os.Lstat bounded the same way, and
            ReadDirNWithin(path, n, d) a folder read of at most n entries (never
            whole; one n per path), for the endpoint's agent service's mount check
            (agentrun's mounts.go). LookWithin(op, path, d, look) bounds any other
            look the same way, one in flight per op and path (mapping's write
            probe, ProbeWritable). ChangeWithin(op, path, d, do, late) is
            LookWithin for a look that writes (a podcast check's marker): its
            answer goes to every caller still waiting (a call that finds the
            change already out past d is ErrStatTimeout at once, never handed a
            look that old), and when every caller gave up past d, late says what
            becomes of it: one late.Keep takes is kept for the next call of that
            op and path within late.For, which gets it at once instead of a
            change of its own (a mount too slow for d still gets one through);
            any other, and a kept one no call came for, goes to late.Undo, so
            nothing it made is left with nobody to clean it up; the change stays
            out until the undo is done (a call meanwhile is ErrStatTimeout,
            never a change of its own racing the undo).
  execfile/ writes files the process will exec at once with syscall.ForkLock
            held for reading from open to close, so a concurrent fork can't hold
            the write descriptor and make the exec fail with ETXTBSY (WriteFile).
            A leaf; every test's fake tool uses it (it replaced the test-only
            testexe). Keep the locked write small, never a download or a large
            binary: every fork in the process waits for it. fsutil.WriteFileAtomic
            is not fork-safe for an executable run at once. execfile/forktest is
            the shared fork-stress test (execfile's and toolfetch's).
  testwait/ tests only, a leaf (the server's internal/testwait, server#492): Race,
            a build-tag const, and Scaled(d), d x4 under -race. When to Scale a
            wait and when to wait for the event instead: the package doc.
  audio/    the mechanical audio stages: Inspect (ffprobe -> probe.json + normalized
            manifest.json; marker parsing + contiguity ported from audio_extract.py;
            single-file marker books AND multi-file "files" books) and Split (ffmpeg
            each chapter -> mono/16k FLAC under chapters/, resumable via temp+rename,
            per-chapter progress, ctx-cancel clean). A marker-style split first
            STAGES the source m4b into the work-dir split-source/ directory
            (stageMarkerSource: one sequential 4MB-buffered copy, atomic rename, a
            complete staged copy is reused by a retry only while its size still
            matches a statable source - an unreachable source trusts the cache, a
            REPLACED source re-stages - skipped entirely when every chapter is
            already split, removed after success; the DIRECTORY is registered in
            scratch's artifact table so a failed/cancelled split's copy is
            reclaimable; a staging failure DEGRADES to splitting directly from the
            source - staging is an optimization, never a precondition) - ffmpeg
            otherwise reopens the same often-SMB-mounted file once per chapter, and
            enough rapid random-access opens can wedge macOS's SMB client. Both
            halves are TIME-BOUNDED so a wedged mount cannot hang invisibly behind
            the liveness heartbeat: each chapter conversion gets max(10min, 2x its
            audio duration) and the staging copy max(15min, a size-derived budget) -
            a bound hit is a loud, non-transient error, mirroring
            asrChapterDecodeBound. IsTransientSourceErr owns the transient
            FUSE/Nextcloud EINTR shape the pipeline's split retry classifies with.
            Pure/tool-driven, no scheduler deps.
            chapterFromMarker's vocabulary covers "Chapter N", with the title introduced
            by punctuation, an underscore, or NOTHING BUT WHITESPACE ("Chapter 1
            Suffering from Success", "Chapter 1 (Series Name)", "Chapter_1" - the literal
            word "Chapter" is what makes a loose tail unambiguous), digits or
            spelled-out, plus "N. Title" and bare-number tables ("001".."064", "-1-").
            The tail still REQUIRES a separator, which is what keeps "Chapter 10a"
            unrecognized: a split chapter announces one number twice and no contiguous
            manifest can express that, so those books belong with the agent.
            ROUTING IS MarkerStats.Usable() = Contiguous AND Complete, and both halves
            are load-bearing. Contiguous is the numbering check. Complete is COVERAGE:
            UnmappedSpans reports every run of recording time no chapter covers, with the
            marker titles occupying it, and an interior run >= MaxInteriorGapSec (60s) or
            an edge run >= MaxEdgeGapSec (180s) means narration was lost. Numbering alone
            said nothing about it, so 27 books silently dropped 61 hours of Interludes,
            Side Stories, Prologues and Epilogues - never split, never transcribed, no
            park and no note, their sidecars written as though that audio did not exist.
            The two thresholds are measured, not guessed: over the 294-book corpus
            interior holes are bimodal (one 9s encoder artifact, then nothing until 211s,
            above which all 173 are real narration), while the edges are where credits,
            bloopers and retailer samples legitimately live. A title-only marker table
            (no marker states any number) that TILES the recording is numbered by its own
            time order - positionalChapters, MarkerStats.Positional - exactly as a
            multi-file book is numbered by file order; refusing only for the single-file
            case was an inconsistency, not a safety property. A GAPPY title-only table is
            still not numbered: the hole is precisely what must reach a human.
            ReparseMarkerManifest recovers a draft for free after a parser upgrade (gated
            on the draft being non-contiguous, NOT on coverage - an agent-harvested map
            legitimately has edge holes where it excluded credits, so widening the gate
            would re-derive over the agent's work; it preserves the draft's Title AND
            Duration, since the stage bounds the agent's intervals against that duration).
            Inspect/Reparse return MarkerStats {Seen,Recognized,Contiguous,Positional,
            Unmapped,Complete}: Seen>0 with Recognized==0 is a parser vocabulary gap, NOT
            a markerless file - the two were indistinguishable in the metrics for three
            dialects running. Recognized stays the honest PARSER count, so a positionally
            numbered table reports Recognized 0 and Positional true rather than claiming a
            dialect was understood. A StyleFiles book reports Seen/Recognized 0 (its
            probe.json holds no marker table at all) and Complete true (its chapters are
            laid end to end from each file's duration), so markers_seen never fabricates a
            dialect signal. The deterministic reparse records NO RateSample - it is a
            sub-millisecond re-derivation of a stage whose real cost is the agent round
            it skipped, so observing it would collapse the markers_normalizing EWMA (the
            same rule as repair's free known-failed skip).
            Phase 1d (windows.go): a single file with NO usable markers (none, or one
            covering >= 95% of the file: a title, not a table; markerless) gets a
            WINDOWS manifest (StyleWindows): windows of about 25 min (target 1500 s,
            each cut at the middle of the longest silence whose middle is within
            120 s of the target, one 240 s silencedetect probe per cut, time-bounded;
            no silence or no ffmpeg cuts at the target, and a probe that fails (its
            bound ran out on a wedged mount) ends the probing, the rest at their
            targets (windowCuts); a file under 1800 s is one window; a cut that
            would leave under 300 s isn't made). Inspect takes
            ffmpegPath for the probes; its stats are Usable, so the book goes
            straight to splitting (the manifest's Style says windows; no stats flag).
            Several markers in an unknown dialect are still a vocabulary gap
            (markers_normalizing); ReparseMarkerManifest recovers a book an older
            parser parked there with no chapters and no usable markers into windows
            (cut at the targets: the reparse reads no audio). Split cuts a windows
            manifest like a markers one
            (staging: any style but files), and HEARS ITS SILENCES IN THE SAME DECODE
            (encode's listen: -af aformat 16 kHz mono + silencedetect, info-level log
            parsed before the FLAC is published): chNNN.silences.json beside each
            window FLAC, on the file's timeline, keyed by the window's span.
            WindowSilences reads them (a span that differs is never used), else
            hears the window FLAC once and keeps them the same way (WindowHeard:
            whether either is there, without hearing anything). ProbedSize is the
            size probe.json states for a single file (ffprobe's format.size; 0
            unknown). CutFromWindows
            cuts a detected manifest's chapters from the window FLACs (moved to
            WindowAudioDir, windows/chapters/): a chapter inside one window a seek in
            it, one across window edges its trimmed parts joined by the concat filter
            (exact to the sample: tested to the millisecond), a complete FLAC skipped,
            a chapter whose window is gone left (counted) for Split from the source.
            DetectSilences runs silencedetect (-40dB, 0.4 s) over a span of a file and
            returns silences on the FILE's timeline (ffmpeg reports them relative to
            the seek; an ffmpeg before 7 prints a tiny time with an exponent, which the
            parser takes). Every chapter, clip and window FLAC shares flacOutputArgs.
            Manifest.Detected marks the markers-style manifest
            chapter_detecting writes; WindowsDir ("windows") is where it moves the
            window layer. ParseNumberWords exports the marker parser's number words
            (chapterdetect reads spoken headings with it).
            Phase 3c-1: InspectWith(opts) with InspectOptions.WindowUnusable (goal
            readalong): a single file whose marker table isn't Usable() gets the WINDOWS
            manifest a markerless one does (chapter boundaries don't matter to an
            alignment, and markers_normalizing is an agent stage); Inspect is
            InspectWith with none. CutSpan(parts) cuts one mono/16 kHz FLAC across
            chapter FLACs of one file (the heal's clip; cutParts shared with the
            windows).
  asr/      the ASR backend abstraction (M3a/M3b): Backend{ID,Detect,EnsureReady,
            Transcribe} over a normalized Job (audio/outDir/chapter/prompt/language),
            producing RAW per-chapter output byte-for-byte. Two backends behind
            Select (auto|mlx-whisper|whisper-cpp): mlxwhisper (darwin/arm64; manages
            a pinned venv under <data>/tools/mlx-venv, model self-downloads via HF)
            and whispercpp (all platforms; whisper-cli resolves local-first via
            toolfetch.LocateBinary, else the toolfetch auto-download cache - Detect
            is optimistic when auto-download can supply a binary, EnsureReady(ctx)
            performs the fetch + downloads ggml-large-v3-turbo; an explicit
            whisper_cli_path that does not resolve is a loud error; NoContext is
            -mc 0 (v1.9.1 skips the initial prompt and rolling history). A run that wrote no JSON is
            an error, a stale one removed first, since whisper-cli exits 0 on a bad
            argument: bridge#72; a gated live test, TestWhisperCppLiveCLI, runs a real
            whisper-cli). One job at a
            time is the scheduler's job (Lane A cap 1); this package doesn't
            self-serialize. Never seeds the initial prompt with a guess. Gated live
            smoke: -tags asrlive. Phase 1b: Job.Start/Duration place the audio in
            the book (a worker task carries them; a local backend reads only Duration);
            the Bridge's engine runs every Job through workers.Router. DecodeLimit is
            the backstop on a local backend's tool: at least 2 h, else 4x the audio
            (12x on a CPU), always past the pipeline's asrChapterDecodeBound, whose
            timeout retries and parks where a tool killed here fails the book.
  transcript/ the normalized transcript contract (audiosilo-transcript/v1) + Sanitize
            (NaN/Infinity->null, string-aware) + format-detecting adapters (openai-whisper
            /mlx AND whisper.cpp -ojf; its special tokens, [_..._] and <|...|>, are no
            words) + Complete (resume/skip test, ports
            transcript_is_complete) + writers (transcripts-json/ normalized,
            transcripts-text/ concatenated text). NEVER writes transcripts-raw/.
            The optional from_incomplete_raw (bridge#165) marks a transcript sanitizing
            derived from an incomplete raw; a document without it still reads.
            ReadNormalized's ErrMalformed is a file that was read and holds no transcript
            (a rebuild may replace it), never a read that failed.
            Phase 1d: EncodeOpenAI, the openai adapter's inverse through its own
            types (round-trip tested): chapter_detecting renders its re-timed raws
            with it (the pipeline writes them, not this package).
  chapterdetect/ Phase 1d: a chapterless book's chapters from its narration. PURE (no
            I/O, no clock), table-tested. Detect(words on the whole-book timeline,
            silences, duration) -> chapters (contiguous 0..duration, each with spoken,
            heading, heading_at, pause, and number: what its "chapter" heading says,
            of a merged pair the chapter one's, else 0) + a confidence verdict. The
            spike's rules:
            a heading word (chapter/part/book/stave/day/volume/episode + a number in
            the next 1-5 words: digits 1-999, ordinals first..tenth, audio's number
            words, never past a word that ends in punctuation ("Chapter One. Two days
            later" is 1) and several words only as one English cardinal ("one hundred
            and twenty one" is 121, "one two" no number: the marker parser would add
            them up); or prologue/epilogue/interlude/preface/introduction/afterword/
            foreword/intermission alone; never "dedication") after a pause >= 1.5 s
            (the gap from the word before, or the longest silence ending within
            [t-3, t+0.6], silences that touch within 0.05 s joined first: a window
            cut splits a pause in two; the book's start counts); headings at the
            same time in transcript order; a number that runs straight on into
            "of" is no heading ("Book 10 of The Messenger" in Cosmic Ride's
            credits, the spike's one invented boundary; "Chapter 3. Of Mice and Men"
            after a break still is); per numbered word the longest strictly
            increasing run (numbers may skip); headings within 6 s merged ("Epilogue.
            Day 101"); boundary = the heading word's start - 0.2 s, never before the
            word before; title = the words up to the first 0.8 s gap within 10 words
            (never shorter than heading + number), punctuation trimmed, all-lower or
            all-upper title-cased, <= 200 bytes; audio before the first heading under
            180 s joins chapter 1, longer is "Opening". Not confident (books of 60 min
            or more): under two headings, a chapter over max(90 min, 3 x median), or
            a numbered run (not "day") missing over a quarter of its numbers; each
            with a plain reason. A shorter book with no heading is one chapter.
            Silence is audio.Silence (an alias); MaxTitleBytes / ClipTitle are the
            one 200-byte title bound every composed title keeps to (generate's
            chapterTitle, the pipeline's joined titles).
            Corpus (the env-gated pipeline test, 2026-10-17): every spoken story
            boundary of A Christmas Carol, The Emperor's Soul, The Black Gate,
            Cosmic Ride and Past Tense within 0.66 s (median 0.06-0.14 s), nothing
            invented but Emperor's Soul's spoken headings its publisher merges. Past
            Tense's reference is another master's list (6.5 s longer): the test maps
            it onto the file by a fitted line (about -3.8 s, +59 ppm) first.
  narration/ Phase 3d-1 (read-along from the narration, a leaf: standard library and
            x/text only): Build turns the transcript (words with whole-book times, the
            server's chapters, Passages of repaired text standing in for a chapter an
            unhealed loop crossed) into a plain EPUB3 and its sentences. One section
            per chapter by start (one titled for the book when there is at most one
            chapter; an untitled one is "Part N"; an empty one is left out). The
            pieces are made words first (joinTokens, bridge#191): a piece with a
            leading space starts a word, one without continues it (whisper.cpp's
            sub-word tokens, "A"+"udible", "didn"+"'t"; mlx-whisper's "-seven",
            ".org"), closing punctuation alone continues it however spaced, a 2 s
            pause starts one anyway, and a Passage's pieces are left out first (no
            word is joined across one); the stored transcripts keep that leading space,
            so held ones join too, and the map is made from the same words (JoinedText
            joins words the same way for an unhealed chapter's Passage). A
            sentence ends at end punctuation or a 2 s pause (at most 60 words), a
            paragraph at a 1 s pause once it holds 2 sentences or 30 words (at most 250).
            Every sentence, spoken or a Passage's, is a <span id="as-N"> (v2.8.0, for an
            EPUB with Media Overlays, server#737: its SMIL needs an element per
            sentence), N from 1 in each chapter's file (one spine item a chapter, never
            split, so an id is unique in its file and not in the book), headings left out
            (they have no span and aren't in the map); one space, outside the spans,
            between two.
            Sentence.ID is that id, so the spans in the file and the map's spans and
            gaps are one list (TestNarrationMapIsTheSentenceSpans). Same transcript,
            same ids. The map and the server go by the CFI's steps, but the player's
            reader saves a page that starts at a whole sentence as /4/6/4[as-3], and
            foliate looks that id up before the steps: that is why N starts again in each
            chapter (a chapter heard the same keeps its file and its places when another
            one changes). In a chapter that changed itself, such a place moves by the
            sentences added or lost before it.
            Changing this layout changes every EPUB's sha256 and KOReader digest, and the
            CFIs and XPointers inside its paragraphs.
            BYTE-DETERMINISTIC: stored zip entries written raw with their CRCs, a 1980
            date, fixed versions and modes; dcterms:modified 2000-01-01, the
            identifier urn:audiosilo:narration:<sha256 of the section bodies>; a
            golden sha256 test pins it. Text is NFC with XML-invalid characters out.
  epubcfi/  Phase 3c-1: a Go port of foliate's epubcfi.js (pin 78914aef, the frontend's
            FOLIATE_PIN.txt), a leaf over x/net/html and x/text: a minimal DOM
            (ParseXML: encoding/xml non-strict with HTML entities for
            application/xhtml+xml; ParseHTML for text/html; comments and PIs dropped,
            CDATA as text, whitespace text kept),
            FromRange/ToRange/FromElements/Parse/Compare, offsets in UTF-16 code units
            as the DOM's, and WalkText (epublib.mjs's walkText: script/style skipped,
            the BLOCK set, a source newline a space) with CFI(start, end) over its rune
            offsets. Held to golden CFIs foliate itself wrote (testdata/golden.json from
            scripts/cfi-golden/gen.mjs, Node 24 + exact-pinned jsdom, not in CI; Alice
            plus synthetic sections: CDATA, entities, comments, PIs, adjacent text
            nodes, ids, astral characters, a text/html item, deep nesting) in both
            directions; a test checks the copied epubcfi.js's sha256 against the pin
            line.
  readalong/ Phase 3c-1: the read-along aligner, PURE apart from reading the EPUB (no
            clock, no exec): a port of the spike's Python (.readalong-spike/tools/align)
            held to it by an env-gated parity test (AUDIOSILO_READALONG_SPIKE=<spike
            dir>: sentences within 2%, body coverage within 0.5 pp, shared
            sentence-start median under 0.05 s, every CFI resolving;
            AUDIOSILO_READALONG_MAPS=<dir> writes the five corpus maps in the v1
            format). CheckEPUB reads the zip directory, rights and package before ASR.
            OpenEPUB/ReadEPUB (regular file <= 256 MiB, DRM refused:
            META-INF/rights.xml or an encryption.xml beyond font obfuscation, sha256 of
            the bytes; the spine with each section's CFI), LoadText (every content
            document walked; Sections() the linear ones, a linear="no" item is a note
            not narrated in place), textnorm (TOKEN_RE, NFKD, apostrophes out, digits
            spelled out with years in pairs; SplitSentences), Align (interned tokens,
            unique 5-gram candidates, RANSAC + LIS placement of up to 8 clusters per
            section, anchors resolved, gaps filled by an int32 Needleman-Wunsch with 1:1
            to 1:5 moves under 4M cells, then sentences; chaining resets per placed
            unit, and the second cluster's threshold is max(20, 0.02 nB) as the spike
            meant), Compose (whole-book time = the SERVER's file durations in its order
            + the in-file chapter start + the word time, never the manifest's cross-file
            starts; a heal's patch replaces the words in its window (splice.go). Its clip is
            decoded HealClipPad (1 s, measured over 19a-2's edges corpus, bridge#209)
            wider each side (HealClip: never past its file's chapters), so both decodes
            hear the edge words whole; WHOLE words change hands, their pieces joined by
            the rule that makes words (wordTail, narration.Continues; not in a script
            written without spaces, nor a word a dash joins to it, "-five" after
            " twenty": it is spoken on its own). At each edge the two are stitched at a
            word both have within 0.5 s, the first transcript's within 1 s of the edge
            (seam), the pair whose two words outside the window agree first, so "no, no"
            pairs with its own; else each word goes by its middle (cut). A long window in
            two goes on from the first half's words. HealPatch keeps no patch for a clip
            that heard no word in the window),
            HealWindows ([prev.end - 0.5, next.start + 0.5] per unaligned run,
            2-600 s; a section's TRAILING run from prev.end - 0.5 for its text at 10
            characters a second + 10 s, never past its chapter's end nor the next
            section's first aligned sentence, at most 600 s (a chapter-end loop, CotW
            in the 3c-1 live run); a section's LEADING run of 100 characters or more
            (under that, an unread chapter heading, nothing is heard again) up to
            next.start + 0.5 for its text likewise, never before its chapter's start nor
            the last aligned sentence before the section; cut at file boundaries, plus the extra windows
            (tail_verdicts and each local run of repeated 6-grams). Overlapping or
            touching windows merge, then long windows split into clips of at most 600 s), Onset/Snap (10 ms frame energies on one grid per
            chapter, p10 + 0.3 (p95 - p10), after-pause/run-start/mid-flow; start =
            onset - 0.1 s, never past end - 0.2 s nor before raw - 0.5 s), Build/Encode
            (audiosilo-readalong/v1, keys in order, times clamped to the book and
            rounded to 0.01, file durations to 0.001, book-relative paths, coverage
            {text, audio}, audio_gaps over 5 s; refused over MaxMapBytes 16 MiB).
            Text coverage (TextCoverage, both alignment passes) counts sentence
            characters from the first aligned sentence to the last. A chapter with a
            missing or partial transcript also counts the unaligned text before the
            first when it plays before that sentence's chapter, and after the last
            when at or after the last's (one between is inside the body already; a
            partial one loses only its end). The map and the report carry that
            figure; the publish decision uses the report's body_coverage, the body
            alone (TextCoverage with nothing lost).
            Phase 3d-1: FromNarration lines up the EPUB narration.Build made with
            the sentences it returned (each found in order in its section's text, so
            every span keeps the time it was written with, its CFI inside its
            sentence's element, [as-N] asserted; a sentence not found is an
            error, never a guess); LoopWindows is HealWindows's merge and split for
            windows given directly (tail verdicts and loop runs).
            workdir.go names the stage's work-dir files (readalong/request.json,
            words.json, heal/, map.json, align_report.json, narration.epub) so scratch can
            name them too. testdata/alice.readalong.json is a regenerated spike map.
  ebook/    M9: the epub front half. BuildUniverse turns audiosilo-meta pkg/extract's
            per-section split into the LOGICAL chapter universe the sidecars publish
            positions against, then WriteChapterText/WriteManifest materialize it.
            Two rules are load-bearing: quarantine is POSITIONAL (everything outside
            the first..last numbered section is excluded regardless of length -
            a trailing promo excerpt of ANOTHER book is a full chapter, so any
            word-count rule waves it through), and a Loose label reading is accepted
            only when the whole book's labels form a contiguous run (Contiguous),
            because "I An Irate Neighbor" and "MIX" are ambiguous per-label. Find
            walks a library for .epub files and reads each OPF for identity, never a
            content document. Pure + table-tested; a 33-book corpus test is env-gated
            on AUDIOSILO_EPUB_DIR.
  scratch/  per-book DirSize gauge + Purge (removes chapters/ and split-source/,
            keeps durables), confined to the work root. Reclaimed manually (purge-scratch), by M7's
            auto-purge when a book reaches done (contribution.auto_purge, default on),
            and by the startup GC (async, reservation-guarded, done books only).
            A purge also invalidates the split sentinel (scheduler.purgeInvalidatedStages)
            so a later retry re-splits rather than skipping into an empty chapters/.
            Phase 1a: PurgeTranscripts is the transcript tier of the Bridge's retention
            (decision 5; WHICH books and WHEN is generate's policy): Purge, plus every
            transcripts-* layer (transcripts-corrected/ included, a durable to Purge),
            the root files that quote the transcript (spelling candidates and reference
            matches, the QA reports, qa_plan.json and qa_accepted.json, tail_verdicts,
            corrections.log, repairs.log) and the predecessor's *.txt chapter copies
            under spelling-refs/. It KEEPS knowledge-final.md (a sequel's fact pass
            inherits it, and v2.8.0's facts/carryover-community.json beside it),
            the spelling ledger and rules, the prior-* carryover and the
            series glossary, the manifest, the _done/ sentinels and the sidecars: a
            finished book keeps its work dir because series carryover reads it.
            Confined like Purge (the denied case is tested); the file names come from
            the owning packages' constants (spelling.RefsDir/PriorPrefix/
            SeriesGlossaryFile/CorrectionsLogFile, qa.AcceptedFile), never literals.
            Phase 1c: it keeps the description step's chapter_positions.json and
            sidecars/description.json (neither quotes the transcript). Phase 1d: it
            removes windows/ (a chapterless book's window raws and detection) and
            keeps chapters_detected.json (titles only; chapters.detect reuses it).
            Purge reclaims windows/chapters/ (audio.WindowAudioDir, no sentinel): the
            window FLACs chapter_detecting removes itself once the chapters are cut,
            left only by a run stopped in between (a re-run splits from the source).
            Purge reclaims readalong/heal/ (clips and raws). Purge deletes through an
            os.Root on the work dir: a directory reached by a symlink out of it is
            refused (the purge fails) but every other one still goes, and the caller
            (scheduler purgeScratchInner) drops the invalidated sentinels even then.
            PurgeTranscripts also
            removes readalong/words.json and narration.epub (Phase 3d-1), keeping readalong/map.json (CFIs and
            times only, so a write a park held up still finishes), align_report.json and
            request.json.
  qa/       M4: the mechanical transcript-QA degeneration sweep, a faithful Go port
            of the historical Python detectors (qa_sweep/cross_segment/
            within_segment/multi_loop/tail_rate scans - thresholds and per-detector
            chapter-0 asymmetries are CONTRACT, golden-tested against 2 real books).
            Reads transcripts-json/ (+ transcripts-repaired/ for multi-loop); writes
            qa_report.json (stable enum contract for the M5 adjudicator/UI) +
            qa_report.md (byte-compatible with the Python report). LoopSpans locates
            separate runs in a chapter for the read-along heal. CountReadalongRepair
            counts an original's and its re-run's text words covered by 6-grams,
            duplicate segments or a timed fast tail. Each word counts once, even where
            findings overlap; a field with no letter or digit ("♪", "...") is not a
            word. It leans against the re-run: the original's looped 6-grams are filler
            in it at any count, and each fast-tail entry its text doesn't match covers
            one more of its last words. CrammedLoop is a within-segment loop's words
            (withinSegmentLoops' threshold) past what the segment's length could hold
            at the fast tail's rate; OneRepeat, a chapter whose only finding is one
            repeated line shorter than a 6-gram, its copies short of a 6-gram loop;
            Rereads, a re-run with half of the original's distinct three-word runs
            (both sides outside their findings).
            Report.Clean() drives the QAClean branch; the retranscribe queue = wph
            outliers + mid-chapter loops. Loud errors on manifest/transcript divergence,
            wrong-schema files, and an empty transcript set.
            Phase 3c-1: MechanicalPlan(rep) is a read-along book's loop repair with no
            agent: every chapter in the retranscribe queue or with a repeated run, a
            multi-loop or a tail-rate hit is re-transcribed whole (never a tail or mid
            clip: their spliced text has no word timings), every other allowed chapter
            accepted; nil for a clean report.
  spelling/ M4: the corrections/spelling ENGINES ported from apply_corrections/
            check_corrections/generate_spellings/check_first_use.py. Engine-vs-data
            split: per-book data is corrections.json + spellings.json in the work
            dir (M5 agents generate them). Rules apply in array order via regexp2
            (RE2 lacks the lookbehinds the historical rules need; $1 replacement
            syntax, validated gate-compatible at load); Occurrences is a lookaround
            boundary scan, never \b (the d'Daston apostrophe pitfall). Check's four
            gates guard the historical forgeries (Owalyn gate 3, phantom nobles
            gate 4, the Book-2 cascade gate 1); GenerateSheets emits the
            CHUNK_ENDS-gated spoiler-safe sheets. Attestation sources are purely
            data (reference_files) - nothing implicit. Wired into the pipeline in M5:
            the spelling_research agent generates corrections.json/spellings.json and
            the correcting stage runs Apply/Check/GenerateSheets over them.
            Post-M8 spelling-cost round: ExtractCandidates (candidates.go) distills
            the transcript into spelling_candidates.json - a deterministic, capped
            (never silently: Truncated + a stage note) shortlist of likely proper
            nouns (multi-word capitalized phrases, non-initial capitalized singles,
            non-dictionary capitalized singles at count>=3, lowercase variants, rare
            non-dictionary lowercase; Unicode-aware tokens incl. d'Aston internal
            capitals) with counts/chapters/up-to-2 snippets - which the stage stages
            to the agent INSTEAD of the ~600KB transcripts-text/ (the agent may only
            write rules targeting listed forms). commonwords.go is a generated
            (scripts/gen_commonwords.py) license-safe common-word list feeding the
            non-dictionary heuristics. DeadRules (deadrules.go) is the validator-side
            dead-rule scan: a rule whose pattern matches nothing in the ORIGINAL
            (pre-Apply, repaired-preferred) layer is rejected with the pattern named
            - Check's four gates miss that shape whenever the RHS is attested
            elsewhere, and it is deliberately NOT a fifth Check gate (Check is a
            contract-frozen golden-tested port).
            reference.go is the OUTSIDE-EVIDENCE pre-pass (BuildReferenceMatches ->
            spelling_reference_matches.json): it edit-distance-matches each candidate
            against reference vocabularies and reports transcript forms no reference
            spells that way. It exists because the agent's only native signal is
            intra-transcript disagreement, which a CONSISTENTLY misheard name never
            produces - "Torrin" 369 times and "Toren" never reads as settled, so a
            whole Wandering Inn series published Torrin/Floss/Terriarch/Goddard.
            ReferenceSource.Authority is the load-bearing part: VERIFIED (the meta
            series glossary, the publisher's marker titles) comes from outside the
            recording and may contradict it; CARRYOVER (the predecessor's ledger)
            may not. Only a verified source marks a form "known" (and a known form
            is never proposed against) - letting carryover settle a form would make
            a propagated error immunise itself, which is exactly how one mistake
            travels down a series. Bounds (maxMatchDistance 2, also <= len/3, first
            letter must match) are calibrated against the six real misspellings;
            NamesFromTitles mines marker titles ("Chapter 9: Toren") and yields
            nothing for the bare-number tables real volumes often ship.
  agent/    M5: the agent-runner abstraction (Runner{ID,Detect,Run} over a normalized
            Request/Result/Usage) + claude and codex headless-CLI backends (prompt on
            STDIN never argv, --output-format json / codex --json JSONL, usage capture,
            typed RateLimitError/NotAvailableError), Select (auto|claude|codex, explicit
            path knobs, loud on an unresolvable explicit path), ModelFor per-stage
            routing, RunWithRetry (invalid-output <= 2 PATCH-style retries: the staged
            cwd + out/ persist across attempts, so the retry prompt carries the
            validator error and instructs the agent to fix/delete the offending
            entries in its prior out/ files, never regenerate from scratch;
            rate-limit backoff), staging.go (per-attempt staged dir under
            _runs/, 0444 copied inputs + out/, Harvest with traversal + size-cap guards),
            and go:embed prompts/ (one template per stage + a vendored authoring.md from
            audiosilo-meta). The child env injects an API key from secrets that NEVER
            appears in argv/logs/errors (tested). Reliability round: RunWithBackoff also
            retries a transient NotAvailableError (15s, 60s - the claude CLI auto-update
            briefly breaks exec.LookPath, which stranded a real book mid-fact_pass);
            RateLimitError carries a best-effort ResetAt via ParseResetTime (the
            |<epoch> suffix within (now, now+48h], or "resets at H[:MM] am/pm" as the
            next host-local occurrence). Post-M9 round: isRateLimit no longer
            treats a bare "429" as a rate limit - RFC3339 fractional seconds and
            usage counters contain those digits (".294295Z",
            "output_tokens":429), so a timestamped stderr line misclassified a
            validation failure; the status code now requires nearby protocol/error
            context, wide enough for the JSON and status_code=429 shapes the old
            substring caught. runCLI bounds Cmd.Wait with a 5s WaitDelay
            (cliPipeWaitDelay) so a detached CLI helper holding the inherited
            stdout/stderr pipe cannot hang a finished stage; ErrWaitDelay after a
            successful exit is treated as success. Retries wait with timeutil.SleepCtx.
            Phase 1a split each backend's Run into the CLI run and its
            interpretation, so a run in the agent container is classified by the same
            code: CLIOutcome {Stdout, Stderr, ExitErr, TimedOut, Timeout, LastMessage}
            is what a run left behind wherever it ran (outcomeOf maps runCLI's return:
            its timeout error is TimedOut, anything else ExitErr), and
            ClaudeResult/CodexResult(model, outcome) parse it, classify a rate limit
            first, and keep the reported usage on the Result even beside an error
            (spend is captured on a failed run too); Run returns ctx.Err() for a
            parent cancel. ClaudeArgs(req) and CodexArgs(req, lastMsgFile, sandbox)
            are exported so agentrun builds the very same argv (CodexSandboxDefault
            keeps read-only/workspace-write; CodexSandboxOff, danger-full-access, is
            the container's, where codex's sandbox can't start under Docker's
            seccomp and the container is the boundary). A REFUSED CREDENTIAL
            (authFailureSignatures: "failed to authenticate", "oauth access token is
            invalid", invalid_api_key, invalid x-api-key, "api_error_status":401, "401
            unauthorized") is a *NotAvailableError with CredentialRefused set, looked
            for ONLY in a run that failed (a clean run may quote a 401 from a web
            source or the book); RunWithBackoff returns it at once (the same
            credential is refused again) and the pipeline parks
            agent_credential_refused. codex's turn.failed error is an OBJECT
            {"message": ...} (the SDK's ThreadError), a bare string read too
            (codexEvent.errorText); a top-level {"type":"error"} event's message
            stands in when the turn.failed carries none, but is never a failure on
            its own (codex sends them for reconnects it gets past).
            Availability.RetryAfter marks an unavailable runner that comes back by
            itself (the agent container restarting): the preflight park then gets a
            retry_at instead of waiting for a human.
            Phase 1c: prompts/description.md is the description step's prompt (the
            AUTHORING.md `description` contract restated: setup only, grounded only
            in opening.md, own words, neutral voice, 200-1500 characters, hyphens,
            out/description.json as exactly {"text": ...}); a prompts test renders
            both source branches and holds the output shape.
            bridge#84 (OpenAI-compatible endpoints, part 1): IDOpenAICompatible
            ("openai-compatible") is codex run against an endpoint the request
            names (Request.Endpoint {BaseURL, KeyEnv}); only the agent container
            runs it and Select never picks it, auto included. CodexArgs adds
            endpointArgs for it: `-c model_provider="audiosilo_endpoint"` and
            model_providers.audiosilo_endpoint.{name, base_url, wire_api="responses",
            env_key} (env_key only with a key, naming EndpointKeyEnv: codex fails a
            run whose env_key variable is unset), then web_search="disabled" whatever
            req.Web (web search is a tool OpenAI hosts). The pinned codex (0.162.1,
            checked live) REFUSES wire_api "chat" ("no longer supported"), so the
            wire API is not a setting: an endpoint must offer the Responses API.
            Values go through tomlString (codex parses a -c value as TOML). ModelFor
            takes a third map, the endpoint's (every stage named: an endpoint has no
            default model); efforts pass nil for it.
  benchmark/ private, provider-neutral post-ASR evaluation: allow-listed corpus
            preparation with input digests; fresh per-run work trees and databases;
            stage-specific model/effort routes; the real fact/synthesis/audit/fix
            pipeline; independent holdout audits; hard-gated aggregate/Pareto reports;
            accepted-reference judge calibration; and read-only historical telemetry
            over a caller-supplied DB snapshot.
            Transcript corpora and generated results must remain outside the repo.
  repair/   M5: the mechanical tail-clip + adoption machinery (ports the historical
            tail_clip_check/adjudicate_tails/build_repairs): ClipAndSplice (locate the
            tail loop, cut+re-transcribe the window prompt-free, health-check, rotation-
            adjudicate FABRICATED/BENIGN/CLIP-REDEGENERATED, splice into
            transcripts-repaired/ + repairs.log/tail_verdicts.json) and AdoptFresh
            (never-blindly-adopt full-chapter plausibility). AdoptFreshReadalong is goal
            readalong's rule (Phase 3c-1). It rejects a crammed fresh run, a collapse
            from a narration-rate original, or increased filler (a fast tail is filler
            like a loop, on either side; the one exception is a single short repeated line
            in a re-run at narration rate without it that rereads the original's text,
            over an original under that rate: recoversCollapse, which needs a known
            duration). The fresh transcript must
            keep at least as many words outside the findings as the original
            (ReadalongStats, both measured by qa.CountReadalongRepair). Duplicate copies
            and timed tail words are discounted when judging whether either was sparse,
            and so is a crammed loop (an original's only when the re-run rereads the rest
            of its text); a loop with time to be read in is not (narration may be under it). An
            unknown duration is measured by the last end time in either transcript;
            without one the counts decide.
            The full-chapter and clip machinery use an injected
            ClipCutter (ffmpeg) + a Transcribe func so it stays unit-testable. The
            re-transcription (full-chapter AND clip) runs NoContext (asr.Job.NoContext)
            so a context-conditioned repetition collapse cannot replay identically.
            ClipSpliceRequest.StartOverrideSec accepts an agent-supplied window start
            (0 = derive as before, byte-identical). Clip windows are CHAPTER-RELATIVE
            seconds and bounded by qa.ClipStartInRange (the shared floor predicate,
            qa.ClipStartFloorSec): the plan validator rejects an out-of-range value at
            authoring time with retry feedback, the retranscribe dispatch skips it as
            clips_unlocatable BEFORE any cut or destructive prep (with an
            action-appropriate "out of range" note), and the repair layer is defense in
            depth - the located path IGNORES an out-of-range override (keeps the derived
            start), the directed and MID paths no-op. This closed the live incident where
            an absolute source-file timestamp cut a negative-length clip and hard-failed
            the book forever. The cut clip file is keyed on chapter+effective
            window start+decode start+chapter end (tailClipPath), so a relocated window or
            another end forces a fresh cut. A window whose clip_start and end already carry
            a CLIP-REDEGENERATED verdict (each within ~1s, the end clip_start+clip_secs)
            UNDER THE SAME decode params is SKIPPED without cutting/re-transcribing
            (SkippedKnownFailed), so a re-queued identical tail_clip is free instead of
            minutes of ASR - the verdict records a DecodeTag, so a legacy verdict written
            under different (context-conditioned) params never blocks the chapter's one
            fresh NoContext attempt. MID-CHAPTER interior repair (ClipAndSpliceWindow, for
            an interior loop with real narration resuming AFTER it): the agent supplies a
            bounded [clip_start_sec, clip_end_sec] window (EndOverrideSec), which
            snapWindow snaps OUTWARD to segment edges (no straddling content lost), the
            stage cuts+re-transcribes prompt-free/NoContext, ClipHealthy gates it (no
            rotation-adjudication - there is no closing line), and SpliceWindow splices the
            fresh window BETWEEN the intact head (before start) and tail (after end).
            TailVerdict.ClipEnd (>0) records the window as a MID-REPAIRED (or mid
            CLIP-REDEGENERATED) verdict; the mid clip file is m%03d-<start>-<end>.flac
            (both bounds in deciseconds, dot-free, distinct from the tail t-prefix). The
            known-failed skip and the residual auto-accept both key on ClipEnd (a mid
            verdict never blocks a tail re-attempt, and vice versa). LIMITATION (known,
            deferred): the repair model is ONE clip per chapter - a single repaired
            overlay + one verdict per chapter (MergeTailVerdict upserts by chapter) + a
            chapter-level resume guard (tailClipAlreadyDone). So a chapter needing TWO
            windows (two separate loops, or a mis-covered mid window that must be widened)
            cannot compose: a second clip re-splices from the ORIGINAL transcript (losing
            the first) or is skipped as already-done. Mitigated by prompting the agent to
            bound mid windows GENEROUSLY (a mid_clip cannot be refined) and to use
            retranscribe for a multi-loop chapter; the endSec is clamped to the chapter
            duration. A proper fix (per-window verdicts + splice composition) is a
            follow-up. The reliability round added the DIRECTED (run-less) tail path:
            when LocateTailRun finds no loop (a SHORT tail repeat - a 3x phrase is below
            the 6-gram locator's reach) but the plan supplied clip_start_sec,
            clipAndSpliceDirected cuts [override, chend+2] anyway, health-check-gated
            like the MID path (no rotation-adjudication), writing a TAIL-REPAIRED
            verdict (ClipEnd 0, so auto-accept/known-failed behave like a located tail);
            a degenerate override past chend-1 is the Unlocatable no-op, never an error.
            ClipResult.Unlocatable() reports a no-op: the true tail no-op (no loop AND no
            override), a MID window whose start is out of range for the chapter, or a
            dispatch-level out-of-range rejection - all bucketed as clips_unlocatable +
            a note (naming the missing window, or the out-of-range value and the
            chapter-relative rule) so the adjudicator can correct the plan next round.
  pipeline/ composite scheduler.Executor: routes inspecting -> audio.Inspect,
            splitting -> audio.Split, asr -> the per-chapter internal/asr loop
            (resumable: skip complete raws, delete+retry malformed, freeze each raw
            0444, write asr.json provenance, account scratch; after a chapter done in
            this run, with one left and shorter work waiting for the lane, it returns
            scheduler.ErrYield and goes on later as any resume does; each chapter decode is
            bounded by asrChapterDecodeBound = max(10min, 3x audio duration, or 10x
            on this machine's own CPU, where an N305 takes 2.8x) - a
            whisper repetition-collapse decode that blows past it is killed and retried
            ONCE with NoContext, and a second timeout parks asr_decode_timeout rather
            than running for hours; withDecodeBound asks the bound as the attempt runs
            (every 30 s): one whose segment moved (its worker went, or one connected)
            has the new route's bound from the move, and ends at the latest at the
            longest bound it had, from its start;
            the ASR/retranscribe heartbeat ticker advances BOTH heartbeat_at AND
            progress_at, since those stages have no mid-chapter output, so a
            live-but-slow decode trips neither the supervisor's stale-heartbeat nor
            its no_progress detector), sanitizing ->
            internal/transcript normalization, qa_sweep -> the internal/qa sweep
            (writes both reports, branches on Report.Clean()). M5 made EVERY remaining
            stage real: markers_normalizing/qa_adjudicating/spelling_research/fact_pass/
            synthesizing/auditing/fixing are AGENT stages (staged dir + rendered prompt
            + validated outputs via the shared runAgent driver, usage recorded onto the
            open stage_run after every invocation), while retranscribing/correcting/
            validating are MECHANICAL (ASR+repair / spelling engine / canonicalize+ngram).
            validating skips the n-gram scan only for a sidecar NGram would refuse
            (ngramGate).
            M7 made contributing real (contrib_stage.go: slug reconcile -> skip-if-
            covered -> submit per contribution.mode, resume-idempotent via the
            contributions rows; export.go composes the download zip + core-proposal
            JSON injected into api) - EVERY stage is now real. Sidecars go to
            Config.ContribCommunityRepo (issue mode) or stay in the work dir (local
            mode: the generate job publishes them beside the book; only an explicit
            Config.ExportRoot, never set by the Bridge, also copies them to
            <export>/<slug>/<kind>.json, the zip layout). A title-derived placeholder
            names a local sidecar's work, but its sources cite only a recorded or
            resolved work id (or a local ASIN/ISBN), never the placeholder (with
            none, the bare community source: the schemas need one, and the done
            pass re-composes the description with it), and no coverage is asked
            for it. resolveWorkSlug adopts a 301 survivor
            (contrib.AdoptLiveWork) and parks core_pending with contrib.ReleaseWaitMsg
            while a merged core row's work is unreleased (issue mode only: a local
            book files nothing and keeps the merged slug); a duplicate-answered core
            row parks core_needed with CoreDuplicateMsg. The stage reads the book's
            mode again after its description and once more before it files (then
            only a turn to local counts).
            spelling_research additionally assembles OUTSIDE spelling evidence before
            it stages anything: referenceSources() ranks the metaops series glossary
            and the publisher's marker titles as VERIFIED against the predecessor's
            ledger as CARRYOVER, and BuildReferenceMatches turns that into the staged
            spelling_reference_matches.json. The metaops dependency is reached through
            the OPTIONAL MetaGlossary interface (type-asserted off the existing
            e.meta), so a nil/!ok client simply runs the stage exactly as before -
            the glossary is evidence, never a precondition.
            markers_normalizing's manifest contract has a COVERAGE half alongside the
            numbering one: validateMarkersManifest checks the corrected map against the
            RAW marker table from probe.json (never the draft - the draft is exactly what
            may have dropped a marker) and rejects any unmapped span the verdict did not
            DECLARE in its `excluded` list (title/start/end/reason, surfaced as a stage
            note). Nine books had interludes dropped by an agent that was consulted and
            answered confidently, because numbering was all it was checked against.
            Declaration rather than prohibition is deliberate: an omnibus file carrying a
            preview or the whole NEXT book genuinely must leave audio out, so the rule is
            that a drop must be stated, not that it is forbidden. markers.md correspondingly
            tells the agent that an unnumbered narrative section (Interlude/Side Story/
            Intermission/Prologue/Epilogue/"Chapter 10a") IS a chapter, that including it
            shifts nothing (positions come from the narration later), and to INCLUDE when
            in doubt. The load-bearing
            invariants live in
            the staging (synthesizing/auditing dirs hold NO transcripts, independent
            fact_pass chunk and QA partition dirs hold only their own chapter range and spoiler-bounded
            spelling sheet, and a separate notes-only assembly writes the compact final
            knowledge sheet). LOGICAL CHAPTER UNIVERSE (edgechapters.go): the manifest
            counts every audio FILE as a chapter, but an Audible "This is Audible"
            intro or publisher-credits outro file is not a story chapter - counting
            them deadlocked the audit loop on two real books (the auditor demanded
            recaps through phantom chapters the fixing stage could never satisfy,
            burning $200+). classifyBookEdges (content-driven, any manifest style)
            probes the first/last 8 chapters' transcript word counts (< 120 words AND
            < 180s duration at the edges only; probe-saturation and all-small books
            degrade to no exclusions) and derives the LOGICAL story-chapter count +
            stage notes. It reads each chapter's OPENING for EVERY chapter, not just the
            edges (256 bytes, unlike the whole-transcript word count) - the numbering
            below is only as good as its coverage, and reading openings at the edges
            alone left a long book's interior with no evidence, so any unnumbered
            section in the middle had to be guessed around.
            Synthesis/audit/audit-verify/fix prompts and the mechanical
            validateSidecars position cap use the logical count (sidecarStageInputs
            deliberately does not expose the raw manifest); the fact-pass CHUNK keeps
            file-numbered `## Chapter N` headings (matching staged transcripts + the
            chunk validator - never renumber), and the ASSEMBLE step is the ONE
            file->spoken renumbering boundary (its note renders the concrete offset
            mapping). The offset is DERIVED FROM THE NARRATION, never from counting
            files: deriveNarratedNumbering reads the chapter number each probed file
            ANNOUNCES (audio.SpokenChapterNumber - digits, spelled-out, optional
            "Chapter" prefix; the whole candidate must parse as one number, so prose
            opening "One more time" is rejected) and takes the offset from a run of
            >= minAnnouncementRun (3) CONSECUTIVE files announcing CONSECUTIVE numbers.
            Both conditions matter: one stray parse cannot shift a book, and files
            repeating the same number (a stuck transcript) are not a numbering. That run
            is the ANCHOR - the only announcements trusted outright; the derivation then
            extends outward, believing a further announcement only while it stays
            monotone, so a stray parse outside the run is discarded rather than allowed to
            renumber the book. Files
            before the first numbered chapter are FrontMatter (the meta schema's
            position 0 - an unnumbered Prologue is NOT chapter 1) and files past the
            last numbered one are EndMatter (an Epilogue/bloopers reel: outside the
            numbered range, its material belongs in the whole-book summaries, never a
            chapter-gated entry). With no agreeing run the classifier keeps the old
            positional behaviour byte-identically.
            The result is a PER-FILE map (edgeClassification.Positions, read via
            PositionOf), not one offset, because a single offset cannot describe a book
            with unnumbered material in the MIDDLE - an Interlude between chapters 9 and
            10, or a chapter split across "10a"/"10b". Such a file takes the number of the
            chapter it PRECEDES: rounding UP is the direction that cannot leak, since
            finishing chapter 10 implies having heard the interlude before it while
            finishing 9 does not. Three cases must not be confused when filling the gaps:
            a file that was read and announces nothing is unnumbered narrative (round up);
            one that announced a number which was NOT believed is still a numbered chapter
            (keep the shift); and one with no transcript at all is too (silence is not
            evidence). Folding the last two in with the first collapsed a 59-chapter book
            onto chapter 55. ConstantOffset() reports whether the map is a single shift,
            so composeAssembleNote keeps its byte-identical "subtract N" sentence for the
            common case and renders an explicit file->chapter run table only when it is
            not - inventing a formula for a book that has none is the original error. This was a real incident: a 64-file
            book (Audible intro, unnumbered Prologue, chapters 1-59, Epilogue,
            bloopers, credits) counted as 62 logical chapters at offset 1, so EVERY
            reveal and recap gate sat a chapter early and the position cap allowed
            gates past the end of the book; the auditor correctly rejected them as
            disclosing later material and the audit/fix loop burned round after round
            chasing one clause at a time. Note the numbering is baked into
            knowledge-final.md, so a book affected by this must be re-run from
            fact_pass - retrying the fix loop only chases symptoms. Exclusions and the
            derived mapping always surface as a stage note. Fact chunks and QA
            chapter partitions run concurrently
            behind the same executor-wide invocation semaphore. New capacity uses
            queue_concurrency * max_agents_per_book; legacy concurrency remains a
            non-multiplied global cap. Spelling reference_files are restricted to the
            daemon-staged carryover. Constructed in app/engine.go with the
            toolfetch-resolved paths, the asr.Select-chosen backend, and the agent
            container's runner (agentbox, never a local CLI: decision 15), with
            Config.AgentRedetect replacing agent.Select as the re-detection (Phase 1b's
            workers.Router always reports itself available, so ASR never re-detects). The sanitizing stage
            deliberately RE-DERIVES all chapters every run (cheap, idempotent, raw is the
            source of truth) rather than tracking per-chapter freshness. Missing tools or
            an unavailable agent backend PARK a book needs_attention (a human-fixable
            precondition Retry re-admits) instead of hard-failing. The qa_adjudicating ->
            retranscribing -> qa_sweep loop has three convergence guards beyond the
            maxQARounds (5) round cap: (1) a progress-based STALL park - the retranscribing
            stage INCREMENTS a retranscribe_stalled counter marker whenever a repair round
            splices AND adopts nothing (no real progress) and removes it on any progress;
            qaAdjudicate parks ParkQANoConverge (naming the stuck chapters) only at count
            >= 2 - a count of 1 grants the agent exactly ONE resolution round, because a
            no-progress round produces precisely the feedback (clips_unlocatable notes,
            known-failed skips, kept retranscribes) its terminal accept-or-direct decision
            needs (live-verified: the one-round park fired before the adjudicator could
            ever use the unlocatable feedback). The adjudicator's staged transcripts cover
            qa.AllowedChapters (every disposable chapter), not just the required
            FlaggedChapters - a textless tail-rate-only chapter made the agent queue
            conservative clips it could not verify. This REPLACED an earlier report+ledger sha256 fingerprint, which
            thrashed on the exact incident it was meant to catch: a re-degenerating tail
            clip rewrites tail_verdicts.json every round (each CLIP-REDEGENERATED verdict
            relocates its clip_start), so the fingerprint changed every round, the fixed
            point never fired, and the book burned its whole round budget (~$1.5/round). The
            marker is DELETED on ANY qa_adjudicating park (the stall park and the round-cap
            park), on a round that only accepts (it ends the loop), and on the done==0 reset
            (a Retry/purge-rewind must not inherit a stale
            marker), so a Retry always gets exactly ONE fresh agent round before it can
            re-park. A mid_clip splice increments spliced (it reuses the tail buckets), so
            an interior repair counts as progress too, as does a clip that came back
            incomplete (the next round accepts it with no agent); (2) a WIDENED residual auto-accept -
            tailOnlyChapters (via spanCovered) accepts a repaired chapter whose
            cross-segment / multi-loop hits are residuals the recorded splice window covers:
            the window is [clip_start, clip_end] for a MID splice (both bounds constrain the
            span within +/-15s) or [clip_start, +Inf] for a TAIL splice (only the start,
            with a position>=95% fallback when the hit has no usable time). An UNTIMED
            cross-segment hit (no first_sec, written as pos -1) is the characteristic shape
            of a tail loop re-reported off the untouched transcripts-json/ layer, so that
            positional fallback can never fire for it; crossHitTailCovered therefore falls
            back to a phraseResolver (repairedPhraseResolver, injected so the rule stays
            unit-testable) asking the decisive question the window arithmetic cannot: is the
            looped phrase still in transcripts-repaired/? Gone = the splice resolved it;
            still present = the repair under-covered and the chapter stays with the agent.
            Without this EVERY untimed residual went to the agent, and adjudicate.md tells
            the agent NOT to disposition a chapter a prior tail_clip round already repaired -
            so it omitted one ("intentionally omitted" in its notes), the plan validator
            rejected the plan for a missing required entry, and the stage failed identically
            on every retry until the book parked agent_validation_exhausted. adjudicate.md
            now also states that the auto-accepted list is EXHAUSTIVE - any other flagged
            chapter the agent believes is already repaired still needs an explicit accept,
            because an omission is not a disposition. A MID-CHAPTER
            multi-loop is covered ONLY by a recorded MID window (never a tail window); a mid
            window with an untimed hit is conservatively NOT covered; (3) plan
            clip_start_sec/clip_end_sec (per tail_clip/mid_clip entry) feeds the repair
            known-failed skip above, and (*qa.Plan).Validate(rep, durations) bounds every
            clip window against its chapter's manifest duration (chapter-relative
            seconds; an at-or-past-duration value is rejected with retry feedback naming
            the chapter, value, and duration - adjudicate.md states the timebase). wph outliers, within-segment hits, non-end-fade runs, a
            MID-CHAPTER multi-loop NOT covered by a mid window, and spans that straddle
            mid-chapter into the tail still always disqualify a chapter from residual-only.
            The repair re-transcription is decode-tagged
            (retranscribe/decode_params marker): a stale pre-NoContext fresh raw is discarded
            so the chapter is re-transcribed under the current params rather than reused, and
            a free known-failed skip is excluded from the stage's rate sample. The
            reliability round added (4) a DURABLE accepted-chapters ledger
            (qa_accepted.json): every accept (agent's and auto-accept's) persists and is
            mechanically re-accepted in later rounds without re-invoking the agent - most
            detectors read the stale unrepaired layer, so repaired chapters re-flag
            forever and were being re-verified at full agent cost every round. The ledger
            is deliberately NOT cleared by the done==0 reset or Retry (repairs only touch
            planned non-accept chapters, so accepted decisions stay valid). The AUDIT
            loop likewise now terminates by ACCEPTING: audit_rounds.json records each
            round's {blocker,fix,nit}; when a non-passing round is CONVERGING (blocker 0,
            validation clean, round >= 2, 0 < fix <= auditAcceptMaxFix(2), actionable
            findings not growing (so BLOCKER -> FIX is progress), fix budget left) the
            stage writes audit_accepted.json (the residual
            findings), routes to ONE final fixing round, and the re-entry runs a focused
            semantic verifier over those exact accepted findings when validation is clean -
            so a mechanically valid but unapplied FIX cannot ship and a
            90-chapter book (where a fresh adversarial pass finds ~1 new small defect
            forever - a sampling process that never reaches zero) finishes instead of
            parking fix_loop_exhausted with round-N's findings still live. Blockers or a
            growing fix count still park, with the fix-count trajectory in the park
            message (StageResult.ParkMessage). Both audit.json writers (audit.md AND
            audit_verify.md) feed the same DisallowUnknownFields reader, so EACH must
            state the exact two-field (`pass`/`findings`) shape and name the `nit` key
            agents reach for - a prompts drift-guard test (auditJSONPrompts) pins that.
            audit_verify.md had drifted to "the normal audit shape" while inviting NIT
            reporting, so a PASSING verify emitted {"pass":true,"nit":0,"findings":[]}
            and the reader rejected it on every retry: a finished book parked
            agent_validation_exhausted one cosmetic key from done. A nit is a findings
            entry with severity NIT, never a top-level key.
            contrib appends an acceptance note to the
            contribution rows (process metadata only - the public issue/PR payload is
            unchanged). runAgent also enforces agent.book_budget_usd (default 75) as a
            preflight: summed stage_runs cost (superseded rows included, so Retry can't
            duck it) >= budget parks ParkBudgetExceeded before spending more.
            Post-M9 round: the split stage retries a transient
            audio.IsTransientSourceErr in-place (3 attempts, resumable - completed
            chapter FLACs are skipped; timeutil.SleepCtx backoff) instead of failing
            the book, and runs under the shared stage heartbeat
            (runWithStageHeartbeat, the generalization transcribeWithHeartbeat now
            wraps) so the supervisor cannot kill a slow single-chapter ffmpeg
            conversion between progress reports; the split RateSample starts at the
            first progress report (audio.Split emits it after staging) and
            subtracts the backoff slept, keeping the staging copy and retry sleeps
            out of the learned EWMA. validateMarkersManifest's coverage check
            accepts adjacent per-marker exclusion declarations whose gap-free union
            covers one coalesced unmapped span (exclusionsCover, same 1s tolerance,
            never bridging a real undeclared gap) - UnmappedSpans coalesces
            adjacent markers while the verdict schema asks for per-marker
            declarations, so requiring one coarse declaration rejected the more
            precise correct verdict.
            Phase 1a: the contribution mode is PER BOOK (contribModeFor: books.contrib_mode,
            which a sidecars.generate job always sets from its contribute param, else
            the configured contribution.mode); the contributing stage reads it again
            after its description step (a job whose share the server turned off may
            have turned the book local meanwhile, server#218: the store turns a
            share_off job's books local, whether or not a run of it is up), again
            before it files, and before each dimension's gist and issue (askedLocal:
            errTurnedLocal keeps the rest local; sidecars.contribute's Share passes
            none and files a local book's sidecars). A book still in issue mode also
            needs the server's word (Config.ShareOff, generate.Handler.ShareOff,
            asked through jobs.Runner.ShareOff): after the description step only
            what is known here (ask false: a share job that can't be asked at all,
            with no run here, the Bridge unpaired or refused, or its reports
            failing, parks before the work's lookups, so the park's minute retry
            doesn't redo them), then asked now before it files and before each
            gist and issue (an issue asks again after its gist's lookup or POST,
            fileIssue): a job hears share_off only in an answer to a report, which
            can be a keepalive away, so an admin's turn-off just before filing was
            missed (v2.7.0 verify). A server that couldn't be asked, or a mode that
            couldn't be read, parks the book share_unconfirmed (its own code: the
            server doesn't word it as a missing GitHub sign-in, nor announce a
            blip; ShareUnconfirmedMsg or ShareUnreadMsg, retry_at
            ShareUnconfirmedRetry) and nothing is filed. So does a work lookup the
            community database doesn't answer while a share is owed (issue mode;
            BR-LINK-RULE, ShareLookupMsg): verifying the book's work past the meta
            client's 15 s timeout or with the service down failed the book, and an
            identifier lookup with no answer (CoverageFor's Available false while
            MetaCoverage.Enabled) parked core_needed and wrote a proposal; no
            answer is no miss. A permanent refusal (metaops.ErrRefused: a 400, 403
            or 410, CoverageForWork's cause or Coverage.Refused) is an answer
            asking again won't change: it fails the book rather than park it to
            ask every minute for good, and writes no proposal either. Local mode
            keeps its placeholder. Config.ShareOff answers
            why a book stays local ("" while it shares): contributions_off, or
            no_share_job for an issue-mode book no open generate-and-share job
            follows (fail closed: a fault left it running alone, so nothing can
            say its share still stands). A book that turns local on that answer
            is kept so in the store with why (store.DB.KeepBookLocal,
            books.share_skipped), so its job's result says why, even when only
            this run's Reporter had heard share_off; a write that fails still
            files nothing now. runAgent's budget preflight gained the
            MONTHLY half (checkMonthlyBudget, Config.MonthlyBudgetUSD): this calendar
            month's (UTC, MonthBounds) spend across every book, superseded runs and
            deleted books' runs included (store.SumBudgetCostSince), at or over the cap
            parks budget_exceeded WITH a retry_at of the 1st of the next month; the
            per-book park still carries none. MonthBounds is the one month the
            estimates and the page count too. A preflight-unavailable runner whose
            Availability carries RetryAfter (the agent container) parks
            agent_unavailable with that retry_at and the runner's own Detail as the
            reason (agentUnavailableReason; ensureAgent keeps the freshest Detail);
            one without still parks for a human. A run's CredentialRefused
            NotAvailableError parks agent_credential_refused with a retry_at 30 min
            out (credentialRefusedReadmitDelay: each look costs one refused call, no
            tokens). SetAgentConcurrency(n) resizes the global invocation cap and the
            per-book fan-out while the executor runs (agentWorkers is atomic,
            agentSlots a resizable slotPool: runs past a lower cap finish, new ones
            wait), so the engine follows the container's slots. FinalSidecarsPaths(workDir)
            names the validated characters.json/recaps.json generate copies into the
            library (SidecarsView reads the same two). ManifestChangedMsg now says to
            cancel the job and generate again.
            Phase 1c, the DESCRIPTION STEP (describe_stage.go): Executor.Describe(ctx,
            bookID, noWait) writes a finished book's own-words description.
            It is NOT an engine stage (the state machine, scheduler and supervisor
            never run it): the Bridge's sidecars.generate (at its finish) and
            sidecars.describe call it, under the scheduler's Hold on the book, and
            the contributing stage calls it first (describeAtContributing, at the
            stage's start, outside its rate sample, under its heartbeat, no hold:
            the book is the scheduler's in-flight book), while the source text is
            still there: an ebook's text goes as the book reaches done, before the
            job's pass can ask, so a description first written then is checked
            against nothing (a 13-word run copied from the epub was accepted). Best
            effort: only for a book an open sidecars.generate job follows
            (store.GenerateBookFollowed), only when the book has no describing run
            yet (ok or failed: a contributing park runs the stage again and again,
            and never pays again), noWait, any error logged and never the stage's.
            The job's pass then reuses it (below), keeping its checked_against. The
            SPOILER BOUND is the staging: the agent's dir holds ONLY opening.md (and
            out/), built mechanically from the fact pass's chunks (chunk_plan.json,
            named by factsChunkName) covering the chosen files: the `## Chapter N` sections (file numbering kept,
            never renumbered, a "Chapter 0" too) of the files whose LOGICAL position
            (classifyBookEdges -> PositionOf) is 0 (front matter) or among the
            book's first K story positions, K = max(2, ceil(n/4)) capped at n-1
            (never the last chapter: a book of two gets its first, a book of one no
            description, ErrOneChapter), n the count of distinct story positions the
            files hold capped at the logical count (never LogicalCount alone: narrated numbering takes it from the
            highest announcement believed, so a misheard "Forty." or a year, or a
            sequel numbering on from 45, would widen or empty the window);
            excluded edge files (an Audible intro, credits) and end matter never. No transcript, no knowledge-final.md (it
            carries FINAL/ENDING), no later chapter, no publisher text (a test lists
            the staged dir). The classification reads the transcripts, which the
            retention deletes, so each one is kept as chapter_positions.json (keyed
            by manifestFingerprint; an unchanged one isn't rewritten;
            PurgeTranscripts leaves it) and a book whose
            transcripts are gone uses it, else its FILE numbers with the logical count
            from the recaps' last through (a file's number is never below its story
            chapter, so that bound is safe, only less generous); an ebook classifies
            from its manifest alone. The run's characters.json supplies the work and
            sources (a run whose own work/sources can't make a valid description
            fails before any spend); the per-book and monthly budget preflight
            (budgetPreflight, which runAgent runs for every other stage and
            runAgentWith leaves to its caller) runs after the preparation (local
            reads, which keep chapter_positions.json even for a call the budget
            parks) and before the stage run, so a budget-parked retry costs nothing
            and opens no run. The model is config's route for "describing"
            (state.Describing, which agent.claude/agent.openai accept; agent.claude
            defaults it to sonnet). The validator (patch feedback on a retry):
            strict {"text"} decode (decodeSidecarBytes) with a 64 KiB cap; trimmed text 200-1500 runes; no
            control character (nor U+2028/U+2029) but newline (the server refuses
            control characters); no em dash; at most two paragraphs; no second
            person, no sentence ending in "?", no sales words, with word edges by
            Unicode letter and the book's own title and series exempt (a book may
            be "Me Before You" or end in "?") (descriptionProblems); then the composed model.Description
            (license CC-BY-SA-4.0) against meta's description.schema.json
            (sidecarSchemas now compiles it too), then extract.NGram against the
            transcript text layers through ngramScan (ngramCheck's scan without its
            "no layer" refusal): a hit is a retry naming the run; a local fault of
            the check (the disk, a transcript that can't be read) is no agent
            retry: the answer is taken and the run fails with a plain error; no layer at all
            (the retention purged the transcripts; an ebook's text goes as the
            book reaches done, so only a later sidecars.describe meets an ebook
            without it) skips the check and records checked_against "none". Spend: the call opens its own stage_run (DescribeStage
            "describing", numbered store.NextStageAttempt as the scheduler's runs
            are, so each run has its own _runs/describing-aNN) on the book, so
            invocation tracking,
            SumStageRunBudgetCost, the monthly sum and the estimates see it, and
            finishes it ok/failed with {chapters, logical_chapters, basis,
            checked_against, usage}; runAgentWith is runAgent after the preflight with
            the rate-limit backoff given (noWait passes an empty schedule: a rate
            limit parks at once), stageMaxTurns gives it 10. Its parks come back
            as *scheduler.ParkError (the caller decides; a budget park's reason is
            every stage's, budgetExceededMsg). The composed file is kept
            as sidecars/description.json (FinalDescriptionPath, canonical JSON); a
            later call reuses it (re-composed with the current work/sources, nothing
            spent) when a successful describing run recorded how it was made
            (store.LatestOkStageRun), its chapters and checked_against read from
            that run's metrics (the check it was made with, never one run again
            against layers since gone). ErrNoNotes: no characters.json, no manifest, or no notes for the opening.
            Phase 1d, CHAPTER_DETECTING (chapterdetect_stage.go): runs after asr when
            its StageResult says Windowed (the manifest is a windows manifest). It
            loads the window raws onto the whole-book timeline (loadWindowTimeline:
            window start + whisper's times, whisper.cpp sub-word tokens glued into
            words at their lowest probability, a wordless segment as one word for
            the detection only (its synthesized raw stays wordless), nothing timed
            past the window's own audio: a hallucination there would interleave with
            the next window's words), takes each window's silences
            (audio.WindowSilences: the ones split heard and kept beside the FLAC,
            else one bounded silencedetect over it, kept too, so a Retry decodes
            nothing) and runs chapterdetect.Detect. Not confident: parks
            chapters_not_detected (ChaptersNotDetectedPrefix + the reason) with
            nothing moved, so a Retry detects again. Confident: the detection and a
            copy of the windows manifest go to windows/ FIRST, then chapters/ (the
            window FLACs, whose names are the detected chapters' too) is renamed to
            windows/chapters/ and transcripts-raw/ to windows/transcripts-raw/, after
            which the move counts as done and windows/ is the source of truth (a
            re-entry reuses windows/detection.json, never needing the FLACs). Then
            the DETECTED manifest (StyleMarkers, Detected), tl.split ONCE (a segment
            goes to the chapter of its first word, a boundary inside one splits it at
            the word, times chapter-relative) feeding both one raw per chapter
            (transcript.EncodeOpenAI, frozen 0444, a complete one kept and never
            encoded) and the list; asr.json with the new fingerprint (computed once,
            passed on) and empty chapters, SetBookChapters, the chapter FLACs CUT
            FROM THE WINDOW FLACs (audio.CutFromWindows: local, decoded already; the
            source split only for a chapter whose window is gone, a crash after they
            went, with a note), windows/chapters/ removed, and chapters_detected.json
            (DetectedChapters: manifest_sha, source_size (0: it couldn't be looked
            at, never compared), duration_ms, the entries), after the classification
            it was grouped by (positions_detected.json, with the manifest's
            fingerprint). detectedClassification classifies with classifyEdgeChapters
            over the synthesized transcripts in memory through edgeChapters, the
            probe-window rule classifyBookEdges uses too (a chapter whose "chapter"
            heading the detector numbered, chapterdetect.Chapter.Number, opens with
            that number announced: the classifier reads only a bare "Chapter Four.",
            and "Chapter Four, The Storm." would join the next chapter's entry as an
            unnumbered section), and groups the entries by it
            (groupEntries): front matter and an intro join the first story chapter,
            an interior unnumbered section the chapter whose number it takes, credits
            the entry before them, end matter stays its own ("Prologue / Chapter 1",
            bounded by chapterdetect.MaxTitleBytes). Entry k IS logical position k BY
            CONSTRUCTION: rankPositions makes the classification's positions the
            entries' ordinals (where the narration's numbering skips one, a heading
            not heard, the entries would otherwise run a position behind), and
            classifyBookEdges takes the kept classification for a Detected manifest
            (loadDetectedPositions) instead of classifying again from the text layer
            QA leaves (a re-transcribed opening, a loop repaired past the edge rule,
            moved every position off the list). DetectedChaptersPath /
            ReadDetectedChapters / CheckCurrent (manifest fingerprint, the source's
            size and mtime (source_mtime_ns, within sourceModSlack, 2 s, for a
            mount's rounding) at the path the caller says the book is now (a moved
            book; "" the manifest's); fails closed: a stat error is never current
            and is returned, so a caller asks again rather than clearing a run; a
            list with no mtime recorded falls back on inspectedSource's rule;
            writeDetectedChapters records the size and mtime only while the file
            is the one inspect read (inspectedFile: probe.json's size, not modified
            since), so a file replaced mid-transcription
            leaves a list never current for it) /
            DetectedStamp (local stats, so a poller re-reads only a changed list) are
            generate's, as is TranscriptionContinuable (a book stopped at asr can go
            on from what it kept: the windows manifest in place, not moved, asr.json
            naming no other manifest, the file the one inspected, inspectedSource,
            and while splitting's sentinel would pass it on, every window heard and
            a FLAC for each one not transcribed yet), and DetectionRerunnable (a book stopped at chapter_detecting
            can run it again from what it kept: the window layer with the confident
            detection kept for it, or in place with every window's silences to be
            had; every window's raw complete; the file the one inspected: the size
            probe.json states, which must be known, and not modified since probe.json
            was written (sourceClockSlack, 2 minutes, for a library on a clock a
            little ahead), as a tag editor adding markers can keep the size), for its
            continue. The stage
            reports one progress unit, as every book stage (the
            ETA charges a unit its learned per-book time). inspect (its windows'
            silence probes under the stage heartbeat; the marker-format note only for a
            manifest that isn't windows) fails a goal-chapters book whose manifest
            isn't windows with what is true of it (chaptersRefusal:
            ErrHasMarkerChapters / ErrHasFileChapters, or for a file with no chapters
            that can't be windowed ErrPartialMarker, one marker over part of it, /
            ErrUnknownLength, no length to cut by; ChaptersRefusals, sentences the
            console shows as they are; generate reads them from the inspecting run's
            own error, which a supervisor escalation never rewrites). marker_titles.txt only ever holds
            the publisher's titles: ensureMarkerTitles writes a Detected manifest's
            EMPTY (titles heard in this transcript would make a misheard name attest
            itself), so referenceSources, the dry-run corpus and allowedReferenceFile
            never see them, and the manifest staged to the spelling agent goes without
            them (stagedManifest).
            The env-gated corpus test (AUDIOSILO_CHAPTERS_SPIKE_DIR,
            chapterdetect_corpus_test.go) runs the detection through the stage's own
            loading on the spike's real raws.
            Phase 2b: share.go, Executor.Share(bookID, workID, dims) is
            sidecars.contribute's step, outside the engine's stages (the caller holds
            the book; no agent, no spend): the book's kept characters/recaps filed as
            intake issues the way the contributing stage files them in issue mode.
            shareWork verifies the job's work id (a retired slug followed to its
            survivor and recorded on the book), else the book's match, else its exact
            identifiers; unmatched is ErrNotMatched (a share never proposes a new
            work), and a lookup with no answer is the stage's share_unconfirmed
            park (ShareLookupMsg; one refused for good fails the share). shareSettled: only submitted, pr_open or merged rows count as
            filed (a local export, a covered verdict or a closed issue is filed
            again); a dimension already filed is kept and reported. Missing sidecars
            is ErrNoSidecars. Config.MonthlyBudget (a func) is read live, so a budget
            saved on the page applies without a restart.
            contrib_filing.go: every issue-mode submit (the stage and Share) files a
            dimension once (fileIssue). Before each create call (the gist,
            the issue) it records a filing marker in the settings KV
            (contrib.filing/<book id>/<kind>: the payload's sha256, the GitHub
            login, gist_since, the gist's raw URL once made, issue_since and the
            sha256 of the title and body the issue POST sends; times in GitHub's
            clock, contrib.Client.Now), since a POST that outlives the client's
            15 s timeout may still have made it. The next submit looks for a
            pending issue first, whatever the sidecar is now: IssuesSinceBy with
            the marker's login (else the signed-in one; a 401 reading it is the
            lookup's error, so the share says the sign-in was refused) from its
            time less 2 minutes, through the rows of pages read before one that
            failed too, the same title and
            body, never the issue the row already names (a closed one a share
            files again). Then, for the same payload, a pending gist: GistsSince,
            one file of that name, the description naming the payload's sha256.
            It adopts a match and creates again only when the list is complete,
            holds none and (for an issue) the marker is a minute old; else it
            fails with ErrFilingUnknown (the share job words it and logs the
            cause) and keeps the marker. Only a list that can't reach back to a
            marker over a day old by GitHub's clock (contrib.ErrListIncomplete,
            which only grows, and contrib.FilingStale: refileStale) files again
            (meta's intake catches a duplicate it has applied, and nothing on
            the page clears a marker); a list that can't be read (an outage, a
            refusal, a rate limit) stops it at any age, since a later submit
            can read it. A refusal or a request that never left
            (contrib.NothingFiled: a 4xx, a rate limit, a failed dial) clears
            the pending time; a made gist is kept for the next try; the marker
            goes once the row is recorded.
            Phase 3c-1, readalong_stage.go: readalong_aligning reads
            readalong/request.json (WriteReadalongRequest: the ebook's Bridge path, the
            server's files book-relative in its order with their durations, the Bridge
            version), composes the timeline from the manifest (files style by
            Rel(manifest.Source, file), the single-file styles by start), reads
            transcripts-json/ only (readChapterTranscript, below: a missing or malformed
            chapter is rebuilt from the raw; a missing one with no complete raw is skipped),
            cuts again every chapter FLAC a purge took (splitWithRetries on the manifest),
            opens the EPUB (its sentences as the job's
            refusals), aligns, heals (the windows: HealWindows' plus tail_verdicts' plus
            the stretches qa.LoopSpans finds in each normalized transcript. Each
            window is a clip (HealClip: 1 s wider each side) cut across its chapter FLACs
            into readalong/heal/<c###_start_end>.flac (the clip's span; the "f" key of a
            window decoded as long as itself is never read again), transcribed NoContext through the
            engine's backend: a worker when one is connected; a complete raw reused, the
            clip deleted, an empty answer keeps the words it had), aligns again, snaps
            on energies from an ffmpeg f32le pipe per chapter FLAC (only the energies
            kept), and writes readalong/map.json, words.json and align_report.json
            (coverage, first-pass coverage, heal windows and seconds, snap stats, ebook
            sha256, resplit). Its optional warning names every chapter whose full
            transcript was unavailable during alignment. The map's generator.asr is
            path.Base of the model the segments in asr.json share ("mixed" when they
            differ, else its model).
            Phase 3d-1, narration_stage.go: a request with Narration (no ebook)
            heals the tail verdicts and loop runs (LoopWindows), keeping a window
            healed only when its new words hold no loop over the window (loopedIn:
            one in its clip's pad alone is never spliced in, but one past a window
            whose last second went unheard counts); builds narration.epub from
            the book's words (the server's chapters, else the manifest's at their
            offsets), a chapter an unhealed window touched given its repaired
            transcript text as a Passage (else its words through narration.JoinedText,
            joined as the narration's own text is); reads it back (ReadEPUB, LoadText),
            FromNarration, snaps and finishes as the ebook path does (finishAlign),
            the map's ebook.file the request's Narration.File.
            qa_sweep for goal readalong (readalongSweep): a dirty report writes
            qa.MechanicalPlan and goes to retranscribing once per run, using
            CountStageSuccesses. A continue from sanitizing retires that success,
            then on to aligning clean or not with a note naming the chapters left.
            retranscribeChapter cuts a missing chapter FLAC again (resplitChapter, any
            goal). An adoption writes retranscribe/chNNN.adopt first (the re-run's
            sha256), then adoptRaw replaces the raw, drops the repaired and corrected
            text and writes the layers. A resumed stage that finds the marker finishes
            the adoption from the raw it names (the fresh one, else the chapter's own;
            resumeAdopt) and reports "adopted": judged again, the half-replaced chapter
            reads as kept, a round with no progress. A marker naming neither is dropped.
            All go just before the next round's plan (writeRepairPlan), so a stop as
            the stage ends still reports "adopted" and a later round
            never finishes one over a clip repair made since; not .json, which
            ensureRetranscribeDecodeParams deletes. A fresh raw must pass transcript.Complete before either adoption
            rule runs; one that doesn't is recorded as outcome "incomplete" (counted
            kept, the original stands). The next qa_adjudicating accepts such a
            chapter with no agent (autoAcceptIncompleteRepairs), so the book
            finishes as a kept one does rather than parking qa_no_converge, and the
            job's warning names it (IncompleteRepairWarning, joined to the lost-text
            warning on generate and read-along results). Tail and mid clips must pass
            the same completeness check before a splice or cleanup of old text.
            A short clip records "incomplete" and keeps the existing layers, as does
            an attempt that fails or is stopped first (a stop is never "incomplete"). QA
            accepts the chapter for the rest of the run and the job warning names it;
            the first QA round after the rounds start again (a Retry after a
            round-cap park, or a rewind that supersedes the QA rounds) drops that
            outcome so the window is decoded again (dropIncompleteClipOutcomes; a
            whole-chapter retranscribe that came back incomplete stays accepted).
            A round whose every chapter is accepted with no agent (a current splice,
            the ledger, or an incomplete repair, at least one of them incomplete)
            runs past the round cap and the stall guard (qaAutoAccepts, computed
            before the guards).
            The original for either kind of repair comes from readChapterTranscript:
            missing, or read and malformed (transcript.ErrMalformed), is rebuilt from the
            raw through sanitize's own
            normalizeRaw + writeChapterLayers (the text, then the JSON, so a rebuild
            stopped between them runs again), with a note naming the chapter in the
            book's log. Any other read error (EIO, a permission, too many open files) is
            tried 3 times, a second apart (retryRead, chapterread.go: every such read here,
            in sanitizing, in an adoption's resume, in Generate's restore, of a raw just
            decoded and of chapter_detecting's windows; a missing or malformed file is an
            answer, never read again), then fails the stage, the file maybe whole. Nothing runs a failed stage again by itself: the job following the
            book ends with it, and at retention 0 its transcripts go.
            A malformed file is kept aside as chNNN.json.unreadable first (a hard link
            or else a copy, never moved, so no crash leaves the chapter missing). Missing with no complete raw is
            judged as empty (clipChapter fails, readalong_aligning skips the chapter);
            otherwise a raw that is unreadable or incomplete fails the stage, read
            before any cut or decode. qa_sweep rebuilds a missing chapter before it
            sweeps (none left at all: only when every chapter has a complete raw), and
            every malformed one when qa.Run fails (every manifest chapter through
            readChapterTranscript, then one more sweep): a continued run reaches it
            without sanitizing. A raw that isn't complete never replaces the
            transcript its chapter has (sanitizedChapter); behind a transcript marked
            partial, a raw whose read keeps failing is an error (errReadChapter) in sanitizing,
            aligning and Generate's restore: the whole text may be back. When sanitizing can only
            use an incomplete raw, it marks the normalized transcript
            from_incomplete_raw. For an older unmarked adoption, QA and alignment
            check that the incomplete raw reproduces the saved transcript exactly.
            The retained repair raw must match byte for byte. If scratch cleanup
            removed it, the recorded adoption and the order of the raw and JSON
            writes provide the evidence. Alignment uses the surviving words and reports the
            loss; one cut short past normalizing leaves the chapter lost (no
            transcript written), as readChapterTranscript has it. qa_sweep's metric
            lost_text names the chapters it goes on without (no transcript and no
            complete raw) and the marked ones (qa.Report.Partial, never in
            qa_report.json); the last sweep's is a whole run's LostTextWarning. A chapter the manifest has no length for is swept, re-run
            and clipped by its FLAC's (flacLength; a stop while it runs stops the
            stage), else by the transcripts' last end (qa.loadChapters,
            repair.adoptLength, clipEnd for a tail). A clip's is measured before the dispatch
            pre-check, and it and a re-run cut a purged FLAC again first. inspectFiles
            stopped while it measures fails with the stop. inspect for goal readalong uses
            InspectWith(WindowUnusable) and fails ErrReadalongNoLength for a marker file it
            can't window.
            TranscriptionContinuable now covers files and markers manifests too
            (chaptersContinuable: raws of this manifest, AudioCurrent, a raw or a FLAC
            per chapter once splitting's sentinel is there). AudioCurrent(workDir,
            source) is the reuse table's audio check: a single file probe.json's size
            and not modified after it (sourceClockSlack), a folder the same files by
            name and order none modified after probe.json; an error when it can't be
            looked at. ReadalongMap/ReadReadalongReport are the job's readers.
            v2.8.0 21c, carryover from community recaps (series.go, carryover_sheet.go): the
            fact pass's inherited sheet no longer comes only from the own predecessor
            (findSeriesPredecessor, unchanged: spelling_research still reads its prior-*
            files). resolveCarryover walks the work's membership named book.Series in the
            metadata database (metaops.EarlierVolumes; a work in Discworld and City Watch
            stored as City Watch walks City Watch) nearest first, at most 6 volumes: the own
            predecessor's work (its live slug too) gives OWN carryover, else the first
            volume with community characters or recaps gives COMMUNITY carryover (nearest,
            so book 1 here + book 2 community-only + book 3 never inherits book 1's end
            state). An own predecessor with no work id, or one no walked volume carries, is
            placed by its SeriesPos against the listing's (own wins a tie or an unparseable
            one). Every fallback is today's behaviour (own, else opener) with a stage note:
            no series, no work id, metadata off, the service unreachable after
            metaops.CarryoverBudget (no park, owner 2026-12-22), the work in no community
            series of book.Series' name, the work not in its listing, nothing within 6.
            renderCommunityCarryover (pure) makes the sheet staged under the SAME
            name knowledge-inherited.md: SOURCE (CC BY-SA, no chapter notes), ROSTER
            (role order, <= 80, descriptions cut at ~400 bytes on a sentence),
            STORY SO FAR (the chapter-0 series recap, then the furthest recap),
            ENDING (ending, else in_short), <= 2,500 words, roster trimmed first;
            the prompts' InheritedCommunity branch says what it lacks (no REVEALS,
            THREADS or NEEDS AUDIO REVIEW) and never to copy its wording. The
            decision is made ONCE, on a fresh fact pass (no complete chunk, no
            knowledge-final.md), and a community choice is written to
            facts/carryover-community.json {work_id, title, position, fetched_at,
            sheet} (a fresh pass choosing own or none removes a stale one); a
            resumed chunk, the assembly and isSeriesOpener read the snapshot and
            never the service, so an outage after the fact pass can't make a book
            built on inherited facts an "opener". .json so mdFilter never stages it;
            under facts/ so PurgeTranscripts keeps it. The series lock is unchanged:
            a community-only earlier book isn't in the store and never holds it.
  contrib/  M7: everything GitHub-facing for contribution. TokenSource (Phase 2b:
            NewTokenSource(device, onChange) resolves AUDIOSILO_BRIDGE_GITHUB_TOKEN
            read LIVE from the environment first (never sealed any more), then the
            Accounts tab's device sign-in, then `gh auth token`; Resolve returns the
            token and where it came from (FromEnv/FromDevice/FromGH), else
            ErrNoCredential, or ErrSignInUnrefreshed (an ErrNoCredential too) when
            the only credential is a sign-in whose refresh failed
            (accounts.ErrUnrefreshed: GitHub unreachable, or no new token in its
            answer), which callers word as "once it can" rather than "sign in", and
            whose park retries by itself after UnrefreshedRetry (10 min, bridge#25); a 401 on a device token marks it refused
            (a call that works with one moves the sign-in's last_ok_at: NewClientFor
            wires both hooks) - the token NEVER enters argv/logs/
            errors, leak-canary tested). NewClientFor records where the token came
            from (CredentialSource; CreateIssue stamps it on Issue.FiledWith, and the
            filing markers keep it): a device token skips the labels check, since
            meta's routing workflow labels an issue the App filed; an env or gh
            filing carries ManualIntakeNote (IntakeNote, AddIntakeNote: the jobs'
            intake_notes / intake_note). corrections.go (Phase
            2b): CorrectionBatchIssue composes meta's correction-batch issue
            ([corrections] <title>; labels data + data:correction-batch; Record,
            Changes as fenced JSON {v:1, source, changes}, Evidence / source, the CC0
            ticked box), the golden body being meta's TestBatchGoldenBody except that
            every change names its record. MapCorrections maps the server's fields
            (title, author, series, series_index, more_series on the work;
            published -> release_date, isbn, narrator on the recording, addressed to
            the work and left to a maintainer when no recording id is known);
            anything else, a duplicate field (two distinct ISBNs excepted) or a value
            past the bounds (25 changes, 500 characters, 2000 of evidence) is
            ErrInvalidCorrection for the whole issue. A stdlib REST client (injectable base URL; typed RateLimitError; APIError
            carries status + trimmed body only), composers that render the meta repo's
            issue-form markdown VERBATIM to metaissue's parser contract (headings +
            ticked checkbox items pinned from the form YAML; env-gated round-trip test
            AUDIOSILO_META_DIR runs the real `go run ./cmd/metaissue` -> verdict ok;
            >60000-byte bodies fall back to a secret gist link, which metaissue's
            attachment allowlist accepts), CoreProposal (+Validate: title/authors/
            language/narrators/sources required; an ASIN without a region is rejected,
            never silently dropped), Service (SubmitCore: per-book mutex, reuses an
            already-recorded core issue, persists the row BEFORE the park flip,
            refuses a book turned local (a share_off job's books turn local in the
            store, server#218: ErrNotAwaitingCore);
            SetWork validates the slug upstream), and the poller. Where things live:
              poller.go  row lifecycle (FindIntakePR -> pr_open -> merged/closed),
                         intake verdicts as the note's last segment (re-checked at
                         most hourly; comments re-read only when the issue changed,
                         newest bot comment wins), learnCreatedWork (base.sha...head.sha compare,
                         works-pack ENTRY KEYS at merge base vs head), the release
                         gate (admitWhenLive / releaseCorePending)
              notes.go   JoinNotes, AdoptLiveWork (shared with the stage)
              github.go  the REST client: issues, gists, pulls, compare, contents;
                         the filing lookups' lists (IssuesSinceBy, GistsSince) read
                         page by page, at most 20 pages (ErrListIncomplete past
                         them); Now is GitHub's clock, from the Date of its last
                         answer (GET /rate_limit, free, when there was none);
                         StaleFiling ages a marker by that clock (false while
                         GitHub hasn't answered: it never asks, nor falls back
                         on the Bridge's clock)
            ServiceDeps.CoreRepo is where SubmitCore opens add-work issues; every
            other call follows the repo a row records.
            Imports neither scheduler nor api - reaches them via injected
            Readmit/PublishStored/Publish seams (Readmit takes the book as the poller
            read it: scheduler.RetryAsRead, so a Cancel since is never re-admitted,
            bridge#65). Every park-message write (parkCorePending: the verdict,
            unresolved-slug and release-wait messages, SubmitCore's core_pending
            flip, which leaves a book no longer core_needed alone) is written only
            over the status and error read (store.SetBookStatusIf) and published
            through PublishStored (scheduler.PublishStored); a Cancel landing since
            wins, and the book, no longer core_pending, is never re-admitted.
  auth/     single admin password (argon2id, generated + printed once on first run),
            opaque SHA-256-hashed session tokens, a per-IP login rate limiter; the
            Store interface is storage-agnostic (MemStore for tests; the SQLite
            store.AuthStore in production - the M0 JSON store was removed in M1).
            ReplacePassword (a change, a reset) and CreatePassword (the first run)
            are the only password writers: the new hash and the sign-out in one
            transaction (bridge#11). A change passes the hash it verified and
            replaces only that one (an UPDATE ... WHERE value=), so a change racing
            a reset or another change is refused (ErrPasswordReplaced, the page's
            409) instead of overwriting it; a reset replaces whatever is stored;
            the first run's EnsureAdmin creates one only while none is stored (an
            upsert that updates only an empty value), so a reset-password run
            that landed first wins and nothing is printed (bridge#16). Each check
            and write is ONE statement: the two-process race tests
            (authstore_race_test.go) fail if one is split into a read and a write. AddSession takes the hash the
            sign-in verified and stores the session only while it is still the
            stored one (one INSERT ... WHERE EXISTS), so a sign-in racing a change
            or the reset-password process is refused and leaves no session.
            Every argon2id hash and verify goes through argonKey, which schedules
            memoryReleaser (debug.FreeOSMemory once hashing has been quiet 1 s, on
            its own goroutine; the server's server#244 port): without it one login
            took an idle Bridge from 30 MB to 97 MB RSS for minutes.
  ghauth/   Phase 2b: the GitHub App user sign-in (the audiosilo-contributions App,
            DefaultClientID, AppID 5387686; the client ID overridable in config):
            RequestCode / Poll / Wait (the device flow: pending and slow_down arrive
            as a 200 with an error code; slow_down adds 5 s; expired and denied end
            it; a poll GitHub doesn't answer, unreachable or a 5xx/429, adds 5 s and
            polls on until the code expires), Refresh (client_id only; the old pair
            dies at once, so the caller persists the new pair before using it, and
            ANY error GitHub answers is ErrBadRefresh: a spent refresh token answers
            incorrect_client_credentials),
            Revoke (POST /credentials/revoke, unauthenticated, 202) and User (/user).
            Unreachable(err) tells an OAuth call that never got GitHub's whole answer
            (a failed request, a body cut short) from one GitHub answered (bridge#25).
            Every base URL injectable; fake-server tests for each outcome.
  accounts/ Phase 2b (decision 19): the Bridge's external accounts. GitHub: Start
            runs one device flow at a time in the background (Pending shows the
            code), the token pair sealed as ONE vault value (github_user_token) so
            a refresh replaces it in one write; Token refreshes single-flight
            before expiry and persists first, detached from its caller (a page
            request that goes away mid-refresh would lose the rotated pair); only
            ErrBadRefresh refuses the sign-in, a refresh without GitHub's answer
            keeps the pair (the access token serves until it expires, judged
            after the refresh, which can take ghauth's request timeout; then Token
            answers ErrUnrefreshed, saying why: GitHub not reached (ghauth.Unreachable)
            apart from a server error, a rate limit or an answer that isn't a token,
            bridge#25; Unrefreshed() keeps those words for the checklist, and a token
            handed out again after one runs OnChange, so the heartbeat and the parked
            books hear at once) and is tried again a minute later; a device flow ended meanwhile (sign-out, a newer
            one) stores nothing; Refused marks the account refused (a 401 on a
            token a refresh has since replaced, or on one past its expiry, is
            ignored: the refresh decides then) and OK moves last_ok_at
            (a REST call that worked with the current token; never ends a
            refusal; a sign-in and a refresh move it too); SignOut ends any device flow,
            forgets the pair locally first (so the Bridge stops using it whatever
            GitHub answers), then revokes it, a failed revoke returned for the
            page. Agent: Set/Delete/Credential for the kinds
            claude_oauth_token, anthropic_api_key, openai_api_key and
            endpoint_api_key (bridge#84: AgentEndpointKey, the openai-compatible
            backend's alone, keyed by agent.IDOpenAICompatible) (one printable
            line, sealed in the vault), handed to the agent container per run by
            agentbox; Credential's set time is that kind's own (agent/<kind>), so
            changing another kind never ends a refusal of the one in use. The
            endpoint's key is kept for the ADDRESS it was entered for (its row's
            login; NewAgent's endpoint func is the address now): Set needs an
            address saved (else invalid), and State, Credential and
            EndpointKey(baseURL) (Test connection's) treat a key entered for
            another address as none, however the address changed (the page,
            config.yaml, the environment), so the key only ever reaches the
            address it was entered for; Credential(cli, endpoint) (a run's
            hand-off) takes the address the run goes to, read once by agentbox,
            and hands the key only when it was entered for exactly that address
            (not "the address now": no re-read window, and a run that read the
            address before a save still gets its own address's key);
            DropStaleEndpointKey deletes such a key
            (no onChange: it was no credential). The key and its row are one
            pair under endpointMu (Set, Delete, the reads and the drop), and
            Set deletes an earlier key's row for another address first, then
            writes the key, then its row: a failure between them leaves the
            new key under no address (unused), never under the address of the
            key before it. A row that can't be read (not ErrNotFound) is an
            error: the key goes nowhere meanwhile and is NOT dropped.
            SetFor(kind, value, enteredFor) is Set with the address the page
            showed beside the key: invalid when the endpoint's address is
            another by now (a stale page), so a key never lands under an
            address its owner didn't see. The
            store's accounts table (migration 0006) keeps only what the page
            shows (login, signed_in_at, last_ok_at, refused_at, last_error),
            never a credential.
  setup/    bridge#84: the agent item's problem no_endpoint (AgentNoEndpoint,
            agentbox.ProblemNoEndpoint) is the openai-compatible backend with no
            address set, said as "set its address in Settings > Agent";
            own_credentials (AgentOwnCredentials, agentbox.ProblemOwnCredentials)
            is that backend while the endpoint's service holds a credential or
            reaches /agent; endpoint_service (AgentEndpointSvc) that backend
            with no agent service of its own (none set, shared with the agent
            container, not --endpoint-only, the agent's user); endpoint_only
            (AgentEndpointOnly) claude or codex sent to the endpoint's service.
            Each points at the Accounts tab, which shows agentbox's full detail.
            Not running on that backend is DetailAgentEndpointNotRunning (names
            agent-endpoint and --profile endpoint, never Claude or ChatGPT).
            Phase 2b (FIRST-RUN-PLAN F2): Checklist(Inputs) is the setup checklist
            (link.Setup) in its fixed order: paired, libraries, asr, agent, budget,
            github, audible (Phase 4a, optional: done with an account signed in and
            none refused; an additive id older servers and pages leave out; with
            every account mapped on another server it says so, bridge#64), each {id, done, required, detail,
            needs_worker (the asr item while it waits for an ASR worker: the page and the console link
            Workers by it, bridge#28; an older console still matches DetailASRWaiting's words)}; details cut to 200
            characters and worded for the console (the budget's "$100 a month" or
            "no monthly cap"); Complete is every required item done. bridge#25 and #79,
            two additive block fields an older server ignores: github_state
            ("unrefreshed": still signed in, github_login kept, the item's detail saying
            why the refresh failed and that it tries again; "refused": sign in again;
            omitted while a token resolves or none is signed in) and agent_credential
            (the hand-off's mode, agentbox.Status.HandoffMode: group, world,
            group_required or failed; omitted with no hand-off). The heartbeat
            sends it and the page's Status tab shows it (the console shows the
            details as they are). v0.5.0: the libraries item says
            DetailLibrariesChecking from pairing until a heartbeat has listed the
            libraries and each is checked (LibrariesPending: no beat since the
            link changed, or mapping.Registry.Unchecked: a library with no check,
            or none that stands, unknown as Status reads it), BRIDGE-14; the agent
            item (optional since v2.7.0, bridge#36: podcasts, read-along,
            chapters and Audible need no agent) says in plain words what to do and what the
            agent is for, by the kind of problem agentbox.Status reports
            (Problem, Other; the app converts it to setup.AgentProblem):
            not running, an image of another version (another protocol, or too old for the
            Accounts tab's credential), no CLI for the backend, the other
            backend signed in, no credential (only that one asks for a
            sign-in), agent.require_group unmet, or a hand-off the Bridge
            couldn't make (handoff_failed; those two point at the Accounts
            tab); the agentbox detail only for a refused credential, BRIDGE-07.
  correct/  Phase 2b (plan D5): the meta.correct job (light lane). ParseParams
            is STRICT (an unknown field refused, work_id required). It reads the
            work's live coverage (FreshCoverageForWork: its title, the recording
            by ASIN (and region) or ISBN when the server sent no recording id),
            maps and composes the batch (contrib.CorrectionBatchIssue) and files
            ONE issue on the core repo with the GitHub sign-in. A job's result is
            kept under meta.correct/<server id>/<job id> (a resumed job returns
            it). The filing is guarded per REQUEST: before CreateIssue a marker
            {since (GitHub's time, contrib.Client.Now), sum (contrib.IssueSum of
            the title and body sent), job} goes to meta.correct.filing/<server
            id>/<request> (filingKey: the sha256 of the record, work_id plus the
            recording_id, or else the ASIN, ISBN and region that pick one, in the
            one form ParseParams gives them, and the changes as a sorted set of
            {field, corrected}; NOT the evidence, which the console refills with
            a default line naming the server version in the admin's language each
            time its dialog opens, nor the source stamp, a change's
            current value (it moves when the community applies a fix), the book,
            which can move, or the composed issue, whose title is the work's live
            title), so a NEW job asking for the same corrections (the admin
            pressing Suggest again after a lost answer, reworded or reordered,
            whatever the book is called by then) sees it too and adopts the issue
            the marker's sum names (while the marker is under a day old, below),
            and other corrections never share or overwrite it. It is deleted (not emptied:
            the keys are per request), and only while it is still the one the
            run wrote or adopted (clearFiling compares: an overlapping run's
            newer marker stays), once a filing is confirmed and its result
            recorded (filed, or adopted; a failed result write keeps it, so the
            job resumed adopts the issue), when GitHub answered a 4xx or a rate
            limit or the request never left (contrib.NothingFiled; a 5xx can
            come after the issue was made, and the client never resends a POST),
            or once a person is told the Bridge can't tell (below). A run that
            finds a marker lists the core repo's issues made since
            (contrib.IssuesSince, the rows of pages read before one that failed
            included) and: adopts a [corrections] issue with its own sum or the
            marker's (the same request composed earlier: the work's title
            corrected since, a recording that took the ASIN, or the evidence
            reworded changes what it composes now; a console that names the
            recording by then, or leaves out a change the community applied,
            sends another request, which files), another job the marker's only
            while the marker is under a day old by GitHub's clock
            (contrib.FilingStale: later, the same changes suggested again, with
            a source the maintainers asked for, say, are no retry of the lost
            answer); else fails asking the admin to look first (errFiledBefore)
            for a same-record batch with another body (otherBatch: another
            admin's, its own edited since, or past a day the lost one; the marker
            goes once the list was read back to it whole and it has settled, so
            the next suggestion files) or a marker without a time (which goes
            too); waits (errSettling) when the marker is under a minute old
            (contrib.FilingSettle, Client.Settling: GitHub may still be making
            it); and for an unreadable or incomplete list stops only while the
            marker is under a day old by GitHub's clock (contrib.FilingStale,
            Client.StaleFiling), past which it files again (meta's intake
            catches a batch it has applied). A strict subset of an earlier
            batch for the same book and record (the same corrected values; the
            book's last batch kept under meta.correct.book/<server id>/<library
            id>/<path> beyond the jobs list's pruning, the older claims read as
            store.ServerJob rows through KV.EarlierBookJobs) is a retry of it:
            its confirmed issue is the result only while GitHub has it open (a
            closed one files afresh), its interrupted filing's marker is looked
            up as the request's own (an issue of the subset's own changes found
            that way is the subset's result alone, the batch's marker kept). A
            401 (contrib.Unauthorized), on the lookup (even past a same-record
            batch on a page read before) or the filing, is errRefused; a rate
            limit on either errRateLimited (a lookup's keeps the marker); a lost
            or 5xx answer errNoAnswer
            (worded: the Bridge checks before filing again). Result {issue_url,
            issue_number, changes, auto, maintainer}: auto and maintainer as
            known at filing; the Bridge doesn't follow the issue (a batch meta
            applies only in part is not reported back, plan D8).
  secrets/  named secrets (the server token, the agent credentials, the GitHub
            sign-in; github_pat only to delete an earlier Bridge's copy) as
            AES-256-GCM sealed files in <data>/secrets (0600, the manager BlobStore's
            layout: nonce then ciphertext; each bound to its name as additional data
            so a file renamed onto another name doesn't open; one master key where
            BlobStore kept a key per value in the OS keychain, which is why Phase 4a
            dropped BlobStore on import), keyed by ONE master key:
            AUDIOSILO_BRIDGE_SECRET_KEY (32 bytes, hex or base64; lets the key live
            outside the data volume) else <data>/secret.key (created 0600, O_EXCL, on
            the first start, synced, and removed when it couldn't be written whole:
            an empty key file would fail every later start). A changed key is
            ErrWrongKey, which the start reports in words. No OS keychain: the
            Bridge runs headless in a container. Names are ^[a-z][a-z0-9_]{0,63}$ (a
            name is a file name); Get hands a secret to the code that uses it, and
            nothing echoes one. Phase 2c-1: PodcastJobName(server, id, attempt)
            (each claim its own: an earlier attempt's end never deletes a later
            one's, nor another server's job of the same id and attempt; the
            server id hashed into the name) and PodcastFeedName(show_id) name
            sealed podcast credentials (PodcastLegacyJobName(id, attempt), an
            earlier Bridge's name, is read and deleted only by the job whose URL
            it holds, by the sealed feed_url_sha256); they
            are omitted from the operator-managed Names() list. Phase 4a:
            AudibleName(id) (audible_<id>) seals an Audible account's sign-in,
            also never in Names().
  store/    SQLite (modernc, pure Go; single writer + WAL) + append-only migrations,
            bridge.db. 0009 (Phase 4a, audible.go) adds audible_accounts: id (the
            Bridge's own [a-z0-9]{8,32}), label, marketplace, customer_hash (sha256
            of the Amazon customer id, never the id), server_id (the server the
            mapping was last recorded on), user_id/user_name, library_id, policy,
            sync, created_at, last_ok_at, last_poll_at, last_titles, last_matched,
            refused_at, last_error; NO credential (the vault's audible_<id>).
            Unique on (customer_hash, marketplace) where the hash isn't empty.
            SignInAudibleAccount upserts (a sign-in again keeps created_at and the
            counts, clears a refusal and stale sync error/retry fields, records
            device_profile); AudiblePolled clears
            refusal and error, except a refusal whose last_error is its keep
            argument (audibleacct.ThrottledText: a throttled device still lists);
            AudibleAccountError leaves a refused account's reason alone; AudibleAccepted
            ends a refusal only of the reason given (audibleacct.RefusedText). 0010 (4b owner fixes) adds audible_accounts.device_profile
            (audible.ProfileVersion at the sign-in; '' for one made before it was
            kept, which reads as the older profile). 0011 (Phase 4c, audiblepush.go) adds audible_push
            ((account, asin): the book the last audible.sync listed, or with listed 0 the one a feed row
            named, pending until a sync lists it (PendAudiblePush), runtime_s, listed, the cached acr,
            last_ms/at written to Audible, heard_ms sent from it (each clears the other: AudiblePushed,
            and AudibleHeard for a write before the job began), want_ms waiting, the feed row last
            read: row_ms and row_seen, when this Bridge first read that place; a sync listing the
            title for another book forgets them) and on audible_accounts
            push_cursor/push_from (push_from '' until a read reaches the feed's end; started again by a mapping to another server, person or
            library), sync_at/sync_error/sync_retry_at (the push's own since 0017: push_at/push_error;
            AudibleSyncFailed and AudibleSyncOK never shorten a
            wait still ahead) and refusal_kind (bridge#46: 'sign_in' | 'device'
            in a column, 4b's throttled rows migrated by their text; AudiblePolled keeps a device refusal,
            as RefuseAudibleAccount does over a sign-in one (bridge#64),
            AudibleAccepted ends one of the kind given). AudibleNearMs (5 s) is the
            one tolerance of "the same place" (audiblesync's echoMs, the re-assert's
            once-per-place rule). 0007 adds podcast_shows, a credential-free cache keyed by
            (server_id, show_id), indexed by server/library/feed hash. An empty
            library cache is rebuilt from feed.json before subscription dedupe;
            a follow reads the folders its rows name for the feed first, every
            show folder only on a miss, and PodcastShowByID finds a renamed show.
            0008 adds podcast_artwork_state keyed by server/library/show, storing
            only source hash, failure count and next retry time (1 h to 24 h).
            0001 is sidecars' 13 migrations squashed at the import (the
            later columns folded into their tables; candidate_overrides and
            library_sightings dropped; the 'legacy' batch row still seeded): books,
            stage_runs, progress, events (durable log, 30-day prune), rates
            (per-stage EWMA unit rates), settings KV, sessions, contributions,
            batches, supervisor_runs, agent_invocations. The park_code invariant
            (non-empty iff status is needs_attention) is enforced INSIDE
            SetBookState/SetBookStatus, not by caller discipline; contributions'
            UNIQUE (book_id, kind) makes UpsertContribution the crash-resume
            idempotency guard (it keeps a row's intake-PR pointer and
            issue_seen_at only while the row names the same issue);
            books.retry_at is cleared with status like park_code; a Retry
            SUPERSEDES stage_runs success rows instead of deleting them, so
            SCHEDULING readers (CountStageSuccesses, SucceededStages*) filter
            superseded=0 while MONEY readers (SumStageRunCost, StageRunTotals,
            ListStageRuns) include everything. Plain tested CRUD; AuthStore
            adapts it to auth.Store. Holds the SCHEDULING truth.
            0002 adds server_jobs (serverjobs.go): the server jobs this Bridge
            claimed, keyed by the SERVER's job id, with attempt, state (running |
            done | failed | needs_attention | cancelled | lost), progress, result,
            error and reported. RecordClaim on a later attempt replaces the row;
            OpenServerJobs (running, or finished and not reported) is what a start
            picks up; a lost job needs no report (FinishServerJob marks it
            reported). The pairing lives in settings (pairing.*; the token is a
            secret).
            0004 (Phase 1b, workers.go): workers (name, token_hash UNIQUE, what it
            last said, last_seen_at written at most once a minute, segments /
            audio_seconds / decode_seconds); deleting a row revokes its token.
            0003 (Phase 1a, generatebooks.go): server_jobs.server_id (the server that
            handed the job out, from the pairing's server_id; '' on older rows) and,
            on a RUNNING row, error holds the park message of a parked job
            (SetServerJobReport writes progress and park message in one write, so a
            start resumes the job parked); books.contrib_mode ('' = configured; local |
            issue); generate_books (server_job_id PK -> book_id, ON DELETE SET NULL, +
            library_id, rel_path, created_at, ended_at, swept_at): a resumed job
            follows the same engine book, ended_at starts the transcript retention,
            swept_at stops the sweep looking again; GenerateBookFollowed (an open
            mapping) gates the supervisor's actions; idx_stage_runs_started for the
            month's sum; and deleted_stage_spend (started_at, cost_usd): DeleteBook
            copies a book's stage runs' budget-basis spend there IN THE SAME
            TRANSACTION before the cascade, so a regenerated book's spend still counts
            toward the month. budgetCostSQL is the one budget-basis expression (the
            provider's cost, else a complete estimate, else 0) every sum shares.
            GetBookBySourcePath finds an earlier run of the same book.
            Phase 1c: StageRunBudgetCost(runID) is one run's budget-basis spend (the
            description step reports its own); LatestGenerateBookAt(library, path)
            is the newest generate job's surviving engine book at a path, never
            the audio run beside an ebook run (sidecars.describe finds a moved
            book's run with it); NextStageAttempt
            (one past every recorded run: the scheduler's and the description step's
            run numbers) and LatestOkStageRun (a stage's newest success, or
            ErrNotFound).
            0005 (Phase 1d): books.goal ('' the whole pipeline, 'chapters' stops after
            chapter_detecting; opaque here like State, so the store names no goal:
            its SQL asks goal = '' or goal != ''). ContinueChapters(id, from, to, ...)
            (one statement: only a book with a goal, chapters being the one, still at
            from (the state the caller checked), done there or failed there (a cancel
            is a failure), whose transcripts the retention didn't sweep, else
            ErrNotContinuable) makes it a whole-run book at to, its status cleared (a
            done book's too: a cancel or a park landing as its last stage finished
            leaves one), with the new job's identity
            (title, authors, narrators,
            series and position, asin, isbn and their sources: the book may have been
            matched since), contrib_mode and work_id, and maps the new job to it in
            the same transaction. FinishedBooks leaves goal-chapters books out (no
            agent spend to average). UnsweptGenerateBooks counts a book's retention
            from its LAST job's end (a continued book has the chapters job's mapping
            and the generate job's) and carries that job's book, server, kind and state
            (the sweep's awaitsReadalong).
            0006 (Phase 2b, accounts.go): accounts (provider PK: github | agent |
            agent/<kind>, the last keeping when that agent credential was set;
            login, signed_in_at, last_ok_at, refused_at, last_error), what the
            Accounts tab shows; the credentials are in the vault.
            Phase 3c-1: ContinueReadalong(id, from, to, goal, job) moves a stopped
            engine book (done, or failed, parked or paused: the caller holds it and
            checked no other job follows it) on at to with goal, its kind kept, its
            status cleared and the job mapped in one transaction; ErrNotContinuable
            when it isn't stopped at from, is an ebook run, or (going on past
            inspecting) was swept. Going on from inspecting ignores a sweep and clears
            swept_at on the book's mappings (the retention then counts from this job's
            end). GenerateBookSwept(bookID). AudioRunKey(path) is the source_path
            of the audio run beside an ebook run ("audio:" + the path: two engine books
            at one path, never a real path); Book.IsAudioRun, Book.AudioSource (the
            path the audio is read from: inspect and the markers file read it).
            ContinueChapters sets source_path to nb's when nb names one (a generate job
            taking on the audio run as the book's own). LatestOkStageRun(book, stage)
            reads superseded successes too (a history reader).
            0012 (audiblepreorders.go) adds audible_preorders ((account, asin): a pending preorder
            an audible.poll saw in the orders, ordered_at, last_seen_at, record (the catalog's
            description as JSON, '' until filled), filled_at (unused since bridge#60); no credential or payment field):
            AudiblePreorders lists an account's, SetAudiblePreorders replaces them in one tx, and
            DeleteAudibleAccount deletes them with the account (account REFERENCES
            audible_accounts ON DELETE CASCADE: a poll's late write for a removed account fails).
            0013 (bridge#31) adds idx_books_unfinished, a partial index whose WHERE is
            unfinishedBook word for word (SQLite takes it only then; a test reads the query
            plans), so the periodic passes scan only the books the engine may act on.
            SetBookStatusIf (bridge#37) writes a status only while the row still has the status
            and error the caller read (ErrStatusChanged otherwise), so a Cancel landing between
            a supervisor action's read and its write is never undone; ClearBookStatusIf is its
            clear (the readmit's).
            0015 (bridge#13) adds server_jobs.priority (the server's priority for the claim,
            0 on older rows; ServerJob.Priority, never in the page's JSON): a job resumed
            after a restart or a refused token waits for the reserve again when it was of
            interactive priority (jobs.launch).
            0016 (server#218) adds server_jobs.share_off (the server's share_off, from the
            claim or SetServerJobShareOff at the first answer that carries it; 0 on
            older rows; ServerJob.ShareOff, never in the page's JSON), so a job resumed
            after a restart or a refused token keeps its results local before any
            answer. share_off is a store rule (keepSharedOffLocal): every engine book
            a sidecars.generate job's mapping names is local (unless done, never
            turned back, updated_at left alone) while its row says share_off, written
            in the same transaction as RecordClaim, SetServerJobShareOff (for the
            attempt whatever its state: an answer read after a cancel still counts)
            and the mapping (PutGenerateBook, CreateMappedBook, ContinueChapters,
            ContinueReadalong), so books.contrib_mode is the one truth the
            contributing stage and SubmitCore read. CreateMappedBook inserts a
            generate job's engine book and its mapping in one transaction (a crash
            between them left a book that no job followed).
            0017 (bridge#50, bridge#80) adds audible_accounts.push_at/push_error: the
            push loop's health in columns of its own, so sync_at/sync_error are the
            audible.sync job's alone (AudibleSyncOK and AudibleSyncFailed take the side,
            SyncJob or SyncPush; one's success never clears the other's failure nor
            one's failure overwrites it). sync_retry_at, Audible's wait, stays shared;
            ClearAudibleSyncError (sync off), a remap and a sign-in again clear both
            errors; AudibleAccount.SyncProblem (the job's, else the push's) feeds the
            setup item. 0018 (bridge#50) adds audible_accounts.push_reread: 1 from
            ResetAudiblePushCursor (the server refused the cursor: push_cursor '' with
            push_from kept) until SetAudiblePushCursor records a read that reached the
            feed's end; a remap clears it with the cursor.
            0019 adds books.share_skipped (Book.ShareSkipped: why a book that was to
            be shared was kept local, '' otherwise): contributions_off where
            keepSharedOffLocal turns it (also over a no_share_job reason, done or
            not: a later claim resets the row's share_off, so the book keeps the
            evidence and ResumeShare never takes that share up), the contributing stage's answer
            (contributions_off or no_share_job) through KeepBookLocal (never a done
            or local book, updated_at left alone); ContinueChapters clears it with
            the mode it sets. ResumeShare is the one way back from no_share_job
            (contrib_mode issue, reason cleared), only while the share job's
            attempt follows the book again (mapping open, row running) with
            share_off unset and no other generate job mapped to the book has
            share_off (shareResumableSQL; ShareResumable reads the same).
            0020 (bridge#50) adds audible_push.row_read: the latest updated_at (the
            server's clock, AudibleRow.Updated) of the feed rows read for the title's
            book, moved on by Want/Seen/PendAudiblePush and, for a row read again at
            the place recorded, ReadAudibleRow (SQL max: never back, an unreadable ''
            leaves it; another book starts it again), forgotten with row_seen, kept by
            RearmAudiblePush; what a read from the start compares a row's updated_at
            with. Rows from before 0020 start with '' (row_seen is the Bridge's clock,
            so the baseline's line alone applies until the title is read again).
            0021 (BR-LINK-RULE) adds server_jobs.pairing: the Bridge's pairing a
            claim was recorded under (jobs.Pairing.ID, the app's pairing.id; never
            in the JSON). LoseServerJob records a dropped job lost only while the
            row is still that claim (id, attempt, server_id and pairing in the
            write); AdoptServerJobs gives the rows from before it ('') a
            pairing (app.openConn, at an upgrade): the paired server's rows the
            one in place, every other row (another server's, none known, all
            while unpaired) one no pairing has.
            0022 (bridge#40) adds audible_removals: a local removal records the
            account id and the pairing in its delete transaction; the retry
            count and due time survive a restart.
            0023 (Phase 3d) adds generate_books.server_id: the server whose job
            the mapping records (jobs.Job.ServerID, run.generateBook), so
            HeldTranscripts lists a book only to that server (a Bridge paired
            again never names the old server's paths to the new one, even under
            matching library ids). Older rows read '' and are never listed, the
            safer choice over adopting the pairing in place: the server that ran
            them is not known. They are still swept and reused; a resumed claim
            that takes a mapping up (generate.attach) records its own server on
            it (SetGenerateBookServer), as for another server's job of the same id.
  state/    per-book pipeline state machine: table-driven states/lanes/transitions,
            CanStart/NextState guards, the audit fix-loop cap. Pure, no I/O. M6 added
            ParkCode (typed park reasons - M7 added contrib_unavailable, core_needed,
            core_pending; the reliability round added budget_exceeded; the ASR
            decode-timeout hotfix added asr_decode_timeout, and M9 added
            ebook_unreadable / ebook_no_chapters / ebook_chapters_not_confident,
            Phase 1a agent_credential_refused and v2.7.0 share_unconfirmed (the
            server not asked about a share before filing); generate's own
            book_not_writable and library_not_writable are job parks, not ParkCodes),
            MainlineNext (the optimistic mainline
            successor the ETA engine walks - the table's Next ordering is load-bearing:
            conditional/loop target first, mainline continuation LAST),
            ParseSeriesPos + SeriesBreadthRanks (shared scheduler/ETA series ordering),
            and IsParkedWith (the one status+park-code predicate api/contrib share
            instead of hand-rolling it). The post-M9 round added the SourceIO
            Def column + ReadsSource (the stages that open the original library
            item; the scheduler's mechanical-lane serialization and the ETA
            simulation both consume it). Phase 3c-1: SeriesLockExempt(goal, state)
            keeps a read-along (goal readalong, or a whole run at readalong_aligning)
            out of its series' lock beside HoldsSeriesLock (scheduler and ETA).
            Phase 1a: HoldsSeriesLock(state, status)
            takes the status - a FAILED book (a cancel is a failure) holds nothing,
            since the job that wanted it ended and nothing will finish it (a later
            volume runs without its carryover, like a series' first book), while a
            parked or paused one still holds it. Phase 1c: Describing ("describing")
            names the Bridge's description step's stage runs, NOT a state (no table
            row: IsStage/IsAgent false, Order 0), declared here for the one spelling
            pipeline and config share; RoutesModel (an agent stage, or Describing)
            is the model maps' key rule. Phase 1d: ChapterDetecting
            ("chapter_detecting", order 5, mechanical, SourceIO: it stats the source
            and splits from it what the window FLACs can't give) after asr: ASR.Next =
            [ChapterDetecting, Sanitizing] on Outcome.Windowed, ChapterDetecting.Next
            = [Done, Sanitizing] on Outcome.Goal == GoalChapters (the book's goal,
            filled by the scheduler, never a stage). GoalChapters ("chapters") is
            books.goal's one value; PathNext(kind, goal, cur) is the remaining path's
            routing by it (the ETA follows it), so the goal routing lives here once.
            ParkChaptersNotDetected (chapters_not_detected, human only).
            Phase 3c-1: GoalReadalong ("readalong") and ReadalongAligning
            ("readalong_aligning", LaneASR, order after retranscribing, mechanical, Next
            [Done]; NOT SourceIO, nor is Retranscribing:
            TestReadsSourcePinsLibrarySourceStages wants every SourceIO stage in the
            mechanical lane, and the ASR lane's cap of 1 serialises them anyway). The
            goal readalong path is inspecting -> splitting -> asr -> sanitizing ->
            qa_sweep -> [retranscribing -> qa_sweep] -> readalong_aligning -> done:
            inspect never routes it to markers_normalizing, asr never to
            chapter_detecting, qa_sweep to retranscribing on Outcome.RetranscribeNeeded
            (the mechanical round) else readalong_aligning, qa_adjudicating (a continued
            whole run) to readalong_aligning. PathNext follows it; a test walks it for
            every kind and finds no agent state.
  eta/      the PURE ETA engine (no I/O, no clock): per-stage unit kinds
            (chapter/chunk/book) + seed rates from the historical extraction metrics,
            EWMA Observe (alpha 0.3), book ETA = rate x remaining units over the
            optimistic mainline (loops are not predicted - documented), queue ETA = a
            greedy three-lane event simulation (LaneCaps injected from the scheduler,
            series locks via state.HoldsSeriesLock, state.JumpsASRQueue first then
            breadth-first-across-series ASR ordering; yields are not simulated). The
            post-M9 round added LaneCaps.MechanicalSourceIO: the simulation charges a
            mechanical stage with state.ReadsSource against that scarce sub-slot (continue, never
            break - a work-dir-only stage still overlaps a library read), so the
            queue ETA models the scheduler's source-IO serialization instead of
            predicting 2x the real inspect/split parallelism. Phase 1a: a parked or
            paused SERIES book that still holds its lock enters the simulation as
            `held` (it runs nothing, but a later volume's carryover stages wait behind
            it, as in the scheduler); a failed one is left out. Phase 1d:
            chapter_detecting's seed {book, 60 s}; the path follows state.PathNext
            with Book.Goal (books.goal): a chapters-only book goes asr ->
            chapter_detecting -> done; the mainline skips the stage like the other
            conditional ones.
            Phase 3c-1: readalong_aligning's seed {book, 180 s}; the goal readalong path
            follows state.PathNext.
  scheduler/ one wake-on-event goroutine over three lanes (ASR cap 1 / agent cap =
            config, series-locked / mechanical cap 2) over an injected Executor +
            _done/<stage>.json sentinels (the CONTENT truth) and crash reconcile
            (an open run is closed failed, or ok when its book is still at that stage
            with the stage's sentinel written: the crash came after the stage finished,
            and the round counters (CountStageSuccesses) must count it).
            The ASR lane is ONE serial MLX slot shared by full-book and corrective
            transcription - the post-M9 round REMOVED the separate corrective slot
            (overlapping decodes pushed the second process into the OOM killer on
            unified-memory Macs). v2.8.0 ASR turns (bridge#193, #34): the short work,
            state.JumpsASRQueue (retranscribing and readalong_aligning), goes ahead of
            every first transcription, by book id, in sortASRLane, the board's
            retranscription bucket and the ETA simulation alike. The asr stage asks
            StageReport.YieldWanted (shortASRWaiting: such a book startable now, so
            not parked, held or in flight) between chapters, never before it
            published one in this run, and returns ErrYield. runStage then closes
            the run with store.YieldStageRun ({"yielded":true}, no error, no status
            change; CountStageRuns leaves it out, so the run that goes on has the same
            attempt number) and remembers the book (yieldedASR), which goes on
            before the other first transcriptions, whatever their series rank.
            First transcriptions never yield to each other.
            The mechanical lane additionally serializes SOURCE-READING
            stages (inspect/split/extract, the state.Def SourceIO column read via
            state.ReadsSource) to sourceIOCapacity 1 - concurrent random access
            through one SMB share can wedge macOS's SMB client - while
            work-dir-only stages keep the second slot.
            Pause/resume/retry/cancel/delete + PurgeScratch (reclaim chapters/ when
            done/paused/failed). Publishes book.state/stage.progress/queue.stats.
            M2 runs the pipeline composite executor (real inspect/split, stubs beyond).
            M6: records EWMA rates from each measured stage's explicit StageResult.RateSample
            (units processed this run + productive seconds, measured by the stage AFTER
            setup and excluding agent rate-limit backoff - first-run tool/model
            downloads never contaminate learned rates; a nil sample records nothing).
            First-pass ASR sends a per-segment sample as soon as the raw is saved (a
            segment under 60 s, its model load more than its decode, teaches nothing). It
            recomputes ETAs on every dispatch pass (idle-gated: no active books = no
            query/sim) and publishes deduped eta.update SSE (queue_seconds is null when
            idle); ETASnapshot/ETASeconds feed the books API. Progress reporting is
            display-only and resume-aware (a resumable stage's FIRST report is the
            already-complete baseline; skipped units never tick). M7: auto-purge -
            a book advancing to done reclaims its scratch in-line (the worker still
            holds the inflight slot; accounting runs under context.WithoutCancel so
            a shutdown-timed purge can't leave a stale gauge) and an async,
            WaitGroup-tracked startup GC purges done-with-scratch books after
            Reconcile (per-book reservation so a concurrent Delete sees busy); both
            gated by the autoPurge constructor param (from contribution.auto_purge).
            Reliability round: Retry's core was extracted into readmit(), shared by
            manual Retry, the contrib poller, and the new autoReadmitDue pass (each
            dispatch tick re-admits books parked agent_unavailable/agent_rate_limited
            whose retry_at is due, publishing a durable stage.note). bridge#65: readmit
            and supervisor supersede_rerun write the status FIRST, conditionally on the
            status and error read (ClearBookStatusIf; a pause written back as it is),
            then supersede, drop sentinels and audit files or move the state back, so a
            Cancel winning the race leaves the book wholly as it was; a change that
            fails after its status write puts the read status back (restoreStatus).
            holdDispatch keeps the dispatch loop off the book meanwhile (no stage starts
            between the status clear and the sentinel's removal, which would replay
            the sentinel), and dispatchableLocked keeps it out of a pass that read its
            books before the release (beginPass marks where a pass reads). Cancel
            takes the same hold around its write, so a pass that read the book before
            the cancel starts no stage on it after cancelInflight found none to stop;
            supersede_rerun cancels the stage worker and waits for it to return
            (awaitWorker, at most workerExitWait) before its status write, so a
            sentinel the stage wrote as the cancel landed is dropped too, never
            replayed, and the wait is never under the publish lock the worker's own
            publish takes; it then reads the book again and refuses one the stopped
            stage moved on to Ready, as at the read. A crash
            between the two writes replays the stage's outcome at the restart (a
            round-cap park parks again). RetryAsRead(b) is Retry for a book the caller
            read (generate's Retry): it re-admits only while the book still has b's
            status and error (the contrib poller's Readmit too). CancelStored(db, id)
            is Cancel's store write alone, for a caller with no scheduler running;
            CancelUnlessFollowed(id, g) and CancelStoredUnlessFollowed(db, id, g) are
            the two written only while a store.StopGuard holds
            (SetBookStatusUnlessFollowed, store.ErrFollowed otherwise) and the book is
            still as read (store.ErrSettled when a stage failed it or it finished
            since: its own error stays; a park since is read again and cancelled):
            generate's job
            ends, its Abandon before the engine starts included. Every change the
            engine makes to a book's state or status (the scheduler's, a rewind
            included, generate's continues and the contrib service's park-message
            writes) publishes book.state through publishStored; CancelStored (no
            engine) publishes nothing. publishStored is the book read as stored and
            published under that book's own lock (lockPublish), so its events go out
            in the order of their reads and the last carries the latest write (a
            cancel's event never lands after the re-admit that followed it, an
            advance never shows a pause that landed first as running). readmit and
            supersede_rerun hold that lock from their status clear to their publish,
            so one book's re-admits and rewinds run one at a time: a failed one puts
            its status back (restoreStatus) before any later status clear (a Retry, a
            Resume, the supervisor's terminate_requeue, or generate's continue of the
            stopped run, ContinueStored: each clear written and published under the
            lock, the scheduler's own through clearStatusAsRead) clears anything. A
            publish whose read fails logs nothing for a deleted book or a closed store
            (store.DB.Closed, the shutdown) and warns only for the first other
            failure, Debug after, until a read succeeds again. No page reads
            book.state live today (no Hub.Subscribe caller, no SSE route): the hub's
            ring and the durable event log (the supervisor's ListEvents) do.
            The contrib service publishes through PublishStored. Pause and Resume write
            only over the status read (store.ErrStatusChanged when it moved; a Pause
            finding the book paused by another is a no-op). A start's reconcileBook
            rewinds by the state alone (SetBookPipelineState), and a pass moves a
            book on from a waypoint the same way (advanceWaypoint), so neither writes
            the status it read back over such a cancel; a stage's own park or failure
            (setStatus) is written only over the status read, never over a cancel.
            ReadmitParked stops at its context's end. readmit supersedes
            the CURRENT stage's successes ONLY for the round-cap park codes
            (qa_no_converge, fix_loop_exhausted - the latter also superseding fixing +
            wiping the audit trajectory files) so an availability park never destroys a
            loop's round history; parks with a plain code just clear status.
            ParkError.Cause carries the error behind a park (contrib_unavailable's
            credential error) for a caller that words the park (the share job); it is
            deliberately no Unwrap, since runStage's errors.Is(err, context.Canceled)
            would see through a park and a cancel sets no status. Timed parks
            come from ParkError.RetryAfter (ParkWithCodeAfter): the rate-limit park uses
            the parsed reset + 2min (agent.ParseResetTime - epoch accepted only within
            (now, now+48h]; clock form host-local by documented assumption) floored at
            now+5min, else a 30min fallback; the mid-run transient NotAvailable park
            uses now+10min; the PREFLIGHT no-backend park carries NO retry_at (human
            only, so an unconfigured daemon parks once instead of churning). retry_at
            rides bookView and the book.state SSE frame (the web patch clears it when
            absent); pre-migration parks (retry_at '') never auto-readmit.
            bridge#25: autoReadmitCodes adds contrib_unavailable, whose park carries a
            retry_at only for a sign-in whose refresh failed (no credential at all waits
            for a sign-in). v2.7.0 adds share_unconfirmed (a minute's retry_at).
            Phase 1a: autoReadmitCodes adds agent_credential_refused (looked at again
            every 30 min in case the credential was replaced) and budget_exceeded
            (the monthly park's retry_at is the 1st; the per-book park has none, so it
            waits for a raised cap and the restart that applies it) - ONLY a park
            carrying a retry_at is ever re-admitted by the timed self-resume. Bridge
            2b: restartReadmitCodes (the parks a daemon start re-admits once) add
            budget_exceeded, since a cap
            raised in config.yaml or the environment applies at the start, unless the
            executor's budget preflight gives the park back as it is (budgetParkHolds:
            the optional budgetChecker, pipeline Executor.BudgetPark, parks it with the
            same reason), which stays: no stage re-run, no job reported running in
            between. A book a changed cap still leaves over its budget parks again in
            runAgent's budget preflight, before any spend (pipeline
            TestRestartReadmitsABudgetParkThatParksAgainBeforeSpending). IsCancelled(b) tells Cancel's failure from a stage's by its
            reason (cancelledReason "cancelled by user"; the status enum has no
            cancelled state). runStage closes a run on ANY error once the worker ctx
            ended (a killed ffmpeg is "signal: killed", not ctx.Err()): whoever
            cancelled set the status already. lockHolders/seriesLockOwners pass the
            status to state.HoldsSeriesLock (a failed predecessor frees its series).
            Phase 1b: ReadmitParked(msg, code) re-admits every book parked with code
            (store.ListBooksParkedWith) through readmit: the Bridge's asr_worker_waiting.
            SetAgentCapacity(n) changes the agent lane's book capacity (atomic,
            clamped to 1, notifies on a change) while it runs: the Bridge follows the
            agent container's slots.
            Phase 1c: reconcileBook skips a succeeded stage the state machine doesn't
            know (the description step's "describing": no sentinel, state.Order 0,
            so it would rewind a contributing-parked book to a state nothing runs).
            Hold(id) (release, ok) is PurgeScratch's reservation for work outside the
            stages (the Bridge's description step, its transcript purges): no stage
            dispatched, Delete/PurgeScratch busy, the re-admits and startup GC skip
            it, a supervisor terminate finds no worker; ok false when busy already;
            release is idempotent. runStage numbers a run store.NextStageAttempt.
            Phase 1d: StageResult.Windowed (asr) rides the sentinel into
            Outcome; advance fills Outcome.Goal from books.goal, and the ETA input
            carries it (eta.Book.Goal) as it is. A goal-chapters book reaching done is auto-purged like
            any other (its chapter FLACs go; a continue re-splits).
            Perf quick wins (2026-10): the dispatch pass reads dispatchBooks, the
            unfinished books in full (store.ListUnfinishedBooks: all but state done
            with no status) and, apart from them, the finished books of a series
            that still has an unfinished volume as []state.SeriesQueueItem
            (ListFinishedSeriesBooks, its series trimmed of exactly what
            strings.TrimSpace trims, bridge#31), since a finished volume still
            counts in the series breadth ranks (asrBreadthRanks, eta.QueueETA's
            finished); the ETA progress read is ListUnfinishedProgress.
            The two reads are two statements, so dropFinished keeps a book that
            reached done between them once, as its finished identity.
            A book that leaves done is read in full at the next pass. Reconcile,
            the startup GC and the restart re-admit still read every book.
  supervisor/ the health-tick babysitter (config supervisor.*): classifies incidents
            over book/stage-run snapshots (deterministic classifiers + optional
            model-assisted lane), decides bounded recovery actions, and applies them
            through the scheduler seam. Three invariants are load-bearing (all fixed
            after live park/readmit ping-pongs): (1) the parked-recovery
            FINGERPRINT is stationary - derived from park code + stage + the latest
            non-superseded stage-run error, never from book.Error, which every
            park_escalate rewrites (state.SupervisorMessagePrefix prose is stripped);
            (2) a durable cross-Kind AUTO-RECOVERY CAP: at most MaxAttempts automatic
            retry/readmit/supersede_rerun/requeue/fallback_backend actions per book
            per rolling 24h (store.CountAutoRecoveriesSince; terminate_requeue is
            deliberately excluded as restart hygiene), enforced on BOTH the
            deterministic and the model-assisted lanes - past the cap the decision
            converts to park_escalate + approval_required (human review); (3) the
            AttemptGrowthFactor checks compare against a stage's HIGH-WATER MARK over
            all its successful attempts (priorSuccessBaseline - max duration/tokens/
            cost, cost only across attempts of the same comparableCost kind), never
            whichever attempt happened to finish last, AND the duration check stays
            silent below the absolute minGrowthElapsed (20min) floor. An agent stage's
            duration tracks the work it was handed - a fixing round carrying three
            blockers legitimately runs several times longer than one carrying a small
            edit - so a loop stage's recent short round is an arbitrary sample, not a
            budget. Without both guards a healthy 3m13s fixing run was stopped
            (stop_budget) against a 62s predecessor at 1.8% of MaxStageDuration, and
            the resulting park then spent the book's whole auto-recovery budget.
            Post-M9 round: a dead recorded process is classified missing only past
            processExitGrace (90s - it is measured against a stage-run heartbeat
            refreshed on a 60s cadence, so the grace must exceed that cadence plus
            the runner's 5s pipe-wait; a 15s draft failed for ~75% of child exits)
            from the freshest heartbeat/start - the child's exit and the runner's
            durable process_active clear are sampled independently, and the gap
            between them read as a disappeared worker on a successfully completing
            stage; and collectArtifactStatuses trusts an OPEN stage run over the
            stale book snapshot (the scheduler can advance the state between the
            two reads), so an intentionally absent sentinel for an in-flight rerun
            is not reported broken. The tick reads only the unfinished books
            (ListUnfinishedBooks, StageRunsUnfinished, ListUnfinishedProgress; perf
            quick wins 2026-10): a finished book (done, no status) can raise only a
            protected artifact incident no action may apply to, and reading it cost a
            sentinel read and artifact stats per finished stage every 30 s, forever;
            one that leaves done is read from the next tick, and a done book with a
            status still is. collectArtifactStatuses keeps its done+splitting skip
            for the confirmation's fresh read. The batch reads predate
            the pass's own per-book filesystem work, so that classification is only a
            CHEAP FILTER: every incident is confirmed by re-reading just that book
            (GetBook + ListStageRuns), rebuilding its snapshot through the shared
            buildSnapshot, and re-CLASSIFYING before any recovery is recorded. One
            invariant for every incident kind, so protection rules stay owned solely
            by Classify and the acting layer holds no per-kind freshness patch; a
            book deleted mid-pass is skipped, never a failed tick. That re-read makes
            a book's runs NEWER than the tick's single runtime occupancy sample, so
            passReads carries the moment that sample was stamped and Classify ignores
            an open run admitted no earlier than it (admittedAfterRuntimeSample, an
            INCLUSIVE boundary - the wall clock is microsecond-granular): the
            scheduler registers a worker in-flight BEFORE it opens the run row, so a
            book dispatched mid-pass would otherwise be terminate_requeued as an
            orphan. The occupancy/invocation/progress figures themselves stay as of
            the prologue by design; they are what the sample timestamp qualifies.
            classifyFailures reads only a failed or parked book's last failed run:
            every scheduler failure path sets one of the two, so any other book was
            re-admitted since (perhaps then paused) and waits for its next attempt.
            A cancelled book (scheduler.IsCancelled) is skipped as well: Cancel fails
            a book without a run of its own, so one cancelled while it waited still
            has that answered failure as its last run.
            Spike 1 (2026-10-16): after a refused credential was replaced, the books
            re-admitted but waiting for an agent slot were escalated from their old
            401 (authentication_failure -> park_escalate) and needed a human Retry.
            On the Bridge (app/engine.go) only the deterministic lane runs (config
            forces model-assisted and backend failover off), automatic actions are on
            by default, and the Apply hook (supervisorApply) refuses three things: a
            fallback_backend (there is none), a stop_budget on an ASR-lane stage (asr
            and retranscribing bound themselves chapter by chapter; a whole-stage
            time limit would stop a long CPU transcription again and again), and any
            action on a book no open sidecars.generate job follows
            (store.GenerateBookFollowed: it would run, and spend, for nobody).
            Phase 1c: engineRuns drops the runs of a stage outside the state machine
            (the description step's "describing") at the run reads (engineRunsAll for
            the tick, engineRunsOf for the confirmation and Ask; the input slice back
            as it is when nothing is dropped): an open one has no scheduler worker
            and a done one no sentinel, so they read as a missing process or a
            broken artifact on a finished book.
            Phase 1d: chapters_not_detected is decided like markers_not_confident (a
            person's call: park_escalate for approval, never an automatic retry).
            bridge#24: classifyError reads 401, 429 and 503 only as status codes an
            error states (statusPatterns: after status, status code, HTTP[/1.1],
            error[_code] or code, `"status":429` included), never bare digits, which
            work-dir names, file names and counts carry; its phrases still come
            first (agent's own "refused the credential" among them). handleIncident
            records no row for an observe decision left for approval on a
            SELF-RESUMING park (Incident.SelfResuming: the book carries a retry_at,
            so the scheduler's timer re-admits it) when the book's newest supervisor
            run is that same observation of the same incident family
            (unchangedObservation: its incidentKey under that run's stage run; kind,
            book, stage and fingerprint, any stage run), so a park that resumes
            itself every 30 minutes and parks again the same way (a refused
            credential) is recorded once, not once per resume. A park only a person
            or a restart lifts (no retry_at) is recorded each time it comes back: a
            Retry records no supervisor run, and the park after it is news.
            v2.7.0 (bridge#24): statusPatterns also read a reply's status after
            returned, responded [with] or answered when the number ends the clause
            (punctuation, the end, or the status's reason phrase: "returned 429
            characters" is nothing), and a bracketed status after failed, error,
            refused, denied or rejected ("request failed (429)"), never a bracketed
            number alone. The scheduler's park_escalate on a book already parked
            keeps the park's own message (for people) and logs the diagnosis.
            bridge#37: SupervisorApply never acts on a cancelled book, and every
            status write it makes (readmit, terminate_requeue, supersede_rerun,
            stop_budget, park_escalate) holds only while the row still has the
            status and error of its read (store.SetBookStatusIf), so a Cancel
            landing in between is never cleared nor parked over.
  metaops/  meta.audiosilo.app client (coverage/lookup, capped 1h TTL caches,
            graceful degrade) + the PathAllowed/AllowedPath containment checks
            (Phase 1a passes the mapped mounts as the roots). librivox.go (LibriVox
            L6): LibrivoxAudiobook (the LibriVox-shaped feed, one project with
            extended=1&coverart=1; LibriVox's string ids, nullable coverart_jpg,
            ArchiveID from url_iarchive) and LibrivoxWork (works/{id}: title,
            author names, each recording's librivox_id and archive_id), uncached,
            with ErrDisabled / ErrNotFound / ErrUnavailable apart, and (bridge#69)
            ErrRefused for a permanent 4xx (any but 404, 408, 425, 429) from
            readJSON; getJSON's other callers still read a refusal as
            unavailable (ok=false, never cached as a miss). The coverage paths
            tell the two apart for a caller that waits on no answer (the
            contributing stage's lookup park): CoverageForWork's error wraps its
            cause (ErrUnavailable or ErrRefused), and CoverageFor sets
            Coverage.Refused beside Available false. glossary.go adds
            SeriesGlossary (work -> its series -> the OTHER volumes' contributed
            character names/aliases, <= 12 siblings, own TTL caches), the canonical
            spelling evidence the spelling stage checks a transcript against; it
            EXCLUDES the book's own sidecar (a book checked against itself makes its
            mistakes self-attesting) and drops descriptive placeholder labels ("The
            missing young gnoll child") since those are prose, not spellings. Every
            no-data path (disabled client, no series, outage, uncontributed
            siblings) returns an empty glossary and a NIL error - a metadata outage
            must never park a book. "Its series" for works/{id} is readingSeries'
            choice in coverage.go (the first membership with no `ordering_of`, else
            the first), read by Coverage.Series, the predecessor search and the
            glossary cut; a search card's series arrives already chosen by metaserve
            under the same rule. Coverage resolves
            asin -> isbn -> a fuzzy title-search fallback scored by
            audiosilo-server's pure-stdlib pkg/match (Coverage carries matched_by
            "asin"|"isbn"|"search"|"manual" + work_title provenance). The search
            fallback walks the ladder.go RETRIEVAL LADDER: over a real 1147-book
            library the dominant failure was retrieval, not scoring - a decorated
            shelf title ("Supermage : Rise To Omniscience, Book 1", "Halo:
            Primordium (Unabridged)", "Artemis Fowl 4 - The Opal Deception")
            retrieves NOTHING even when the work is indexed under a clean title. The
            ladder is 9 ordered, de-duplicated query shapes (raw title, punctuation-
            normalized, CleanTitle, pre-subtitle, post-separator tail, bare trailing
            volume stripped, title+author, folder leaf, parent folder), the raw title
            FIRST and ALWAYS (the minimum query length is a floor on the DERIVED
            rungs only - a book called "It" must still search something) and an early
            exit at the first rung match.Best accepts, so a book that already
            resolved still costs one request. Each rung carries its own matchTitle,
            and the de-duplication key is the WHOLE step: rung 5 and rung 8 can send
            the same query scored against different titles, and dropping the second
            deletes the leaf-scored variant that is the point of the rung. The FOLDER
            LEAF rung queries the tail behind a shelf prefix ("RO07 - Sandqueen") or
            else the whole leaf name, and is SCORED against that leaf only when the
            tag title does not contradict it (empty, spells the leaf out, or is a
            bare shortcode with no real word - leafScorable); a mis-shelved folder
            naming another book by the same author otherwise mints a confident match,
            and a search verdict becomes books.work_id, which the contributing stage
            attaches sidecars to. A wider query also retrieves the right SERIES and
            the wrong volume - titleTokens drops pure numbers, so book 1's card is a
            perfect title match for "The Wandering Inn - 7" - so an accept is VETOED
            when the card's series position disagrees with the volume the book claims
            (its series-position tag, else a trailing number or "Book N" marker in the
            title), or when the accepting rung dropped a number the scored title
            carried and the card states no position at all; the walk then continues.
            NARRATOR EVIDENCE is not a second pass: the book's narrators ride the
            match.Query and each card's ride its match.Book, and pkg/match's person
            gate accepts author<->author, query-author<->card-narrator and
            query-narrator<->card-author in ONE Best call (a shelf routinely credits
            the narrator as the author). Coverage.ApplyContributed is
            the read-time repair of a FROZEN verdict: it patches a KNOWN verdict
            additively with what this Bridge has since contributed, and ONLY when the
            book's work_id agrees with the verdict's. (sidecars' folder-scan job
            manager, candidate overrides and library sightings were not imported.)
            v2.8.0 21c (carryover.go): EarlierVolumes(work, series, limit) walks the work's
            membership named series (seriesNamed: match.NormalizeSeries, as the import
            compares series names; readingSeries among several so named; none is
            inSeries=false, nothing walked) backwards from it, nearest first, at most limit
            volumes, and stops after the first with community characters or recaps; the ones
            without are kept (HasSidecars false) so the pipeline can place its own
            predecessor among them. The spoiler bound is the position, not the listing order
            (metaserve sorts by a position's numeric start): only a member whose span ends
            before the work's own position starts is walked (positionSpan: "3", "2.5",
            "1-3.5"), so an omnibus reaching the work, a same-position copy and a member
            with no number are never read, and a work with no numeric position of its own
            has nothing earlier. ok=false is any read that failed (never cached); a disabled
            client, no series, a work the listing doesn't name or a first volume are a
            settled none. It and SeriesGlossary place the work in its listing through one
            walk (locate: the members, the work's index under its asked or live id; the
            glossary picks readingSeries, findInSeries, as it has no book series to match);
            the listing (seriesWorks) now decodes each member's position.
            CarryoverSidecars(work) is an uncached full read of the one volume
            chosen (workPayload decodes role, description, typed recaps and
            recap_summary; workDetail still caches names and presence only).
            CarryoverBudget (the glossary's 60 s) is the caller's bound over both.
            Deps: stdlib
            HTTP + the meta module + audiosilo-server/pkg/match + source (ParsePosition).
  events/   SSE hub: Publish -> monotonic-id fan-out, ring-buffer replay from
            Last-Event-ID, ephemeral heartbeats, slow-subscriber eviction, optional
            durable-sink persister (feeds store.events)
  link/     the client of the server's Bridge routes (pairing exchange, heartbeat,
            long-poll claim narrowed by ?kind= to the kinds with room, always with
            share_off=1 (this Bridge honours a job's share_off, so the server hands it
            a generate-and-share job while its Contributions module is off; an older
            server ignores it; Job.ShareOff on the claim and update answers), job updates,
            a book's files, targeted rescan). Client.WithServerID: a copy that knows
            the id of the server it reaches (ServerID; the app's Conn sets it from
            the pairing), which the job runner's one rule reads. ServerInfo (public GET
            /api/v1/server): server_id (a pairing stored without one learns it) and
            capabilities.audible (*bool, nil when absent), which the Accounts tab's
            notice reads (bridge#158). DeleteAudibleAccount acknowledges a 2xx or the
            server's JSON 404 unknown_account only. Phase 2c-1: Library.Kind (missing
            means books), Marker (no_marker -> ErrNoMarker), RescanPodcast
            (path and episode count). Every request sends X-AudioSilo-Client:
            "AudioSilo Bridge/<version> (<os>)", inside the server's auth.ParseClient
            grammar (a test holds the regex). Wire types mirror the server's
            internal/bridge BY HAND (no codegen): a change there is a change here,
            with a test on both sides. Answers map to ErrUnauthorized (401: the token
            was revoked), ErrNotHeld (409 not_held/finished; ErrCancelledHere, still
            ErrNotHeld, for a not_held with reason "cancelled", bridge#35: the job was
            cancelled after this claim took it, by an admin (parked or working), by
            the server itself, by a move of its book, or its lease ran out after a
            cancel was asked), ErrNoHeartbeat,
            ErrNoBook, ErrNotIndexable (a rescan's 404 not_indexable), else *APIError. HTML proxy pages never become error messages.
            RetryAfter carries a 429's
            Retry-After as read by timeutil.RetryAfter (a date against the
            answer's Date), capped at a day; RetryAfterSet
            distinguishes a valid zero wait from a missing or invalid header;
            Transient is the status rule a retry goes by: a 5xx, a 408 or a 429
            may be answered differently if asked again, any other status not
            (jobs' report retry, mapping.BookReadSettled).
            Job.LeaseExpiry is lease_until on the Bridge's clock: the time it leaves
            after the answer's Date, counted from when the answer was read (claim
            and PATCH answers note both, unexported, never on the wire), so a
            Bridge clock ahead or behind keeps the whole lease (bridge#156). Date
            is whole seconds rounded down: within dateSlack (2 s) behind the
            Bridge's clock, and with no Date, lease_until is taken as sent;
            read against a Date, the time left counts from a second after it
            (the latest the answer can have been made), so the rounding never
            stretches the lease past the server's.
            Backoff.Do handles a 429 before it reaches a job. A required job
            request retries until 10 s before the lease expiry known at its
            first refusal. It honors Retry-After within that budget, including
            waits over a minute, and gives up at once when the next ask would
            fall past it. An explicit zero asks again at once the first time;
            inside the budget a wait under a second (a zero, or a date read on
            the Bridge's clock for an answer with no Date) after another 429 in
            a row waits zeroFloor (1 s), so a server answering zero is never
            asked in a tight loop
            (bridge#156; outside it Tries bounds the asks).
            RescanWait is the Audible import's and the LibriVox fetch's wait
            between rescans: attempt x 5 s, or a 5xx's longer Retry-After (a
            share_not_answering 503's 30 s), at most a minute and inside a known
            lease budget. A lease expiry
            already past at the first refusal (a lapsed lease, or, for one read
            from an answer with no Date, the Bridge's clock ahead of the
            server's) leaves the default. Outside a known
            lease the default is 3 attempts
            with waits capped at 60 s. A missing or invalid header starts at
            0.5 to 1 s and doubles with jitter. Cancellation interrupts the
            wait. Each attempt rebuilds the JSON body and gets its own HTTP
            timeout (a claim's wait plus 15 s).
            The limiter refuses the request before the route acts, including
            pairing, claiming a job and posting listening events. An exhausted
            limit wraps the last APIError, which RateLimited recognizes.
            Server-queued handlers get the last error with its original wording.
            Episode rescans, a poll's show rescan and Audible enrichment use
            Backoff.Do with their own budgets. Only the outer call waits or
            retries. A call a person waits for on the page (Pair,
            Client.Prompt: the Accounts tab's people read) waits at most 10 s
            per 429 and answers a longer
            Retry-After (a pairing lockout's) at once, inside the page's 60 s
            write timeout. The pairing page shows when to try again (a minute
            with no valid Retry-After), and so does the Accounts tab for a 429
            on its people read or an account's map (app.retryWhen, bridge#156);
            a sign-in's finish says to open the Amazon sign-in again after the
            wait (app.finishError: a finish spends its sign-in).
            Backoff.Wait also supplies the mapping check's hold duration.
            A 2xx it can't use (not the JSON expected, a pairing with no token)
            is ErrUnusableAnswer (bridge#28), worded as its cause, which the
            page's pairing error keys on rather than on what's left over.
            Phase 1a: Paired carries
            the server's server_id (the job runner's server identity); the book
            lookup's answer carries a `book` block (BookInfo: title, authors and
            narrators as credits, series, series_index, asin, isbn, duration, and the
            work_id of the server's metadata cache) when a path was asked for, never
            on the sample-book answer; the heartbeat's Status carries
            estimates.sidecars (SidecarEstimates: asr_seconds_per_audio_hour,
            agent_usd_per_audio_hour / agent_usd_per_ebook (null until a finished book
            gives one), samples, agent_backend, agent_ready, subscription,
            monthly_budget_usd, month_spent_usd and can_contribute; omitted until the
            engine has started); RescanAttachments(library, path) is POST
            /bridge/rescan with mode "attachments" (the book's .audiosilo/ only, never
            its audio), answering which of characters/recaps/description (Phase 1c;
            false from an older server)/chapters (Phase 1d, likewise)/bridge are
            indexed; and
            a job update's answer carries the job's current path, which the server
            moves with its book.
            Phase 2b: Status.Setup (the setup checklist, plan D1) is sent ONLY
            after a reply's StatusReply.Accepts lists "setup" (Accepting; an older
            server would refuse an unknown field); app kicks a beat when it first
            appears, resends without it on a 400, then ignores accepts for it for an
            hour, and resets that on every pair or unpair.
            The optional internet_reachable boolean follows the same negotiation,
            each field with its own hour (bridge#170): the server's 400 doesn't name
            the field, so with both sent the beat goes again without setup, then
            without internet_reachable, then plain (dropOptional); a refused setup
            block never stops the connectivity report. Only a beat that goes
            through names a field refused and starts its hour: a non-400 on a
            retry before the plain beat turns nothing off, and when the plain beat
            fails too (a bad core field, a fault) the beats go plain until a reply
            accepts the fields again, with no hour held.
            Phase 3d-1: readalong_narration (true) is the third optional field
            (AcceptReadalongNarration), dropped and held off the same way; its first
            acceptance sends the transcripts list. PutTranscripts is PUT
            /bridge/transcripts {"books":[{library_id, path, until}]}, a full
            replace (empty list, never null). BookInfo.ReadalongFromNarration and
            Chapters [{title, start}], Ebook.Source ("transcript": FromNarration,
            the generated EPUB) and Attachments.NarrationEbook mirror the server.
            app/transcripts.go sends it: one in flight, a 2 s settle, only once
            the server accepted the field; a send that failed for a reason other
            than a 400 or a proxy's 413 (the same list is refused again: it waits
            for the next change) goes again at the next beat that goes through.
            v2.8.0 21c: Flags ([]string, "flags", AcceptFlags) is the fourth
            optional field, one generic list for abilities that need no block of
            their own, negotiated, dropped (after readalong_narration, alone first)
            and held off for its own hour the same way (app: acceptsFlags,
            flagsRefusedAt). app's heartbeatFlags sends FlagCarryoverCommunity
            ("carryover_community") while metadata.base_url is set (no client, no
            community carryover, so the console keeps its warning); the server
            keeps the flags it knows and lists the feature only with
            sidecars.generate. An older server never accepts "flags".
            Podcast and LibriVox public dials supply evidence. A failed connection
            or DNS lookup triggers an independent public TCP check on the next beat
            (connectivity.go: the configured metadata host and archive.org side by
            side, two seconds, no request sent).
            While offline the Bridge checks again even if no feed poll is due.
            FitLibraries (server#445): a heartbeat refused for its size whose
            library list doesn't fit an older server's bounds (LegacyStatusBytes
            64 KiB, LegacyStatusLibraries 512) goes again at once cut to fit, the
            writable then mapped mappings kept first, so the reply still teaches
            the Bridge the server's libraries (it only learns them from a reply);
            a list no cut can fit (room for none of its mappings) is left whole,
            never sent empty. SizeRefusal says which refusals are the size's, by
            the answer: a 413, a 400 with code too_large (no server sends it on
            this route yet), a 400 "too many libraries" (the older server's list
            bound, no code), or a 400 "invalid status" (a body the server couldn't
            read: over its byte bound, but also an unknown field, so it counts
            only for a body over 64 KiB); any other 400 leaves the list whole and
            goes to the optional fields (dropOptional).
            app sends the cut list for an hour, then the whole list again, logs
            the cut once per link, and resets on every pair or unpair. Tried
            before an optional field is dropped; a cut list that only went
            through once an optional field went too isn't kept (the size isn't
            known to be why: the next beat sends the whole list).
            Phase 2c-2a mirrors PodcastRetention and CheckPodcastRetention.
            Phase 2c-2b: Heartbeat records claim_min_priority per Client;
            SupportsClaimMinPriority and ClaimMinPriority expose the negotiated
            int32 filter. Ordinary Claim never sends it. Missing accepts disables
            the option, unknown reply keys are tolerated, and a new Client starts
            unnegotiated. WithdrawClaimMinPriority clears it after an ignored
            filter or pairing change; a later heartbeat must advertise it again,
            one sent after the withdrawal (a generation: a reply to a heartbeat that
            was out when it came is not recorded, bridge#13).
            Deletion snapshots require all protocol fields, tolerate new keys,
            and expose no listener identities.
            Phase 3c-1: BookFile.Duration (the server's indexed seconds; a single-file
            book's is the book's), BookInfo.Ebook {path, size} (the server's pick of the
            book's ebook, omitted when none) and Attachments.Readalong (the rescan read
            readalong.json).
            Phase 4a: LibraryBook / SeriesRef / LibraryBooks mirror the paged listing
            GET /bridge/libraries/{id}/books?after=&limit= (credits split, every series
            with its position as a string, next "" on the last page; the server sends
            null). audible.go mirrors the rest of the server's handlers_audible.go:
            Users (GET /bridge/users: enabled adults and admins, no email),
            PutAudibleAccount / DeleteAudibleAccount (PUT/DELETE
            /bridge/audible/accounts/{account}; the delete is 204 known or not,
            and the link takes any 2xx or a 404 as done, a cut-short body too,
            and keeps any other answer's HTTP status as an APIError, bridge#40;
            AudibleAccountInput sends no sync, the console's alone since 4c, bridge#50),
            RejectedAudibleTitles (GET .../titles, the account's titles marked
            Not this book as {asin, rejected}, paged by ASIN before matching;
            an older server's 405 on the first page reads as none, 404
            unknown_account -> ErrUnknownAccount, any other 404 an error: a
            proxy before a restarting server says it too),
            PutAudibleTitles (<= MaxAudibleTitles 500 per call, poll_id + final; a
            nil list sent as []; 404 unknown_account -> ErrUnknownAccount; each
            AudibleTitle also carries contested_path (omitempty) and planned
            (AudiblePlan {library_id, path, file, kind, siblings, state, conflict,
            template, series_elsewhere (omitempty, bridge#67: an old server
            refuses a call carrying it, 400, and audiblejob sends that call
            again without it, the poll's later calls too)}, null when matched; the Plan*/Conflict*
            constants), 4b owner fixes, unreleased on both sides so no capability gate),
            LibraryBooks (limit <= MaxLibraryBooks 500; a refused after -> ErrBadCursor, as the
            feed's since, bridge#50) and Enrich (PUT
            .../enrichment?path= {"asin"}: 409 asin_set -> ErrASINSet, any 404 ->
            ErrNoBook). The server decodes titles and accounts strictly: send only
            the Wire block's fields. Phase 4c, audiblesync.go: AudibleSyncParams/Title (audible.sync's
            server-built params), PostAudibleListening (POST .../listening {sent_at, events}: a listen of
            no length or a finish, answered {server_time, results, progress}) and AudibleProgress (GET
            /bridge/progress?account=&since=&limit=&refuse_stale=1 -> {rows, next, more, server_time}: next opaque
            and kept between polls, server_time absent before server 2.7.0; refuse_stale=1 says this Bridge
            handles a refused stale cursor, so a 2.7.0 server refuses one from another feed or past the end,
            answering it as before 2.7.0 to a Bridge without the flag, v0.6.0, which would retry it for ever); 403 sync_off -> ErrSyncOff, 403 user_unavailable -> ErrUserUnavailable, a 400
            invalid_cursor on a sent since -> ErrBadCursor (a server before 2.7.0: invalid_request with
            the message "...: bad cursor"; any other 400 stays the APIError, bridge#50), a 404 for a missing route (code not_found,
            or none) -> ErrNoAudibleSync (a server before 2.6.0; a 404 with any other code stays
            the APIError, bridge#50; a proxy's bare 404 while the server restarts reads the same,
            so the push waits for a second one in a row, bridge#79).
  mapping/  where the Bridge sees each library, CHECKED (decision 13): Check stats the
            server's sample book's files through the mount (SafeJoin: no absolute,
            "..", NUL; a backslash is a name character except on Windows) and
            compares SIZES (the only thing that catches a stale copy, spike 3), and
            only then probes writability with an exclusive dot-named probe file (a
            crash leaves nothing the server's scan walks). A library with no indexed
            book is never mapped by its files: with nothing to compare, a wrong mount
            would look right and a later write job would land in the wrong folder.
            An empty books library is proven as a podcast library is: the Bridge
            writes .audiosilo/library.json (or keeps the one naming its ID) and
            maps it once the server reads the nonce back from its own copy; an
            unverified marker it wrote is removed. Nothing else writes a books
            library's marker. A share unmounted on a host the server shares still
            maps its bare mount point, the trade podcasts already make.
            BookReadSettled is the rule verify's and generate's book reads retry
            by: settled is no such book or an answer that isn't a refused token
            or link's APIError.Transient (asking again won't change it);
            BookReadBudget (2 min) is how long a read is asked again where it
            gives up at all (verify's every retry, generate's unusable 2xx). Podcast
            libraries use CheckPodcast instead: a root .audiosilo/library.json
            marker (version, matching library id, random nonce) is read back by
            the server. Symlinked marker folders/files and invalid markers are
            refused; a newly created marker is removed after a failed check. A
            marker naming another library is refused while the server lists that
            library, and replaced once it doesn't (the library was deleted, or
            the folder added again under a new id). Missing marker/nonce mismatch is definitive;
            network/401/503/unexpected errors say verification failed and keep
            existing markers. Only artifacts created by that check are removed.
            Registry dispatches by the heartbeat's kind and holds the
            server's libraries from the last heartbeat and each check; Check(ids...)
            checks some or all, one library at a time, and never overlaps itself: a
            check asked for while one runs is done right after it by that call, with
            the NEWEST caller's link (after a re-pair the old one is revoked), so a
            mapping edited mid-check is never missed; that queued Check returns false
            (its caller beats for nothing). Due is false while a check runs (it
            refreshes what is due): a heartbeat during a long check (spun-down disks)
            asking again and beating again was a tight loop of heartbeats. A mapping
            edit re-checks only its library (each check stats files and writes a
            probe). Status(id) is one library's last check (a write job needs it
            mapped AND writable at the mount it uses now: WritableAt, the rule
            generate, the Audible and LibriVox waits and both sweeps go by). A run asks for one
            library at a time, its server reads CheckSpacing (250 ms) apart (a
            library whose folder is missing asks nothing and waits for nothing).
            Check and CheckPodcast also return the server's failure when it gave
            no definite answer (not BookReadSettled: a 429, a 5xx, a 408, a
            refused token, a timeout, no answer); the Registry then keeps the
            library's last state at the same mount and flags it due again, but
            only while the folder still shows what that state's check found
            (proveKept: the book's folder or file, or the podcast marker, one
            stat bounded by LookTimeout, outside the lock): a share that
            isn't mounted leaves an empty folder, and a kept "mapped, writable"
            there would let LibriVox and Audible imports create folders on the
            bare mount point. A first check, one at a moved mount, and one whose
            folder doesn't show it (unproven; a book found at the mount itself
            never does) record the failure as UNKNOWN. A state stands KeptChecks
            (3) check intervals from the check that set it (the interval Due last
            took, the heartbeat's mapping.check_minutes) without an answered
            check, then is unknown too, keeping that check's time: marked by an
            unanswered check or by Due (every beat, a failed one too: a server
            limiting the checks limits the heartbeat as well, asking for no
            check then), and worked out again as Status, Unchecked and Entries
            read it (a state no check challenges, heartbeats failing from the
            start, ages all the same). Unknown is Status false, as before a
            first check: a write job waits (parks, retries) rather than failing,
            fails only on a standing "not mapped" (the server's answer, or a
            local failure), and LibriVox's "mapping gone" timer starts only on
            one. The page sees an unknown mapped state as not mapped (an unmapped
            one keeps its own reason) and Entry.Unknown badges it "Waiting for
            the server" ("Waiting for the folder" with slow_at); the heartbeat (Statuses) reports each state as recorded,
            not aged, since the server takes "not mapped" as definite (it refuses
            new write jobs and holds a podcast show's polls 30 min), and the jobs
            it queues wait here. Every look at a
            library's folder (its stat, the book files' stats, the write probe)
            is bounded by LookTimeout (5 s, fsutil.StatWithin and
            fsutil.LookWithin: one look per path out, a later one waits on it),
            and a podcast check waits that long for its whole look before the
            server's read (open, marker read, a stale marker's removal, write
            probe, marker write: lookPodcast), ONE change (fsutil.ChangeWithin,
            one per library and mount; a failed check's own undo of its marker
            is that change too, so a look meanwhile is slow rather than read a
            marker about to go). The look goes on past the check's wait and
            bounds itself (lookPace): each step by LookTimeout, the whole by
            LookCeiling (30 s); past either it ends as a timeout, what it made
            undone, never a definite problem. A whole look that answered late
            (a mount that is slow but working, about 18 round trips for a first
            marker) is KEPT with the marker it wrote for the library's next
            check (LookKeptFor, 3 min; podcastFound.kept), which takes it
            instead of looking again, first making sure the folder still shows
            the marker (a share unmounted in between: unknown, the server not
            asked), so such a mount is mapped one check later instead of never;
            a kept look no check came for is undone. A
            look past LookTimeout is UNKNOWN, never a definite answer (an Unraid
            array disk spinning up takes about 8 s): the check returns folderSlow
            as its unanswered error, and the Registry keeps the last state as
            for an unanswered check (same mount, proveKept, the KeptChecks cap;
            else the failure, unknown, whose reason says the folder is not
            answering; a podcast look that timed out goes on and writes a marker
            where it finds none, so the marker proveKept then sees keeps a state
            only while no marker write at that folder is unsettled, i.e. not yet
            removed again or read back by the server: markerWrites,
            folderSlow.wrote, never the look's own marker on a bare mount
            point), with Entry.SlowAt (slow_at; it and UnansweredAt are
            exclusive, the later stands) for the page's "The folder did not
            answer within 5 s" note. It neither ends the run nor sets the hold:
            the library is due again after LookAgain (1 min, result.slow;
            by LookAgain alone: no retry flag, and not by the kept state's age,
            often past the interval, or the run's beat would check again at once,
            a tight loop), and a run due only for slow folders checks just those
            (DueIDs; the heartbeat passes them to CheckMappings). A hung file stat
            ends the comparison; one after a file that answered with another size
            leaves the mismatch definite (CompareFiles' timeout is nil then).
            ProbeWritable and CompareFiles are bounded for their other callers
            too, and CompareFiles returns the stat's timeout as its fourth result:
            generate's prepare looks again every Poll (no park; a library
            mapped to another folder meanwhile ends the wait, errRemapped, and
            prepare goes on through the new mount once its check stands), verify retries
            within its book-read budget, podcastjob's beforeWrite probes again,
            so a slow folder never fails a job. A 429, a refused
            token or a request timeout ends the pass: the rest keep their state
            only as an unanswered check would (keepUnreached: same mount, the
            folder still showing it, else the failure); checks
            queued meanwhile are still made, as an edit after the run is, and end
            at their first 429.
            Due waits out a hold after such a run: the longest Retry-After of
            its failures (a zero one, or a past date, counts as none), else
            RetryFirst (1 min) doubling per such run in a row, at most RetryMax
            (30 min); a run the server answered ends it (one that asked nothing
            leaves it), and a failure without a Retry-After (a check made through
            the hold) never shortens it, nor counts toward the doubling. A kept state carries when the check left it in place
            (Entry.UnansweredAt, the page API's unanswered_at, null once a check
            is answered; never on the server's wire): the Libraries tab says the
            last check got no answer and the results are the earlier ones. Held
            is the hold and its failure, which CheckMappings logs. Only the
            heartbeat's periodic run waits for Due: a mapping edit, Check now and
            a changed library list check at once (the page's two on the Bridge's
            background context, so shutdown ends them). A check cut short by its
            context records nothing and holds nothing. Forget (linkChanged: a
            pair, an unpair, a refused token) drops the libraries, checks, hold
            and queued checks; a run of the old link still going records nothing
            more and holds nothing.
  jobs/     the generic runner. The claim and successful job reports supply
            lease_until for the handler's link requests, including ConfirmLease
            before publishing an episode or deleting one for retention: read as
            link.Job.LeaseExpiry (against the answer's Date, so clock skew keeps
            the whole lease), and only from the newest report's answer
            (Reporter.report numbers them; ConfirmLease reports beside the
            keepalive, so a park's answer coming back after a newer report renewed
            the lease, or a running one after a newer park's, is ignored, bridge#156;
            a running answer with no lease_until leaves the last).
            After a required request exhausts its 429
            retries, a server-queued job (its handler a ServerQueuedHandler:
            podcast, Audible and LibriVox kinds) reports failed with the
            handler's usual error. This closes the job so the
            server can schedule another. Admin-started jobs report
            needs_attention and ask the admin to cancel and queue the job
            again once the server is ready. A claim's idle pacing counts
            time already spent waiting.
            Phase 4b: CancelContext(parent) is a context
            whose cancel reads as an admin's cancel (Resumes false), for handler
            tests; Lost(ctx) says a job ended because the server no longer holds
            its claim (a lease that lapsed while the Bridge was down or cut off:
            the server may hand the same job out again), on the job's context and
            on the one Abandon gets (abandonFor carries the cause), so a handler
            keeps what the next claim can resume; LoseContext and AbandonContext
            make those contexts for handler tests. bridge#69: Reporter.Yield
            gives a running job's lane slot back while it waits on something
            outside the Bridge (opt-in; a Park alone keeps the slot, as
            TestLiveParkKeepsSlot pins): the run is then "yielded", counted in
            neither use nor waiting, so the lane claims another job; Reclaim
            queues it first in line (waiting) and waits for admission. release
            knows the yielded state, and Yield clears the run's stray mark (a
            stray holds its dispatcher for its first wait only, never for the
            wait in Reclaim); Yielded reports it, and HoldsSlot is false both
            while yielded and while Reclaim still waits (audible.import's
            account gate asks it of the holder) (a
            LocalReporter only records its Yield and Reclaim, for a handler's
            tests). librivox.fetch yields while parked. Phase 2c-2b: dispatch.go owns ordinary and
            reserved dispatchers. InteractiveHandler opts a kind into the reserved
            pool (1), claimed only with negotiated min_priority=100. Download is
            1 with negotiation, 2 without it; light=2 and pipeline=25 stay fixed.
            The reserve never borrows background work; ordinary workers accept
            every priority. Each outstanding claim reserves admission in all
            requested lanes and transfers its selected slot atomically to its run.
            Each dispatcher holds one long poll. When a lane the poll omitted
            frees, claimFreedLanes checks the available uncovered lanes with
            wait=0, one request at a time. It drains matching jobs and remembers
            an empty answer until eligibility changes, the long poll returns or
            its recheck (recheckEvery, 4 s, at most maxRechecks, 3, per long
            poll), so work queued there since waits seconds, not the whole poll.
            Heartbeats with the same eligibility keep the idle poll open.
            A check stops at its first error (a 401 goes to the app at once),
            fallback answer or target change, and claims nothing while one
            stray waits (the long poll stops at two).
            The pending poll retains its slots and receives its answer even
            through a proxy that hides client hang-ups (BR-CLAIM-HOLD).
            A change of link or capacities, including reserve negotiation, or
            the runner stopping cancels the outstanding calls. Both calls join
            before the next long poll. A pause between regular claims
            (pauseClaims) ends early on an eligibility change. A job
            racing cancellation is started under the original claim and takes its
            reserved slot, or, with no room left (a capacity change), waits for
            one with its lease renewed, never dropped nor run over capacity;
            one racing the runner's stop is still recorded, so the next start
            resumes it. An answer outside the requested admission is owned under
            its original claim and waits for its kind's ordinary lane, never the
            reserve. An ignored reserved filter immediately withdraws negotiation,
            restores legacy capacities and wakes dispatchers to cancel affected
            claims. The reserved dispatcher waits for a heartbeat to re-advertise
            support, and while a job it took outside admission still waits it
            claims nothing (a server re-advertising a filter it ignores holds one
            waiter, not its queue). An ordinary answer outside the requested kinds
            backs off like a failed claim; its job waits in its own lane, which no
            claim asks for meanwhile, while the other lanes go on claiming, and a
            second such waiter stops the ordinary dispatcher until one has a slot
            (strayWaitingLocked, bridge#13). Running promotions keep their
            pool. A resumed job (recovery, resumeStranded) uses ordinary admission,
            except one of interactive priority (recorded with the claim, store
            0015; older rows read 0) whose kind opts in: it waits for the reserve
            while the pairing negotiates it, and moves to its kind's lane if the
            negotiation is withdrawn while it waits (bridge#13).
            Both recovery and out-of-admission jobs renew leases while waiting
            for room, but only while the Bridge has a link to their server:
            unpaired or refused, a waiting job stops renewing (Reporter.offLink),
            so the server can hand it out again; paired again with its server it
            renews and runs on the new link, and paired with another server it is
            dropped (bridge#13, BR-LINK-RULE). They queue behind jobs already waiting, and
            take precedence over claims asked after they began waiting (one
            already in flight keeps its reserved slot, BR-CLAIM-HOLD). Live parks hold
            admission; terminal parks and releases wake the dispatcher.
            Phase 2c-2a adds the strict Reporter.ConfirmLease publication check
            (an error denies commit; bridge#157: a 5xx, 408, 429 or network error is
            asked again, confirmTries (4) asks at most, waits doubling from 1 s
            (at most RetryEvery) and only inside the lease's retryDeadline).
            bridge#157: an optional ClaimHolder (HoldClaims, read under the
            runner's lock in requestLanes) leaves its kind out of every claim while
            true (the lane's other kinds still claim; the request is partial) and
            calls Runner.Wake once it lifts: audible.import while a waiter on an
            account's gate gave its slot back. Phase 2c-1: optional ParamSealer.SealParams runs
            BEFORE RecordClaim. A failure records sanitized empty params, fails
            closed without Run, and calls Abandon for any secret already sealed;
            a *SealFailure is reported as its code and message, any other error
            only as a generic write_failed (its text may hold the secret). The
            claim's write is tried claimRecordTries (3) times, 100 ms then 200 ms
            apart (recordClaim): an abandon spends one of the server's attempts at
            the job. A claim the store still can't record is abandoned (the server
            hands it out again) only when its handler seals, or is a
            ClaimRowNeeder that needs the row for that job (generate's share jobs:
            their share_off lives on it); other kinds run anyway, as before.
            Handlers declare a kind and a lane (lanes: light=2,
            and Phase 1a's pipeline=25 for the jobs that follow an engine book: the
            engine's scheduler does the throttling, so such a job sits in its lane
            while its book is queued or parked, and the lane only bounds how many
            are followed); the claim loop asks only for kinds whose lane has room, and
            waits (no claim) while unpaired or full. A running job reports at least
            every Keepalive (DefaultKeepalive 30 s, 10 s before the 2026-10 perf
            quick wins: every report is a server write that empties its generation
            caches; four still fit in the lease), renewing the server's 2-minute
            lease, so a cancel is heard within about 32 s (the keepalive is checked
            on the 2 s ProgressEvery tick). After a report that didn't reach the
            server the next goes after ReportRetry (DefaultReportRetry 10 s) instead,
            until one gets through, then Keepalive again: at 30 s alone one report
            through and three failed would lapse the lease. Only an answerless
            failure, a 5xx, 408 or 429 counts (unreachable). A progress report
            under the send lock makes one HTTP attempt. After a 429 the next
            idle report, and changed progress of the same step, waits at least
            ReportRetry and honors a longer Retry-After up to one minute. A new
            step, a park and the finish go at once. An explicit Refresh waits
            outside the lock and sends current progress on each attempt, and
            sends nothing once settle reports the job's end. Any other 4xx
            waits the Keepalive. The first failed
            report warns, the rest log at debug, and the first one through after
            them logs one Info (bridge#31); a ConfirmLease or Refresh that gets
            through clears failing too (under the Reporter's lock: they run on
            the handler's goroutine), and a Refresh that doesn't sets it (noted
            under sendMu like a send's; not when the caller's own context
            ended), so Runner.ShareOff's check without ask says the job can't
            be reached before the stage's lookups, not after one more round of
            them. Reporter.Refresh (v0.5.0, BRIDGE-01) reports
            the job now, parked as it is, for another job it stands in the way
            of: nil while the server holds it, ErrStopped when the answer (a
            cancel, a lost claim) ended it. A reply
            with cancel_requested, or a 409 not_held with reason "cancelled"
            (link.ErrCancelledHere, bridge#35: any cancel that ended the job with no
            later claim, an admin's or the server's own, a parked one's at once among
            them, server bridge.cancelledUnder), ends its context (errCancelRequested -> reported
            cancelled; the cause says by whom when the answer does, bridge#80:
            cancel_requested with the server's reason as the job's error is the server's
            ("the job was cancelled by the server: <reason>"), with none an admin's, the 409 and
            the answer to a parked report (its error is the park's message that report sent) say
            neither, the page's own Cancel says so), any other 409 ends it as lost (nothing more sent).
            A job that FAILS before it heard a cancel asks once more, for at most 5 s
            (Reporter.heldCancel): a cancel held there ends it cancelled, no cancel or no
            answer leaves it failed, a Bridge stopping meanwhile leaves it running; a done job
            never asks. A failed or parked end the server answers as cancelled (the job in its
            answer stored cancelled: a cancel it held that the ask missed, or one a park never
            asks about; or a 409 cancelled: a retried report) is recorded cancelled
            (Runner.report; its error only in the log).
            A parked report carries the park's
            message for people in progress park.message
            (withParkMessage: the job's park message without the "<code>: " an
            engine message leads with; bridge#28), which the page shows; a 401 is handed to
            the app WITH the link that got it (onUnauthorized(srv): a job of the
            previous pairing still reporting with its revoked token must not refuse
            a new pairing). A stopping Bridge (base context ended) leaves the row
            RUNNING, so the next start resumes it under the same claim; a job a 401
            stopped is left running too and resumed under its claim as soon as a
            link to its server works again, a refusal ending or a re-pair with it
            (resumeStranded; paired with another server it is recorded lost, its
            ids being the old server's; one whose row can't be read then stays
            stranded for the next look, a heartbeat away, and is dropped only
            when its row is gone, ended or a later attempt's: dropped on a read
            error it waited for a restart, its share book parked
            share_unconfirmed meanwhile). If the lease ran out meanwhile, the first
            report gets 409 and the row is lost, and the claim loop takes the job
            again as the next attempt (the kill test in the handoff log). release
            frees only its own run (a later claim of the job may run under its id).
            Job.Resumed (Phase 1c) tells a handler the runner resumed the job under
            its claim (a restart's recovery, resumeStranded) rather than claimed it
            now, so an earlier run of it may have spent already. Reporter.ShareOff
            (server#218) is the server's share_off: the claim answer's
            (link.Job.ShareOff) or any report answer's since, kept for the run
            once heard (a share dropped is not taken up again) and in the store
            (server_jobs.share_off, restored by storedJob and resumeStranded). The
            Reporter is its one write after the claim (heard, keepShareOff:
            SetServerJobShareOff, which turns the job's books local; written at the
            run's first report whatever the store had, then tried again at every
            report, answered or not, until it lands, warned once a job, then debug),
            outside the report lock (sendMu) and before a cancel, lost claim or
            refused token the same answer carries ends the job's context (answer
            returns the cause, acted applies it after heard). Reporter.OnShareOff
            calls a handler's func after that write, at once if heard, then at every
            answer that carries it (HearShareOff is its test hook). A run a refused
            token stops carries what it heard to resumeStranded (release reads its
            Reporter), whose run writes it again. Runner.ShareOff answers the
            contributing stage for a job through its run's Reporter (one waiting for
            its lane slot included; a stranded one says what it heard): ask reports
            now (Reporter.AskShareOff), else only what is known here, an error with
            no request for a job not running here (ErrShareNotRunning), with no
            link to its server now (ErrShareOffLink) or whose reports fail
            (ErrShareNotReachable). Reporter.AskShareOff is the one ask a handler
            files on (generate's shareConfirmed too): Refresh, with the link looked
            at (Reporter.link, the one rule) before the report and again after the
            answer: no link then confirms nothing (ErrShareOffLink), and a pairing
            with another server drops the job (ErrStopped), so a share parked
            share_unconfirmed no longer parks again at every recheck on the old
            link until someone cancels it there (BR-LINK-RULE).
            Recovery runs once the link is up: a kind no longer run is failed.
            Nothing is sent that the server refuses for good: a result that isn't a
            JSON object of at most 64 KiB fails the job (errUnreportable) and
            progress text is clipped, since a refused report was retried until the
            lease ran out and the job ran again. The final report carries the last
            progress (a throttled step may never have been sent) and is retried
            every 30 s until the server takes it or says it moved on (only while one
            is owed: a flag, not a poll); old
            finished jobs are pruned hourly. Progress only RECORDS: the job's
            reporting goroutine sends (a new step at once, other changes within
            ProgressEvery, a keepalive otherwise), so a handler never waits on the
            network. Cancel is the page's own cancel. LocalReporter is a
            send-nothing Reporter for handler tests.
            PROGRESS CODES (server#224): a handler names a fixed sentence by its
            code (Progress.Code, a Say* constant in phrases.go, with Params for its
            {{placeholders}}), sent as message_code + message_params beside the
            English message (Text: Message, else the phrase filled in; the
            reporter records it filled). The server console words the code in the
            admin's language (bridge.progress.<code>) and shows message for a code
            it doesn't know, and an older console shows message as before. Codes
            are wire: never rename or reuse one; a new sentence gets a new code and
            the console a locale key (testdata/phrases.json pins the shipped
            codes and their English, TestPhrasesShipped). Free text (an engine
            stage's label, a park reason built from an error) goes uncoded in
            Message. LibraryNotWritable gives library_not_writable's params and
            the park reason it words, for audiblejob's and librivoxjob's parks.
            Phase 1a: PARK/UNPARK. Reporter.Park(code, msg) reports the job
            needs_attention with msg as its error while it KEEPS RUNNING here (the
            server drops a parked job's lease, as needs_attention has none, and renews
            it once it reports running; the job goes on reporting under its claim, so
            a server cancel still ends it; a Bridge gone for good leaves the job
            needs_attention until an admin cancels it);
            Unpark reports it running again; both are sent at once. Every report
            carries the error, "" when unparked, which clears a park's message (even
            one a restart interrupted); the park message is stored with the progress
            (store.SetServerJobReport) and a resumed job starts parked with it, so it
            never reports running between two parks. The same progress again changes
            nothing (DeepEqual), so a handler may report on every poll. Progress.Extra
            is a kind's own fields (sidecars.generate's stage, eta_seconds, cost_usd,
            source, park), marshalled FLAT beside step/message/message_code/
            message_params/done/total (those win over an Extra key of the same
            name); an object over the server's 16 KiB is sent without Extra (and
            without message_params when they alone take it over: a param is never
            clipped) rather than refused for good. Reporter.Path()
            is the job's path as the server's last answer gave it ("" until one did):
            the server moves an open job with its book. SERVER IDENTITY, THE ONE
            RULE (BR-LINK-RULE; it replaced three: AskShareOff by address,
            awaitAdmission and offLink by the link object, recovery by id): a link
            knows the id of the server it reaches (Server.ServerID, the pairing's
            server_id, read with the link so the two never come from different
            pairings; link.Client.WithServerID). Every claim records its link's id
            (Job.serverID, server_jobs.server_id), and Runner.linkFor compares it
            with the current link's (unknown, "", on either side is NEVER the
            same: a row from before ids were recorded is dropped, and the app runs
            no job on a link whose id it doesn't know, Bridge.server, until the
            heartbeat learns it, Conn.learnServerID over GET /api/v1/server): the
            same server, at a new address or with a new token, keeps its jobs,
            which move onto the new link (Reporter.link; the server holds a claim
            by job id and attempt, not by token), a job whose handler already ran
            stopped to run again there under its claim (errRelinked, stranded and
            resumed: its handler may hold the old, revoked link); another server's
            job is dropped
            (errOtherServer: Resumes false, Lost false, recorded lost, its end
            reported nowhere, its handler Abandoned when it never ran, its own
            server's lease lapsing it), at recovery, in resumeStranded, at every
            wake (dropOtherServers) and at any report or ask of its own; with no
            link at all nothing is decided (a running job goes on renewing on
            the link it last used). A CLAIM a link answers once the Bridge has
            left it (Runner.stale: paired with another server, or its pairing
            ended on the page) is dropped whole in start: never recorded
            (RecordClaim upserts by job id, which would overwrite the new
            server's job of the same id), never run, not Abandoned, reported
            nowhere. THE PAIRING is the store's, not this process's
            (Options.Pairing, jobs.Pairing{ID, ServerID}: the app's pairing.id,
            "" while unpaired, new after an unpair or a pairing with another
            server, kept while the token is refused and by a pairing with the same
            server then). Every claim records its link's PairingID
            (server_jobs.pairing, 0021), and a row of another pairing is dropped,
            never resumed or reported: the claim loop looks (sweepPairings) at its
            start, before recover, and whenever the pairing changes, again every 5
            s until the store reads; a running row no run holds (holdsLocked: a
            run, a claim start is recording, a stranded or unpaired job, one
            being released) is Abandoned and recorded lost (releaseDropped,
            dropCause: errOtherServer for another server's, else
            errPairingEnded), a finished one's end marked
            reported, never sent; each row is read again first, and again as its
            release's turn comes (dropStands), so one a new pairing's claim took
            under the listed id (and ended) since the list was read is left to
            that claim. A run whose pairing the app forgot reports
            nothing more and is dropped however it ends (pairingGone in
            Reporter.link and settle), and a claim answered on its link is stale.
            So a restart after an unpair, a pairing with the same server
            included, resumes nothing of the old pairing, and a new pairing's row
            (one whose end couldn't be recorded) is never taken for an old one.
            AN UNPAIR ON THE PAGE stops the jobs here
            (Runner.Unpaired(link), called by Conn.Unpair through onUnpair once
            the link, the token and the pairing's id are gone, a refused
            pairing's too; it never waits, so the page's request is answered at
            once): every run is cancelled
            (errPairingEnded: Resumes false, Lost false) and recorded lost
            however it ends (run.ended; one the Bridge's stop interrupted
            is left running for the next start's look, which drops it),
            Reporter.link answers nil so nothing
            more goes to that server (no report, no end; its leases lapse the
            jobs), stranded jobs are dropped by the claim loop (dropUnpaired),
            the rows still running that no run holds are the claim loop's look
            (sweepPairings), and nothing is launched on the ended link again; a
            new pairing, with that server or another, resumes and reports none
            of them. RELEASING DROPPED JOBS (BR-LINK-RULE-2): every drop of a job
            no run holds (the look, recover, resumeStranded, dropUnpaired) goes
            to releaseDropped, which Abandons them off the caller's goroutine,
            4 at a time (dropConcurrency), in rounds of ONE deadline each
            (abandonTimeout, 2 min; releaseRound), then records each lost; so N
            slow releases hold up neither a start's resumes nor the claiming,
            nor take N x 2 min. A job is recorded lost ONLY once its release
            returned inside its round's deadline: one the deadline cut short
            (logged) or that the round never reached stays running and held,
            and goes to the next round, the unreached first (a release that
            keeps giving up never starves the rest), never told under a
            context that had ended already. generate's Abandon reads the job's
            engine book first: recorded lost with that release cut or never
            run, the book would run on beside a job that waited for the row's
            end (awaitOpenJobEnd). A kind that holds no work (not an Abandoner)
            is recorded at its turn. Each job's row
            is read again as its turn comes (dropStands): one that is no longer
            the running claim it was dropped for (a new pairing's claim of its
            kind took its id while it waited, or it ended) is neither released
            nor recorded; one another server's or pairing's claim of another
            kind took is still released (that claim's handler keeps none of its
            state; generate guards its mapping by the claim, store.StopGuard)
            and its row left to that claim. The jobs are held (Runner.dropping, holdsLocked) until
            recorded, so recover and a later look skip them (one the look
            recorded lost after recover listed it running is found ended at
            its turn). A run's own drop whose handler still holds work (it
            stopped to resume, or was dropped before it ran)
            goes there too (settle, releaseRun), held (dropping) before the run
            lets go, so the run frees its lane slot, or its place first in line
            for one, as it returns: a release that blocks, tried again round
            after round, never keeps a new pairing's claims out of the lane.
            So does a run a cancel or a lost claim ends before its handler ran
            (settle's owed): its release goes there too, its row running and held
            until it returns, then the end recorded (lost, as a drop's, or for a
            cancel cancelled and reported, drop.end).
            Never past a stop. Everything runs under the runner's context:
            a stop cuts a round short (or finds it unstarted) and the rows it
            left running are the next start's look (a job the stop interrupted
            as the pairing was ended included, before settle looked or after:
            left running, in no list of the runner's, never released on the
            run's goroutine past the stop, where it could hold the stop up to
            2 min).
            retryReports sends only the current server's and pairing's
            ends. ONE CLAIM is a job's server, id, attempt and pairing
            (Job.ServerID, Job.Pairing): a handler that asks whether the row
            under its job's id is its own asks Job.OwnRow, never the id alone
            (podcastjob's runningRecords, librivox's state.claimedBy keeps the
            same four). HANDLERS key a job's durable state and filings by its own server,
            never the pairing's now (Job.ServerID, Job.KeyServer: correct's result
            and filing keys, podcastjob's show rows, artwork, locks and records
            through service.forJob, librivox's state, audible's account checks),
            and take the server's link only while it reaches that server under
            the job's pairing (jobs.Link: generate, verify, podcastjob, librivox,
            audible; Job.Under is the same rule against a Pairing value, for a
            handler that holds the Bridge's pairing rather than a link: librivox
            and the Audible import, in their mapping looks),
            so a job of a server the Bridge is no longer paired with,
            or of a pairing ended since, writes nothing under, files nothing for
            and sends nothing to the new one. ABANDONER: a handler whose jobs
            hold work beyond Run (generate's engine book) implements Abandon(ctx,
            job), which the runner calls when it ends a job WITHOUT running the
            handler (a resumed job's first report answered with a cancel or a lost
            claim, another server's job dropped, one an unpair stopped), so that work is released as the
            handler's own end would; releaseDropped records the job lost only once
            Abandon returned, so Abandon releases before it returns (generate does
            even with no engine yet, bridge#65). Resumes(ctx) tells a handler whether its ended
            context will run again under the claim (the Bridge stopping, a refused
            token) or ended for good (errCancelRequested, errLost, a drop:
            errOtherServer, errPairingEnded).
  verify/   bridge.verify: params {hold_seconds 0-600}; resolves the library from the
            registry, asks the server for the book's files (path "" = the sample
            book; link handles 429s, no answer, a refused token, a 408 or a 5xx asked again
            with backoff for up to 2 min, the last ask at its end, any other 4xx
            failing at once: mapping.BookReadSettled, generate's fetchBook rule
            too; each retry a warning in the log), CompareFiles through the mount, probes the BOOK's folder for
            writing (spike 3: a root probe passed while a 0555 book folder refused),
            then holds, reporting each second. A comparison or probe the folder
            doesn't answer within mapping.LookTimeout is tried again with the
            book read's backoff and budget (whileSlow). A mismatch is a failure WITH a result.
            Result {library_id, mount_path, path, files[{path,size,expected_size,ok}],
            writable, writable_error, elapsed_ms}: the server's console renders it.
  netguard/ Stream adds a one-attempt audio GET over the same guard and transport,
            identity encoding, caller-owned body, inactivity bound and cross-origin
            credential stripping shared with buffered feed/artwork GETs, including
            later hops in a redirect chain. The handler owns the combined
            three-attempt retry/resume budget; ResumeAction validates exact strong identity.
            StatusError maps a host's HTTP answer to the failure, the feed's and
            the episode's alike (bridge#26): gone for 410, else http_<status>, a
            message naming what was asked for and the Retry-After seconds.
            Classify(ctx, err): a request whose context ended (a deadline, the
            job's cancel or ceiling, with a cause too: net/http then reports the
            cause, not context.Canceled) is timeout, never network, which the
            server would count as the feed's failure (BR-CANCEL-RACE).
            Phase 2c-1 feed/artwork client: explicit DNS resolution and a socket
            Control check of the exact IP, public addresses or configured CIDRs
            only (including NAT64 embedded IPv4 checks), no environment proxy.
            Each resolved address is dialed in turn with its share of the 10 s
            connect bound (at least 2 s), so one that drops packets can't leave a
            working one untried. GET, gzip only, 10 redirects (Permanent only when
            one was followed and all were 301/308), connect/header/body-stall
            bounds and decoded size caps; two jittered retries for transient
            failures, respecting Retry-After (a wait the caller's deadline cuts
            ends on the last failure, not a timeout). A Fetch waits 15 s for an
            answer's headers, 30 s for a gap in its body, 3 min in all; a feed's
            (Request.Patient, bridge#153: a follow's, a poll's and one asked
            again for an enclosure) waits 60 s for each and 5 min
            in all (PatientLimit), as some hosts build a large feed on demand or
            send it slowly, and starts no try later than 90 s in, so a silent
            host is asked twice. Nothing else is Patient. More than 10 redirects is
            redirect_loop (server#403; http_310 before). Bad gzip data (empty, header,
            checksum, stream) fails at once as not_a_feed; a read the connection
            broke is retried. Errors never contain remote text or URLs.
            LibriVox L6: Request and StreamRequest take an optional Allow, asked
            about the first URL and every redirect's (CheckRedirect); a refusal is
            blocked_host before the refused address is dialled. Nil keeps the
            old rule (the podcasts pass none).
            StreamResponse carries the Content-Type as sent (librivox.fetch refuses
            a page where a file was asked for).
            server#466: Options.OnInternetDial hears each dial's outcome as
            evidence: a connection to a public address (true), or a DNS failure
            or a failed dial whose addresses were all public (false); a LAN
            address (allow_networks) or a refused one says nothing, nor does a
            dial Close cut short. CheckInternet dials host:port pairs side by
            side (public only, two seconds, no request sent), each address of a
            host an equal share (no 2 s floor) and no HTTP transport.
  podcast/  pure feed.json v1 types, rooted regular-file IO with capped atomic
            writes, URL normalization/hash/privacy/redaction, NFC show names,
            stable episode paths, identity merge and adaptive polling. Spike 5
            selected gofeed Extensions, with prefix declarations resolved by URI
            (a legacy-charset feed decoded as gofeed decodes it); x/net/html
            produces plain text, keeping what only looks like a tag (a name that
            is no HTML element, "Vec<T>", or a tag left open at the end, "x<y").
            itunes:duration is S, M:S or H:M:S, a fraction of its seconds dropped.
            Merge (match): every item first claims the kept episode of its own
            guid or id, then the items left try the weak matches (enclosure,
            title and date), so a weak match never takes an episode whose own
            item is still listed. An enclosure's path does not make two items one
            episode when both name a guid and the guids differ (sameListing,
            bridge#153: "/play.mp3?id=1" and "?id=2", a "latest.mp3" replaced
            each day). At one address the title or the date must agree too; when
            the query differs both must (a missing date says nothing; the date
            alone never says one episode). The surest match goes first over the
            whole feed (match's loop lists the order), so episodes of one date
            never swap ids and files when every guid changes.
            An item with a guid is compared only with the kept episodes at its
            address that share its title and date, its title or date at its whole
            URL, or its title with a date missing (listings, bridge#220), never
            with all 20,000 behind one path; a new way to match belongs there too.
            Items with no guid (bridge#221): an address is no identity, so they
            go through the same order, and one at a kept episode's address
            (EnclosureBase, neither with a guid) is another episode when both
            have a date and the title AND the date differ. One of them the same,
            or a date missing, is still that episode (a corrected title, a moved
            date): a feed that keeps one title for every episode, one address
            and only the newest item still reads as one episode. The first
            episode of an address has EpisodeID's id, each later one a numbered
            id of its own (numberedID), so ids kept from before never change and
            the ids tell who came to an address in which order (numbered,
            addressAt; by first_seen, as a dropped one's number is given again).
            Only the last to have the address (its holder: the last to come, or
            one named after another address that moved there and left later, as
            in a feed whose "slot2.mp3" is always the second newest) goes on
            under an item there on less than its title and date together. Two
            such items at one address in ONE feed stay one, the first. A private
            feed.json keeps no address, so there the numbered ids alone say which
            episodes were at an item's; the titles of items with no guid are
            compared as redacted.
            A new item with a guid is never a guidless item's alias for the
            missing guid alone: the title or the date must say so, as between two
            guids; nor does it go on, on less than its title and date together,
            as a guidless episode whose address a guidless item of the feed has.
            Once an episode with no guid was at the address, a guidless item there
            is not one with a guid (its alias, or that kept episode going on) for
            the missing guid alone, nor for the title or the date alone when the
            one with none was there as late. Nor is any item one of an episode
            that moved from that address.
            A fetch refuses an episode gone from the feed whose very address a
            listed one has, or, with no guid, whose address a later one had since
            (AddressReused, listed or not): enclosure_missing, as it serves that
            one's audio now, but for a whole download kept from before, which
            needs no GET. One whose address a poll gave to another episode while
            it downloaded, with a guid or not, is not saved (AddressTaken,
            identity_changed). An
            episode with no guid is downloaded from the item a poll would save as
            it (ItemOf), never by its id's address nor by feed.json's: the feed is
            asked again first, a public one through podcastjob's askFeed. An
            address goes from an episode to a later one, so a feed that has it
            where feed.json has a later one, or one of no known date, may be an
            earlier copy (a cache's): nothing is downloaded before the next poll
            (MovedBack, identity_changed). A poll that reads such a copy leaves the
            episode's saved address as it is (Merge, earlierCopy, bridge#224): the
            later one is missing from the feed, which lists nothing newer, for
            less than a day (copyLag) and the feed's lastBuildDate (Parsed.Built),
            when it has one, is before that one was first seen; a download waits
            as long. So do the episodes behind it in a feed that moves all of them
            at once (a "slot2.mp3" that is always the second newest). A
            publisher who takes the newest episode back without a new
            lastBuildDate looks the same for that day. The day ends by the
            clock alone, whether the feed changes or not: a poll or a follow
            whose merge kept such an address (Feed.Holding) reports no ETag or
            Last-Modified, so the next poll reads the whole feed and merges it
            again (a 304 would merge nothing), and a download no longer waits
            for an episode that is only still held (overdue), even while every
            poll is answered 304. Its address may go to that later one while it
            downloads, which feed.json had there all along: the reading after the
            download says so (GivenToLater). A feed with guids and a private one
            hold nothing and keep their validators. A copy that is behind for
            longer, or whose lastBuildDate is wrong, cannot be told from it, nor
            can a private feed's, whose feed.json has no address to keep.
            TestMergeHoldsForFeedsThatChangeAtRandom checks the whole,
            TestMergeKnowsTheAudioOfAReusedAddressAtRandom the items with no guid,
            against the audio each episode is.
            EnclosureBase drops the query only when the path names an audio file
            (a download link's query tells episodes apart). Over the
            20,000-episode cap the removed, never-fetched episodes gone longest
            are dropped first. Private feeds scrub URLs before each write. Golden
            fixtures and URL vectors are shared with the server.
            Phase 2c-2a adds Fetch validation/generation transitions, bounded
            chronological ID3 CHAP attachments and pure install/delete journals.
            bridge#186 (v2.8.0): a chapters attachment's from is id3_chap,
            podcast_chapters or show_notes (ValidChapterList takes all three,
            one shape). stamps.go: noteStamps reads the show notes' lines and
            list items that start with [h:]mm:ss and a title (block elements
            and line breaks end a line; at least 2, strictly increasing, at
            most 200, else none), ChaptersJSON a <podcast:chapters> document
            (startTime and title entries, toc:false and bad entries skipped,
            order as given), StampChapters the list for a fetch (every stamp
            before the audio's end; when the first is later, it starts at 0 if
            it names an intro, else an "Intro" from 0 comes first). The show
            notes and Text share one tokenizer walk (walkHTML), so what counts
            as a tag is one rule. The parse keeps the notes' stamps (content:encoded, else
            the description, raw: the stored description is plain text, its
            lines joined and clipped) as Episode.NotesChapters, feed.json's
            optional notes_chapters, redacted for a private feed; over the
            cap they are shed (removed episodes' first, then all) before the
            feed is compared, so an unchanged feed over the cap writes nothing.
            Journals are serving barriers. Delete recovery aborts when audio has not
            moved to owned trash; only a moved deletion is completed without a fresh
            aggregate. Install recovery aborts (abortInstall, a warning in the log)
            when neither the staged audio nor the episode's audio exists, the feed
            does not pin this fetch and no chapters of it are written: the journal
            goes, the feed keeps the earlier pin and the episode is fetched again.
            An older Bridge's failed Publish removed that staged audio on exit,
            leaving the show refusing every write. Exclusive hard-link then unlink
            installs audio without overwriting a concurrent foreign file; a mount
            without hard links (SMB/CIFS, some NAS/FUSE shares) falls back to a no-replace
            rename (renameat2 RENAME_NOREPLACE on Linux, else an absence check
            under the show and path locks). Phase 4b moved the primitive to
            fsutil (InstallNoReplace, RenameNoReplace, RenameIfAbsent); install.go
            is a thin wrapper that keeps podcast's ErrInvalidFile. Committed delete
            manifests identify trash for cleanup after rescan or after 24 h.
            Invalid Fetch keeps its episode and grants no file authority. Shared
            phase2c2 fixtures are copied byte-for-byte, checked by manifest hashes.
            Publish takes the feed its caller read under the show lock and
            complete writes the new pin without reading feed.json again, so a
            fetch parses it three times, not six (bridge#13). A show folder
            renamed by hand still names its episodes under the old folder, which
            Read refuses: ReadMoved answers the old name (a folder whose old name
            still holds the same show id is a copy and is refused, as is one
            whose old name has a feed.json it cannot read, or none but still
            holds an audio file or an owned temp, a partial (ErrHeld, an
            ErrInvalidFile): the show's own folder that lost its feed.json, so
            a backup copy of it is never taken in. Any audio file counts, not
            only the episodes the copy's feed.json names: a backup older than
            an episode does not name it, and a normalising filesystem spells a
            name otherwise. No sweep reads a folder with no feed.json, so the
            refusal stands until those files go by hand, and podcastjob says so
            in the log, naming the folder ReadMoved answers with it
            (warnHeld). An old name holding another show, names
            swapped by hand, or no audio (a new empty folder) is a rename) and Adopt
            moves the paths of the pending journals, the committed trash
            manifests and then feed.json, so a stop part way through adopts
            again (a manifest it could not rewrite stops it before feed.json).
            A journal naming a gone third folder (or the folder itself under
            a third spelling) moves too when its show id
            and its episode's id and file name are the show's (renamed again
            after an adoption that stopped part way); a pending one of another
            show still fails it. A feed.json over the 32 MiB read cap is
            ErrTooLarge. The 24 MiB write cap is measured without the folder's
            name (sizeLimit allows the name, as JSON spells it, once per
            episode path, never past the read cap), so a folder renamed by hand
            to a longer name never makes its show unadoptable or unwritable.
            An old name that is the same folder (SameFolder) by a case-only
            rename on a case-insensitive filesystem (APFS or SMB) is a rename,
            taken in only under the spelling on disk (RealName, which the jobs
            resolve first: the old spelling still opens, and reads as, the
            folder). One that differs only in Unicode normal form (NFC and NFD
            on a normalising filesystem, SameName) is the same name: no rename,
            feed.json never rewritten (the server compares its paths byte for
            byte); RealName keeps the spelling it is asked for, and a caller
            that found the folder by a listing works under its feed's spelling
            (FeedFolder), only when that spelling opens the same folder: on a
            filesystem that keeps names as given (Linux) the two forms are two
            folders, and a rename by hand from one to the other is a rename.
            SameFolder never trusts the folders' inode alone (some FUSE and CIFS
            mounts give two folders one, bridge#153); any doubt says two
            folders, so a like-named copy is refused, never taken in. RealName
            answers only a spelling differing in case or normal form, and does
            not list the parent where one ASCII letter in the other case opens
            nothing (caseMatters: Linux's own filesystems; a name with no such
            letter is listed everywhere).
            RecoverShow
            resolves a journal naming a folder that is gone (or this one spelt
            otherwise) to the show's folder when it is the show's by its show
            id and its episode's id and file name (rehome: a take-in that moved
            the journals and stopped before feed.json, then the folder renamed
            back); another show's, or one naming a folder still there, still
            refuses, while a feed.json that cannot be read for it (over the
            read cap, a read the library failed) fails with the read's error,
            never ErrInvalidFile. Holds is Matches' size and hash check without
            a pin; Prove tells a file proven to hold other content from one
            that could not be read to tell (its error), and answers a Proof on
            which PublishProven stands while the staged audio is the same file,
            size and time: a fetch hashes its download once more, not twice,
            unless something wrote to it since. RehomeTrash does
            for a committed trash manifest what rehome does for a journal.
            EnsureDir never makes the show folder itself, so a job
            running on after a rename by hand never brings the old name back.
  podcastjob/ podcast.fetch opts into the interactive reserve (2c-2b), with
            download as its ordinary lane. Subscribe, poll and retain do not opt in.
            A fetch's chapters (bridge#186) come from the first source that
            gives a valid list: the audio's ID3 CHAP frames, then the item's
            <podcast:chapters> JSON (chapters.go: GET through the guarded
            client, 1 MiB and 10 s, Options.ChaptersTimeout in tests; a
            private feed's URL from the feed fetched again for its
            enclosure), then feed.json's notes_chapters. A failed, slow or
            oversized GET falls through, logged by its code only, never the
            fetch's failure; it is not made at all with less than twice its
            timeout left of the fetch's ceiling (the publication's time). A
            private feed's JSON titles are redacted as its show notes' are
            (podcast.RedactStamps).
            The enclosure (currentItem) is feed.json's for a public feed's
            episode with a guid, with no request. A private feed is fetched once
            per job, and for an episode with no guid again before every GET after
            the job's first (nothing of it is kept past the job). A public one is
            asked for an episode with no guid too (bridge#221, reading.go), as
            its address may serve the next episode before a poll sees that; an
            episode the feed dropped keeps its address unless the next poll would
            give it to another (itemNow, enclosure_missing).
            askFeed shares one reading, or its failure, for two minutes among the
            show's downloads (memory only; a poll or follow that saved changes
            ends it), then asks with its ETag and Last-Modified. It is asked
            before every GET of the job, not only the first: a retry may go out
            long after, and find the next episode at the address. After a GET of
            the episode's that did not end in its file, only a reading asked for
            since then counts, in the same job (sent) or the next (noteGet,
            memory only); the show's other downloads go on sharing the one before,
            also when that request fails. A download that went out on a reading
            asked for before it (currentItem's asked) is asked about once more when
            it is whole (givenOn, bridge#224): with another episode at its address by
            now it may be that one's audio, so it is dropped and the episode
            downloaded again, once, from where the feed has it, or refused
            (enclosure_missing; identity_changed the second time). So a backlog
            asks its feed once an episode, by its validators, and not at all while
            the feed asked for a wait (reading.holdOff: its Retry-After, two
            minutes at least for a 429, an hour at most). A feed that does not
            answer then fails the job with its code, the whole download kept
            (checkpoint.Unconfirmed) and asked about before it is saved, unless a
            poll has saved by then that the address is another episode's; one that
            is gone saves it. A private feed is read right before the GET and
            shared with none, so not again after it. A whole download kept from
            before for any other cause asks nothing. A look at the feed runs
            outside the episode's ceiling, on a bound of its own
            (budget.readingFeed, feedWait: 10 min, past which it is the feed's
            timeout; bridge#224), so a slow feed takes no time from a slow file. As the
            feed may have another address than feed.json, or tag its addresses anew
            at every request, the record holds what feed.json had too (checkpoint.Listed): while that is the
            same, a whole download is published and a partial from the same path
            goes on. A failure that may pass
            (netguard.Retryable) fails the fetch with the feed's code, a resumable
            partial kept, until the feed has not answered polls or downloads for
            12 hours (heard, feedSilent; counted from the Bridge's start at the
            earliest, so under a day for one restarted every night); then, and at
            once for a feed that is gone (404, 410, not a feed), the episode is
            downloaded from where the feed was last read to have it, or from
            feed.json's address when that is newer or nothing was read. Where
            that was is also kept in the settings table (place, one row a show,
            its public addresses only), for a reading no longer held: a restart,
            or an hour. A poll that saves changes drops the row, and no reading
            from before it writes there again (setPlace); the episode's download
            drops its entry. When the row cannot be read the download fails
            (write_failed) rather than use an address that may be another's.
            The list of chapters is made once per generation: a poll
            (show notes changed or not) and a fetch that reuses the audio
            never rewrite it.
            podcast.subscribe and podcast.poll (light lane): require the
            heartbeat's podcasts kind and the checked writable mount at each
            write. While no check stands at that mount (none yet, unanswered, a
            look past LookTimeout, aged past the cap: writable's
            errMappingUnknown) a job waits, CheckPoll apart, at most a ceiling
            per wait (library, beforeWrite; a wait cut short is
            ctx's error, bridge_lost), and so does a write probe the folder
            doesn't answer in time (errFolderSlow; writeNow is the one look,
            undecided either of the two); only a standing "not mapped"/"not
            writable" or a refused probe fails it library_not_writable. A
            fetch and a retain never make that wait under a show's lock
            (lockForWrite: wait without the lock, take it, look once more under
            it, let it go and wait again when undecided; the fetch's
            publication confirms its lease after the wait and does it all again
            when nothing stands by then; a retain leaves an episode whose last
            look before the deletion is undecided for the next run), so the
            show's polls and other episodes go on; a follow's and a poll's
            save still waits under the lock its feed fetch already holds for up
            to the same ceiling. A take-in of a renamed folder (adopt, under
            the lock) looks once (writeNow): undecided, every job lets the lock
            go, waits without it and finds the show again (lockShowToWrite, a
            folder renamed again meanwhile included; a follow re-reads its show
            the same way, by the id it found), and artwork's look never
            waits (an undecided one leaves the image for the next poll, no
            failure counted). A fetch also gives its download-lane slot back
            while such a wait may last (yieldSlot: a check that doesn't stand
            or a slow folder, not a library with no check yet) and takes one
            again within its own context before it goes on (reclaim, as
            librivoxjob.mapped does), so the lane's one download is never held
            by a job waiting for a folder. A download's
            per-second check goes on through an unknown state (its publication
            waits), and the sweeps skip such a library. Per-library subscribe and per-show write locks, hash dedupe,
            cache rebuild, artwork sniffing, permanent moves and targeted rescan.
            A show folder renamed by hand (bridge#13) is taken in under the show
            lock when its read refuses (readShow, adopt: episodes, downloads,
            artwork, secret and cache row kept, the new folder rescanned). A
            poll, retain or fetch whose folder is gone, or cannot be read (an
            unreadable feed.json, a refused copy of another show; a copy of its
            own show still fails), finds the show by its id
            (lockShow, relocate: the cache row, then every folder; a search in
            vain, as each poll of a show deleted by hand makes, remembers which
            show each feed.json named (owners), and the next one reads only
            those new or changed since, or refused then); one whose
            folder holds another show (names swapped by hand) releases that
            show lock and takes the other folder's (lockShow; never two show
            locks, and a fetch does this before its own locks); a follow joins
            it rather than starting a new show. The server still names the old
            folder until its own scan, so a retain there deletes nothing until
            then. A copy of a renamed folder made before either was taken in is
            refused once another folder (its cache row's) holds the show.
            The records of the show's interrupted downloads move to the new
            paths with it (adoptCheckpoints, before feed.json, so a stop between
            takes the folder in again; records it cannot list stop the
            adoption, and a fetch that cannot list them where it relocates
            fails write_failed; the show's records under a gone earlier name
            move too; one of another show stays, and one whose download still
            runs, matched by its path or by its fetch's show and episode, stays
            until that fetch relocates and moves its own; the day-old cleanup
            matches a running download alike), or their partials would stay in
            the folder for good. A record's name hashes the library, the show
            id and the episode path (recordName), so two folders whose names
            were swapped by hand, with an episode file name both shows use,
            never find each other's record at their path, and both move with
            their shows; a record an older Bridge named by library and path
            (legacyRecordName) is renamed once per pairing and start at the
            first open of the records folder (migrateRecords); the pairing is
            done only once every such record moved, so a pass that could not
            read, write or remove one is run again by the next open, repeating
            nothing it did. A fetch's
            Abandon, named by the server's old path, clears every record of
            its episode: at its path and where one moved (recordsOf), and drops
            one left under a folder that is gone (its partial, unrecorded then,
            is swept once old). It never clears the record of a download still
            running (a duplicate claim's, which shares it): one another running
            row names stays (runningRecords, as a take-in and the day-old
            cleanup leave it; only the row of the calling job's OWN claim is
            set aside, jobs.Job.OwnRow: the row under its id may be a later
            claim of the job by then, handed out again at a later attempt
            while this one's release was on its way, and that download is a
            running one like any other; cleanOwned and busy read "other than
            self" the same way), and the episode's lock is waited on for
            abandonWait (10 s) at most, a record whose lock is still held
            staying too. A job still working under the old name never
            saves over, clears or abandons another show's record at its path
            (one moved there when names were swapped), nor its partial. Every
            job resolves its show folder's spelling on disk (podcast.RealName:
            realPath at a fetch's start, lockShow, relocate's cache row,
            find, adopt's cache row, episodeAt's quick check and the
            publication) before it locks it, so a case-only rename by hand
            never leaves two jobs locking one folder under two names, and a
            cache row naming the old spelling never makes the folder pass for
            a copy of itself. A spelling that differs only in Unicode normal
            form is the same name (podcast.SameName): nothing is taken in or
            rewritten, and a folder a listing spells so is worked under its
            feed's spelling (podcast.FeedFolder: find, the cache rebuild and
            holds, so relocate, and lockShow, which relocates a job naming the
            spelling on disk to it). A fetch whose folder lockShow takes in where it is (renamed
            back by hand after a take-in) reads its episode again there rather
            than failing as not found. A fetch whose folder is renamed while it
            downloads finds the show again (episodeAt) whenever its partial is
            no longer at its path, or with no partial yet its folder is gone
            (settle: before each host attempt, before a retry's clear and at a
            failure's exit, so a host retry resumes from the partial there, or
            makes its first one there, and a failure clears it there) and after the
            download, and publishes there from its partial, its record and lock
            following (heldLock.follow), never downloading again. A folder
            "renamed" by a copy and a delete (a move across filesystems) leaves
            a copy of the lock file, not the one held: the fetch takes the lock
            there anew before it moves (followLock, one ceiling's wait for a
            holder, then write_failed where it was) rather than go on with
            none. A re-take never makes the episode's .audiosilo folder, and at
            the path it holds already never the lock file (takeLock without
            create: the file was there, so one gone is a folder being deleted,
            and an rm -rf would find it made again); nothing is made and the
            fetch goes on there. At a new path with no .audiosilo folder
            nothing is made either, and the follow fails write_failed rather
            than go on there holding no lock. A folder put back from a copy between two host
            attempts is caught by settle too, which follows when the lock file
            at the path is not the one held (heldLock.held), so the next
            attempt never appends under a copied lock. A partial that is not
            at its path is followed every 10 s, the wait doubling up to 5 min
            while a follow finds no new place (a show folder deleted outright
            costs each one a search of the library). After the download the
            partial is hashed again (written, podcast.Prove) before the probe:
            a copy of
            the folder made over it in place (cp into the same folder) rewrites
            the open file, the same inode, so no check by path sees it, and a
            partial proven not as written is downloaded again from byte 0,
            once, then write_failed. One that could not be read to tell (a read
            the library failed, a folder renamed between the follow and the
            read) is not a changed one: the show is followed and the partial
            read again, four reads 1 s, 2 s and 4 s apart, then write_failed
            with no second download, the whole download kept (resume-at-total:
            its record has Offset == Total and the hash it was written with,
            checkpoint.complete; run's exit and Run's Abandon leave it). The
            next attempt verifies it and publishes it with no GET; one proven
            changed by then is downloaded again from byte 0, once; it is never
            published unverified. The record names the enclosure it came from
            (Source, the URL's hash, never the URL, and SourceLength when the
            feed gave one): a feed that has since moved the episode's audio
            (another URL) or remade it (another length, both known) under the
            same episode id has it cleared and downloaded again from byte 0,
            or failed write_failed (errPartialStuck) when the clear cannot
            remove it; a record from before Source is verified by its hash
            alone. So does every kept partial (BR-PODCAST-4): one is resumed
            with its ETag only from its own enclosure (resumes), else cleared
            and downloaded from byte 0 in the attempt's one GET (stuck:
            write_failed, errPartialStuck); a URL whose query alone changed
            (signed or tracked anew at each fetch) still resumes while the feed
            gives one known length both times (SourceBase, the hash of its
            podcast.EnclosureBase: a path naming no audio file keeps its query),
            the strong ETag still proving the
            bytes; a whole download, published with no GET, never takes that
            leeway; a record from before Source resumes on its ETag alone. A
            private feed that does not answer just now (its fetch's dns,
            network, timeout, 429 or 5xx: netguard.Retryable) says nothing of
            a kept partial: run's exit keeps it with its record (unresolved,
            keepsPartial) and the next attempt resumes it; any other failure
            to resolve the enclosure (the feed gone, no enclosure for the
            episode) clears it. Nor does the episode's host say anything of it by
            breaking the last try off (netguard.Retryable) or taking longer than
            the ceiling: the partial is recorded as it is by then and kept (errInterrupted,
            bridge#224; its size checked before a resume, as any), but for one
            two jobs in a row added nothing to (checkpoint.Idle: a host that
            does not serve a range), which the next downloads from byte 0. Any
            other answer of the host (a 404) clears it. A cancel (the runner's Abandon) or
            invalid_audio still clears it, as does the day-old cleanup. Never downloaded again either when its
            folder no longer holds the show (a
            folder deleted outright, another show's at its name: the partial is
            gone, and the fetch fails as the publication would rather than
            download into that folder). A failure before the download whose
            lock file moved with a folder renamed by hand lets go of it where
            the show is now (episodeAt at the exit, unless the exit's settle
            followed the show already), its file removed. The exit's settle is
            bounded by one ceiling. Under the
            episode's lock its own record moves even when a duplicate claim's
            open row names it (adoptOwn, also after a relocation before the
            download); one of the episode at the new path already wins and
            the old one is cleared with its partial, never the partial the
            download is writing. A record there that is not the episode's
            (another episode's, or one that cannot be read) costs the fetch
            nothing of its own, nor does a records folder that could not say
            whether one is there: the start asks again once
            dropStaleCheckpoint cleared another episode's, so the fetch
            resumes from its own partial, and the end once more, so no record
            stays under a folder that is gone. The hourly sweep (SweepPartials)
            first drops the day-old records of no running download whose
            folder is gone, holds another show or holds the show taken in
            under another spelling, and those no job could resume or clear
            where they are (outlived: a show folder the Bridge may not search,
            a partial that cannot be opened, EIO/ESTALE/EACCES, or of
            another size than the record's, a whole download never read
            back), their partials left on disk
            unrecorded and logged (sweepRecords, which takes no episode lock
            and so reads the open jobs again just before each drop; a failure
            of the library folder's own listing (RealName) tells nothing; a
            folder that cannot be read
            for any other cause keeps them, as does a record whose partial is in a folder of its
            show renamed by hand and not taken in yet, which that take-in
            moves, and nothing goes while the library's marker is not there),
            with their validators (one a moved record still names stays,
            validatorNamed): an early end
            (an episode found installed, a file in the way) or a take-in that
            could not move one leaves it there, and cleanOwned reads a show's
            records by its folder; the partials, unrecorded then, are swept
            once old. A show folder that cannot be read and whose show no
            other folder holds is searched for once a minute (lockShow's
            unfound, on the monotonic clock): the jobs meanwhile fail as the
            first did without another look at every show folder. One the Bridge stops
            meanwhile keeps its record (read, not loaded, at the stop), and
            the resumed job goes on from the partial there. An episode path the
            server answers not_indexable (its show folder renamed since the
            server read it) is indexed by rescanning the show folder. The
            link retries a show rescan. Episode rescans use a shorter budget
            (askRescan, link.Backoff:
            its Retry-After, else jittered backoff starting at 1 to 2 s and doubling;
            3 asks, each wait at most 30 s,
            as audiblejob's enrichment). One an episode's rescan could not wait
            out (its tries spent, or a stop or the episode's ceiling while it
            waited) leaves the saved episode for the show's next poll's rescan
            (isIndexed) and the fetch succeeds, never index_failed (a retain
            then leaves its other deletions' rescans to that poll too, rather
            than wait again for each). A poll's show rescan waits on the same
            budget and can leave it to the next poll, even if the feed then
            answers 304. A subscribe
            needs its first index and passes a lasting limit to the runner.
            A saved feed.json over
            the read cap fails as too_large, not write_failed, in words of its
            own (podcast.ErrSavedTooLarge: the show's saved feed.json, not the
            feed, which a retain never reads). A new show never
            takes the old name of a renamed folder not taken in yet (find
            answers those names): the server indexes that name as the renamed
            show until its rescan.
            The library's entries are read by name (readDir), so which of
            several folders a job picks never depends on the listing order.
            Subscribe implements ParamSealer and Abandoner: job credentials are
            sealed before persistence, resumed from the vault, resealed under
            the show id on success, and removed at every terminal job end.
            A 304 never rewrites feed.json or artwork. Both handlers preserve
            retained fetch metadata and recover show journals before writes.
            Fetch downloads outside the show lock, rehashes proven partials,
            seals validators, probes local descriptors and confirms its lease
            before publication. No checkpoint clear removes a partial a pending
            install journal stages (journalStages): RecoverShow installs it
            (or, with it gone, drops the journal).
            Per-path process and OS file locks prevent overlap across
            reclaimed jobs. Retain hashes local candidates and fails closed on an
            unavailable, stale or protected aggregate. Snapshot freshness lasts five
            seconds from request dispatch on the Bridge's monotonic clock;
            checked_at does not time freshness, but it must lie within five minutes
            of the Bridge's clock (replyWindow, bridge#13): a reply held or
            replayed on its way grants nothing, and a Bridge whose clock is
            further off deletes nothing (a warning in the log, on the page's Logs tab). Old cleanup
            uses only owned checkpoint/trash records, checked mappings and no live matching job
            (a trash manifest naming a gone middle folder of the show's is its own and
            goes at the same age, podcast.RehomeTrash);
            then sweepPartials (bridge#87; also after a mapping check, SweepPartials, at most
            once an hour, sweepEvery) removes a show's unrecorded partials: regular files
            directly in a folder holding a feed.json named .audiosilo-tmp-<24 hex>
            (ownedTempName), older than partialMaxAge (24 h, past the longest download), whose
            name no checkpoint record of the pairing holds, in a show with no running job and
            no pending *.publish.json journal; never a link or a file under one. The open jobs
            and the records are read show by show, only for a show holding such a name, and
            nothing goes while the pairing's token can't be read. A job claimed
            before its library's mapping check (a start or re-pair) waits for it
            (CheckPoll). A fetch's download records are kept under the pairing
            its claim was made under (BR-LINK-RULE-2): SealParams records that
            pairing's hash in the claim's params (bridge_server_hash, never on
            the page: podcast.RedactParams; no secret, so NeedsClaimRow is false
            and a claim the store could not record still runs), forJob keys the
            job's records by it
            (claimHash; a claim from before it, or made while the token
            could not be read, or resumed on its own pairing under a new
            token (a refused token's re-pair), pins the hash its run starts
            under: runView), and each record names the mount it was written under
            (checkpoint.Mount). A fetch whose pairing ended (unpaired, or paired
            again with its server or another) saves no record after it
            (identity_changed); its run's exit clears its own partial and record
            under the lock it holds, and its Abandon (abandonEnded, only when the
            server token could be read to tell) clears the claim's records of
            the episode, their partials and ETags at the records' mounts while
            the library's marker is there, never through a mapping no longer
            the Bridge's, then the ended pairing's records folder once empty;
            the pairing now's records of the episode are another folder's and
            stay. A subscribe's 3-minute ceiling starts once it holds the
            library lock and again once it has the feed, a poll's once it has the
            feed and its show's lock again (the mapping wait with the first lock
            wait, and the second lock wait, get one more each; the feed's own
            fetch has netguard's PatientLimit, so a slow feed takes nothing from
            its save). A poll lets its show's lock go while it fetches the feed
            and reads the show again under it for the save, so a slow feed never
            holds up a download's publication or a retention check, and what they
            save meanwhile is kept; a feed address or a later answer of the feed
            a follow saved meanwhile stands (bridge_lost), and so does the
            address a poll moved the feed to while a follow of the show asked
            the old one (errFeedMoved, bridge#220). Artwork gets at most
            a minute and half the time left; a follow that fails before
            feed.json takes back the folder it made. A poll asks for a rescan of
            any show the server hasn't indexed since
            this start (one a failed job left owed), 304 or not. An
            itunes:new-feed-url never names a URL the show moved away from nor
            takes https to http. A cover deleted by hand is fetched again, subject to durable artwork backoff.
            No failure-only feed timestamp churn and no artwork work on 304.
            Failure codes (server#403; the server counts only the feed's toward a
            failing-feed notice): the netguard's code as given (a refused
            connection is network, not timeout); a local fault before the fetch
            (show path, unreadable feed.json, bad params) is write_failed; the
            Bridge's own deadline or stop outside the fetch is bridge_lost, as is
            a server out of reach at a commit's lease check or a retention read
            (leaseFailure; never network, the feed's or the episode host's). An
            episode download's ceiling is its timeout wherever it surfaces (the
            budget's cause, errOverBudget; a probe it stops answers the context's
            error, not invalid_audio, and a lease check it cuts is no lost claim,
            identity_changed), a retry wait it cuts included; a download the
            job's end (a cancel, a lost lease, the Bridge stopping) cuts short
            with another try still to come, in its retry wait or once the host
            has answered, ends as the stop (stopped: timeout, as netguard
            reads an ended context, worded as the stop and not as a feed that
            did not respond), never on the host's last http_503 or 429, which
            the server would count against the feed for a cancelled job
            (BR-PODCAST-4); an answer no try would have followed (the last
            try's, a 404) stays the host's; its own faults (no streamer, its
            partial) are write_failed. A partial proven changed or barred to the Bridge
            (gone, not a regular file, EACCES/EPERM as a lasting fault, another
            size, shorter than its prefix: partialLost, errPartialChanged)
            restarts the episode from zero once per job first, checked before
            the ranged GET so no request is spent on it; one the restart (or
            the start's clear of a partial of another size or source, or of
            another episode's left at the path (dropStaleCheckpoint), a host
            retry from zero, a resume the host did not prove or answered from byte 0, or the restart
            of a partial changed on disk while it downloaded) cannot remove fails
            the attempt write_failed (errPartialStuck), never a download
            beside it, its record left for the next attempt or the day-old
            cleanup, which drops the record then even when the partial stays
            (cleanOwned, sweepRecords; cleanOwned runs only in a show folder
            retain may write, so a folder the Bridge may not write keeps its
            records until it may again). One that could not be
            opened or read to tell (a share's hiccup: errPartialUnreadable) is
            never cleared: at the start
            (loadCheckpoint) the job fails write_failed with no GET, in the
            download the attempt is tried again as a host's failure is, and a
            job that ends so keeps the partial and its record (run's exit,
            Run's Abandon) for the next attempt. Clearing a checkpoint removes
            its partial on podcast.LstatRegular, never an open, so an
            unreadable one is not left behind, and keeps the record and
            validator (for cleanOwned) when the removal fails or the check
            cannot tell: a later clear
            in the job tries that partial again before dropping the record, and
            so does a new download's checkpoint, which never overwrites the
            record while that partial stays (that download goes unrecorded). An episode host's 410 is gone, like the
            feed's (the server: no longer available). A poll's params may carry
            `scheduled` (the server's scheduler); read leniently, it changes
            nothing here.
  -- Phase 4a: Audible (imported from audiosilo-manager with its history) --
  audible/  the native Audible client (the manager's, ported as is, then extended):
            NewPKCE + NewDeviceSerial + BuildAuthorizeURL (the browser half: the user
            signs in at Amazon and pastes back the /ap/maplanding URL, ParseAuthCode)
            -> Register (code + verifier -> Credentials: access/refresh/adp tokens,
            the device RSA key, serial, customer id, marketplace; device named
            "<first name>'s AudioSilo", DeviceName); signed calls (sign.go: RSA
            PKCS#1 v1.5 over method, path?query, date, body, adp token; no bearer);
            Library (pages of 1000, deduped, bounded at 250 pages; UnavailableReason
            says show/periodical, preorder or no download rights, checked in that
            order (see Preorders below), so only a preorder sets Record.Preorder; a release date in 2100
            or later, or more than 2 years ahead, is a placeholder (Audible sends
            2200-01-01 for some old titles): issue_date stands in, else no date,
            which reads as released; such a title logs its raw date, delivery type
            and rights once through WithLogger, never a token or the customer id); LastPositions
            (25 ASINs a request, split on a 400; a failed batch ends the read and
            the places read before it come back beside the error, bridge#50; an
            ASIN still refused 400 asked alone is left out like one with no place
            once another list of the read was answered, logged through WithLogger,
            else its 400 is the read's error at the end of its batch;
            Position{PositionMs, LastUpdated},
            last_updated read as UTC, zero when absent) and SetLastPosition (needs the
            ACR, ContentACR); License + DecryptVoucher (AAXC key/iv) (AAXC only: the
            manager's AAX activation bytes and its sims series watch were dropped on
            import). Phase 4b: Client.License(ctx, asin) answers a License {URL, Key,
            IV, Size} that redacts itself (String, GoString, LogValue; MarshalJSON
            refuses), ErrNotReleased / ErrNoRights / ErrDenied from the denial's
            reasons (a voucher that won't parse says so without its bytes),
            ErrDRMFree for a title granted only as a DRM-free MP3 (drm_type Mpeg,
            no voucher: not a denial);
            4b owner fixes, the DEVICE PROFILE (profile.go): since about September
            2026 Amazon denies every license (Membership/RequesterEligibility,
            Ownership/CustomerThrottled, Client/RequesterEligibility, the customer id
            quoted) to a device registered with the older iPhone profile (app 3.56.2,
            iOS 15/17, software 35602678, a 32-hex serial) and grants one registered
            with app 4.60, os 26.2, software 46000856 and a 40-character [A-Za-z0-9]
            serial (mkb79/Audible#909 and PR #910, Libation agrees; listing still
            works on the old one). One constant set (appVersion, osVersion,
            softwareVersion) serves register, the token refresh and deregister;
            NewDeviceSerial draws 40 letters and digits from crypto/rand;
            ProfileVersion ("4.60/26.2/46000856") is recorded in Credentials.Profile
            at Register (IsCurrentProfile; "" is an earlier sign-in). Changing the set
            flags every account registered before it. userAgent (every signed call
            and download) is built from the same set: "Audible/<softwareVersion>
            CFNetwork/<cfNetworkVersion> Darwin/<darwinVersion>" (iOS 26.2's
            3860.300.31 and 25.2.0, pinned beside osVersion and changed with it),
            never audible-cli's old Darwin/20.6 one (mkb79/Audible
            0.13.1 sets none on API calls). denialKind checks the
            customer's throttling (customerthrottled, "being throttled") FIRST, as
            ErrThrottled (a bare "Throttled", a rate limit, stays ErrDenied);
            Client.Title(asin) (GET /1.0/library/{asin}, ErrNotInLibrary on 404);
            Decrypt(ctx, ffmpeg, in, out, lic): ffmpeg -audible_key/-audible_iv -c
            copy -f ipod, its stderr redacted of key and iv (case-insensitive: ffmpeg
            echoes a bad key value). The manager's Source.Acquire went (audiblejob
            runs the steps). FINDING (ffmpeg 7.1.1): an UNENCRYPTED MP4 passes
            through with the audible key and iv set (exit 0, chapters kept, audio
            bit-identical; TestDecryptPassesAnUnencryptedMP4Through), so the fake
            serves a plain .m4b and the real decrypt runs unchanged against it.
            Phase 4a additions: RefreshAccessToken (POST /auth/token) and Deregister
            (POST /auth/deregister, bearer, deregister_all_existing_accounts false:
            only this device; refreshes an access token within 2 min of expiry
            first; the caller forgets locally FIRST); Download resumes a partial file
            with a Range (206 from its end appended, anything else starts again, a
            416 at its size is done) and refuses past MaxBytes (default 4 GiB) keeping
            nothing. Phase 4b: a partial resumes only with its state file
            (StatePath: dest+".state", {size, etag, last_modified, complete}, written
            before the body; complete once a download of a known length ended whole,
            and a 416 with no Content-Range keeps the partial only then, bridge#157)
            agreeing with DownloadOptions.ExpectedSize and holding a
            validator or a size; the Range carries If-Range (a strong ETag, else
            Last-Modified), so a 200 replaces the partial, and a 206 at another
            offset or for another total starts again; BeforeWrite(total, held) lets
            the caller refuse (free space) before a byte is written; a short body is
            io.ErrUnexpectedEOF (a 200 with no length is held to ExpectedSize, so a
            body cut short still fails); a restart (a 206 or 416 for another file)
            first removes the partial, and one it can't remove ends the download
            (never the same Range again); each attempt runs under a stall watchdog
            (downloadStall, 2 min: no answer, or no byte of the body) that ends it
            as ErrStalled, the partial kept for the caller to resume; RemovePartial
            deletes both files; a ctx cancel stops it mid-body, its errors never
            naming the presigned URL (a request that got no answer, or a URL that
            doesn't parse, names its URL without the query, and a cause that quotes
            a URL itself, a bad redirect's Location, is left out); every call backs off
            on 429/503 (Retry-After seconds or date, else 2 s doubling, 4 attempts,
            a wait over 2 min fails at once, a huge value too), each attempt signed
            afresh;
            HTTPStatus(err) and IsRefused(err) (401/403 on a signed call: the account
            must sign in again); Endpoints {Amazon, AmazonAPI, API} injectable through
            options (WithEndpoints, WithHTTPClient), EndpointsFor(marketplace) the
            real ones. CREDENTIALS ARE FULL AMAZON ACCOUNT ACCESS: they live only in
            the vault (sealed Credentials.Marshal JSON), never in the store, job
            params or results, logs, the heartbeat or agent staging; errors carry
            Audible's answer, never a request body or token. That answer passes
            RedactAccountIDs (redact.go) as it becomes an error (snippet, a
            license's denial reasons): customer ids (labelled, or A + 10 or more
            capitals with a digit), amzn1.* ids, device serials, emails and tokens
            go (a serial: labelled, 32+ hex, or 40 letters and digits; a token: an
            Authorization header's credential whatever its shape, an unlabelled
            Bearer/Basic one unless it reads as a title's or a path's words
            (bearerWords: starting with a capital, each "/" part letters, an
            optional capital then lower case, or the last a file name, or a
            joining word like "of"; a lower-case credential goes; never after a
            "/"), a labelled secret (a compound key's last word: device_private_key,
            website_cookies, csrf_token, or camelCase, DevicePrivateKey,
            csrfToken: camelSecret) quoted (an unclosed double quote takes the
            rest), with no space after its ":"/"=", or after a space unless label
            and value sit inside a title (titleSecret: after a capitalized word, the
            value a title's words that go on after it), a cookie label's structure
            whole (redactCookieBlocks: "website_cookies": [...], map[Cookie:[...]]),
            every pair of a Cookie/Set-Cookie header or cookie=... value (its
            attributes stay); a label
            right after a "/" is a path, not a key; bridge#47: "Basic Economics",
            "The Password: A Novel" in a path stay, "password: hunter2", "Password:
            Swordfish", "Bearer abc123", "bearer abcdefgh" go), the ASIN
            (B0..., 10 digits) and the reason stay; RedactKnown and
            Credentials.Redact also remove the account's own customer id and serial
            BY VALUE (a license's denial detail; audibleacct's Service wraps every
            error it answers with creds.Redact); audiblejob's job
            errors and recorded poll failures pass it again, and a Failure
            message the errors it quotes (and an unavailable reason), never its
            library paths or titles, which the shapes would cut words out of
            ("Basic Economics") (RedactedError keeps errors.Is). The per-book key/iv are
            in ffmpeg's argv (visible in the container's process table): accepted.
            Preorders (orders.go; the 2026-11 real-account evidence): a pending preorder is NOT in
            the library (GET /1.0/library lists none, /1.0/library/{asin} is a 404) until released;
            Orders reads GET /1.0/orders (about six months, one page, every query parameter
            ignored and any response_groups a 500, so none is sent; follows max_number_of_pages
            only when over 1, bounded at 20, stopping at a page that adds nothing), decoding only
            date, preorder, state, detail_state and items' asin (never a payment field);
            Order.PendingPreorder is preorder AND state ORDER_PENDING_PREORDER; Order.Delivered is
            ORDER_CLOSED with detail_state ORDER_SUCCEEDED. Products reads the
            catalog (GET /1.0/catalog/products?asins=, batches of 25 split on 400/414 by splitOnOverflow, shared with LastPositions, an ASIN the
            batches left out, answered without a title, or held by a batch that failed (unless
            Audible asked to wait) read alone at /1.0/catalog/products/{asin}, an unknown one left
            out; a single read failing, or a wait, ends the reads and returns the records read with
            the error) with contributors,product_attrs,product_desc,series (title is null without
            product_desc), as records like the library's. unavailableReason checks show/periodical, THEN a
            plausible future date (PreorderReason, a pre-order whatever its rights say), THEN the
            rights.
            Phase 4c: a 414 splits a lastpositions batch as a 400 does; RetryWait(err) reads a 429/503's
            Retry-After (kept on the error, read up to a day); the identity calls (register, token,
            deregister) send the profile's userAgent too (bridge#46); ContentACR's answer with no acr
            (a 200 denying the license) wraps the denial's kind as License does, and IsDenial(err)
            says whether an error is one of the four.
            Deps: stdlib + progress + source + timeutil.
            Build tag audiblefake (never in a release build or image; fake_off.go /
            fake_on.go): AUDIOSILO_BRIDGE_AUDIBLE_FAKE_URL points every endpoint at the
            fake (FakeURL() is "" without the tag, a test holds it) and
            AUDIOSILO_BRIDGE_AUDIBLE_RECORD_DIR wraps the default transport in
            audiblefake.Recorder.
  audible/audiblefake/  ONLY with -tags audiblefake: the Audible fake (httptest or
            cmd/audiblefake). Synthetic fixtures (fixtures.go: 30 made-up titles, 22
            available, 4 preorders, 4 unavailable; 7 places): /ap/signin redirects
            to its own /ap/maplanding with a code bound to the PKCE challenge;
            /auth/register checks verifier and client id and issues a device key;
            /auth/token; /auth/deregister (this device only, recorded); signed calls
            verified against the issued key (unknown or deregistered 401, Refuse()
            403); library paging; lastpositions 400 over LastPositionsMax (10);
            PUT lastpositions recorded. 4b owner fixes: register records each
            device's profile (Registration: serial, app/os/software versions) and
            licenses only the current one (ProfileApp/OS/Software, its own copy so a
            one-sided change fails the tests, and a 40-alnum serial); any other
            device lists its library but every license is Denied with the three
            throttled reasons (its customer id quoted, to prove the redaction);
            OldProfile() and POST /_fake/old-profile age every device registered so
            far. Phase 4b (content.go): GET /1.0/library/{asin};
            POST /1.0/content/{asin}/licenserequest (Denied for not owned, a preorder
            not released, no download rights; else Granted with a voucher sealed
            from the device type + serial + customer id + asin, the key and iv
            FakeKey(asin) gives, an offline_url on the fake with a one-license token,
            content_reference's size and acr); GET /_fake/content/{asin}.aaxc (the
            embedded testdata/fixture.m4b, 30 s, three chapters, retagged per title
            by ffmpeg when there is one; http.ServeContent with an ETag, so Range
            and If-Range; 403 once expired). Controls: Calls() (Licenses,
            Downloads with their Range/If-Range), /_fake/calls, /_fake/refuse,
            /_fake/titles, /_fake/cut?after=N (CutNextDownload: the next download
            drops after N bytes), /_fake/expire (ExpireURLs), /_fake/release?asin=
            (Release: a preorder out today). Phase 4c: each PUT lastpositions is
            recorded with its time (put_positions[].at on /_fake/calls), POST
            /_fake/position?asin=&ms=&ago= (SetPosition: a place heard on another device) and GET
            /_fake/positions (every place it holds).
            Preorders (orders.go): the library lists a fixture preorder only once Released
            (until then /1.0/library/{asin} is a 404 and its license NotReleased); GET /1.0/orders
            lists every fixture title ordered within OrdersWindow (183 days: a title bought at
            release, a preorder 40 days ago, pending until Release closes it) plus
            CancelledPreorder (ORDER_CANCELLED), orders and items with synthetic payment fields, a 500 on any
            response_groups; GET /1.0/catalog/products(?asins= | /{asin}) answers every fixture and
            the cancelled one, title only with product_desc, 400 over LastPositionsMax ASINs.
            Recorder: the owner's recording transport, a 0600 JSON-lines file per
            run (named by the time to the nanosecond, the pid and a per-process count), scrubbed AS IT WRITES (secret keys and the customer, device and
            token subtrees redacted, an order's payment fields and any price too, headers from an allowlist, signed CDN queries
            dropped, unparseable bodies by size only); a test runs a whole flow
            through it and finds no credential. Never imports audible (audible's
            tagged build imports it).
  audibleacct/ Phase 4a (decision 19): the Bridge's Audible accounts. Start(marketplace)
            makes a sign-in: a PKCE pair + device serial held IN MEMORY only, for
            LoginTTL (15 min; at most 8 at once, the oldest dropped), and the
            authorize URL. Finish(login, pasted redirect URL, Mapping) checks the
            mapping and the code first (a page without a code keeps the login),
            then spends the login, registers the device, records the mapping on
            the server (PUT account) BEFORE sealing anything, seals
            Credentials.Marshal() as audible_<id> and records the row; any step
            after the registration that fails deregisters the new device again
            and puts back what it changed (best effort, as the failed call may have
            been applied): a new account DELETEd on the server, an existing one's
            earlier sign-in back in the vault and its earlier mapping PUT again
            (when it was mapped on this server, or recorded before its server's id
            was known; mapped on another known server, the copy this sign-in PUT on
            the paired one is owed a DELETE, removeUnkept, which waits for a retry's
            DELETE already on its way: bridge#158; the earlier mapping's PUT again goes under sending too), so a failed sign-in leaves no device and the account as it was.
            Once the PUT is through, the sign-in is kept even if the page goes away (its
            store write runs WithoutCancel, as Map's). A sign-in of an Amazon account already
            here (customer_hash + marketplace) replaces it: same id, the old device
            deregistered after (an earlier sign-in that can't be opened is logged:
            its device stays). Finish runs one at a time from the lookup until
            the row is stored (finishMu; Remove takes it while it forgets locally), so two sign-ins of one Amazon account finishing together
            end as a sign-in again, not two accounts (the unique index backs it). A name the Bridge made ("<person> (<STORE>)") follows
            the person when Map or a sign-in again changes it; a typed one stays.
            Map records a new mapping on the server, then here, under finishMu (bridge#40:
            a remap and a sign-in again or a removal never interleave). A mapping with no
            user name for the account's own person on the same server (the server's people
            couldn't be read) keeps the stored name (Map and a sign-in again), never "". Remove forgets
            locally FIRST (vault, then row), then DELETEs on the server and
            deregisters, run to the end even if the page goes away; either failing
            is a warning for the page, never the account kept. A DELETE the server
            didn't answer stays owed (audible_removals, on the pairing that
            recorded it): a heartbeat the server answered sends one that is due,
            in the background (RetryRemoval, no lock; never one already on its
            way, Remove's own included: sending); a 2xx or the server's 404
            unknown_account clears it (link answers both nil; a bare 404, a proxy's,
            is retried: bridge#158), a refusal (another non-transient 4xx) drops it
            with a warning, anything else (a 401 too: a refused token doesn't end the pairing) backs off a
            minute doubling to an hour (a longer Retry-After, at most a day,
            wins), given up with a warning at the 168th failure (about a week
            of a server that is up), and one cut short by a stop stays due; another
            pairing's are dropped unsent. A removal while the token is refused
            is owed on the pairing too (the app passes the refused link,
            Conn.pairedClient), and so is a failed sign-in's new account the
            server may already hold (Finish's rollback, removeUnkept). An
            account mapped on another server (both server ids known) is removed
            here only. A sign-in again after a removal always gets a fresh id,
            so a late DELETE never reaches it; an id a rollback owed a removal of
            while it stays in use (mapped on another server) has that removal
            ended by its next mapping on the pairing: the store write that
            records it here (remapAudible, in its transaction) after the PUT
            (putMapping, under sending from before the PUT until that write: a
            DELETE already on its way is waited for first, and no heartbeat's
            goes in between: a retry reads its removal again once marked). A retry
            whose account is mapped here on the paired server (or has no known server
            id) ends the removal unsent: none should be owed (the mapping's
            store write ends it), and a leftover's DELETE would take the mapping (bridge#158).
            One on a link that doesn't know its server's id yet (a retry started before
            learnServerID kept it, or one whose ask failed) of an account of a known
            server stays owed, unsent, for a heartbeat's link that knows the id (each
            beat asks until one does; only a link that knew it owes such a removal, and
            the pairing keeps it): bridge#192. Remove, whose account is already
            forgotten here, and a failed sign-in's rollback still take a link of no id
            as the paired server's.
            Library opens the
            sign-in and lists the library through Service (audibleacct.Audible(opts...):
            the audible package; a stub in tests), which answers ErrRefused on a
            401/403 signed call: Library lists again when a sign-in again replaced
            the device meanwhile, else records the refusal (RefusedText) and runs
            OnChange (the heartbeat's checklist). Preorders(id, library) (preorders.go): the
            pending preorders a poll reports beside the library: the orders' pending-preorder
            items the library doesn't list (the library wins), remembered in audible_preorders,
            described by the catalog every poll, as records with Preorder and PreorderReason (an
            undescribed one by its ASIN alone). Dropped when the library lists it, its order is
            seen cancelled (neither pending nor Delivered, none pending; a Delivered order,
            ORDER_CLOSED + ORDER_SUCCEEDED, keeps it until the library lists it, so it never
            drops out of a final poll in between, but only DeliveredDropAfter, 14 days, from
            the later of its last-seen-pending time and its release date: bridge#60, a refund
            or a release under another ASIN; on the first poll after one
            DeliveredDropAfter or more since the last, one it would drop counts from
            now instead, its close unknown: bridge#64), a listing reaching back past its order no
            longer holds it in any state, or PreorderDropAfter (30 days) after its release date (one the catalog
            never dated counts as released two years after its order was last seen pending). Never
            fails: orders or catalog failing is one warning each and the remembered ones are
            reported (with the last description; a catalog failing part way describes what it
            read; Audible asking to wait on the orders spares the catalog); a store read failure
            writes nothing back. Orders and
            Products use the sign-in without recording a refusal. RememberedPreorder is a
            remembered preorder's record: the import's fallback when Title answers
            ErrNotInLibrary (it then says not_released; Title itself answers as Audible
            does, bridge#60). Phase 4b: Title and License go
            through the same signed path (Manager.signed: open the sign-in, call, on
            a refusal retry once with a newer sign-in, else record it); Download
            only opens the sign-in (its 401/403 is an expired URL, the import's to
            license again, never the account's refusal). 4b owner fixes: a license
            denied as audible.ErrThrottled is a refusal too (signed retries it with a
            newer sign-in, else records refused_at with ThrottledText and answers the
            denial, not ErrRefused); Throttled(a) reads it; a poll keeps it, only a
            sign-in again ends it (no new wire field: the page's refused). A refusal
            is recorded under finishMu and only while the refused device is still the
            account's (a sign-in again that stored a new one meanwhile isn't marked);
            any answered signed call ends a sign-in refusal (RefusedText, a transient
            401/403), never ThrottledText. Finish
            records the device's profile (store device_profile from
            Credentials.Profile); OldProfile(a) (not audible.ProfileVersion, or none)
            flags an account that must sign in again ("Sign in again to keep
            backups working"): the page's old_profile and the setup item
            ("N account(s) need signing in again to keep backups working", not done;
            optional as ever). A sign-in again of the same Amazon account replaces
            the device and deregisters the old one (as before). Errors carry Amazon's or the
            server's answer, never a token;
            tests walk the data dir and the log for every stub secret, and the
            tagged tests run the whole life against the fake. Phase 4c: the refusal's kind is
            store.RefusalSignIn or RefusalDevice (Throttled reads the kind; ThrottledText is copy);
            Positions, ContentACR and SetPosition are the position sync's signed calls, which never
            record a refusal. SettledAccount is Account, read again under finishMu when it reads
            refused: a sign-in again ends the refusal on the server before it stores the new
            sign-in here, and a sync answering the old refusal in between would mark the account
            refused again (an import would fail). A signed call's refusal waits the same way
            (refused, under finishMu): it is retried once with the sign-in that replaced its
            device, one stored meanwhile or storing itself then, so a poll claimed in that window
            lists with the new sign-in. AwaitedAccount is the read under finishMu whatever the
            account reads: for a job about to fail for an account it can't find or one its
            ready check refuses (AccountWhen, the one read the poll, the import and the sync
            make: mapped here; the import's library too; the sync's not refused, so it waits
            at most once, bridge#85). finishMu is the Manager's, so
            these waits follow the job's ctx (a one-slot channel, lockFinishCtx): a cancelled
            job gives up with ctx.Err() rather than sit behind another account's slow sign-in
            (its rollback deregisters past its page's cancel), holding nothing while it waits;
            a refused call that gives up records nothing. Finish, Map and Remove wait as before.
            Deps: audible, link, secrets, source, store.
  audiblejob/ Phase 4a: audible.poll (light lane; params {"account", "template"}
            strict (template, the account's path template, optional, <= 500
            bytes, the server's bound, bridge#47; an unknown field is refused); the server claims it with no
            library). Checks the account is this
            Bridge's and was mapped on the paired server (else fails asking to map
            it again; an account that reads unknown or mapped elsewhere is read again
            first with audibleacct AwaitedAccount, past a sign-in or mapping the server
            has and this Bridge is still storing), lists the Audible library (a refusal is the account's, the
            job just fails) and appends Accounts.Preorders (never fails; a record
            with no title, a preorder not described yet, matches only by its ASIN
            and is never planned), reads the account's books library on the server page
            by page (500, bounded at 2000 pages), skips records without a usable
            ASIN, states them (UnavailableReason "" available, "pre-order"
            preorder, else unavailable with the reason), matches with
            importjob.BookMatcher (how = asin when the book's ASIN is the title's,
            else fuzzy; a book path goes out only as "." (a library that is one
            book) or a clean path below the root, as the server takes); a book
            several titles claimed keeps the match on the one whose series number
            is the book's, else the best score of those not another volume
            (importjob.KeepBest over importjob.NewClaim: Agrees from PositionAgrees,
            Disagrees when the positions disagree or OtherVolume says so and the
            title is not the book's (TitleAgrees), Other when OtherVolume refuses
            a match no ASIN made to a book whose title is not the title's; a match
            to another volume first moves to the library's own volume when it
            holds one (BookMatcher.OwnVolume, Claim.Moved), and gives way to a
            title that claims that book itself (then unmatched, backed up): a tie keeps none unless
            it is one work owned twice, which all keep: dropping it would download
            it again; a preorder gives way before that to a library title that
            claims its book: another edition), the others go out unmatched, with Reason
            link.ReasonContested ("contested", on an available title; 4b's
            back-up-everything skips them) and ContestedPath (the book's path,
            contested_path, omitted otherwise), except a title of another volume
            (Disagrees: plainly not here, no reason). A kept claim that is Other
            goes out unmatched too, with no reason (bridge#162: not on the server,
            so it counts in no Matched and back-up-everything takes it: the
            opening volume's bare title on a numbered sequel's folder is never
            the opener). A title a book's decorated title ends with stays matched to
            it however a store numbers the series ("Footwizard" at 42 on "042 -
            Spellmonger - Book 013 - Footwizard"), with no ASIN. A title marked Not this book (link.RejectedAudibleTitles,
            read after the books; a failure fails the poll, as the books'
            does) makes no claim and gets its own backup plan. Each named, unmatched title (contested included)
            carries Planned (plan.go, titlePlanner): where a backup would go,
            the import's own destination() for the same record, books and the
            params' template (no dest_path: the console's override is checked
            when the backup starts), {library_id, path (after spelled), file, kind
            series_existing|series_new|standalone (the placement's), siblings
            (the series' books listed; for a series the library has none of, the
            poll's other unmatched titles of it: they are planned together,
            Planner.Expect, the first by position series_new and the rest beside
            it, bridge#43), state new|joins|exists|error, conflict
            (exists: file|book|audio, vacant's refusal; error: the message, path
            and file ""), template (as the params gave it), series_elsewhere
            (importjob's PlannedItem.SeriesElsewhere, omitted when none: the
            series folders holding the series under an author folder the plan
            did not join, sent in every state, error included; a server that
            refuses it, 400, gets the call again without it and the rest of the
            poll's calls without it)}; joins = siblings, or
            the path's top folder is a listed book's or (mapped) a folder at the
            mount. Disk checks (spelled, vacant) run only when Options.Libraries
            reports the library mapped (writable or not) at Options.Mount's path,
            through a per-poll dirCache (each folder listed once, a folder that
            doesn't exist never read); otherwise the books listing alone (a
            listed book's folder, in any case, is exists/book). Two titles of
            one poll planned into one folder (two editions at one position, a
            template that doesn't tell them apart): the first plans as if alone,
            each later one is exists with the conflict its backup would meet
            once the first is there (file for the same file, else audio;
            titlePlanner.claim), since the import places a title in a taken
            folder nowhere else. No Amazon request. Cuts a title's authors to 20 (the
            server refuses a whole call over more), PUTs the titles in calls of 500
            under ONE poll id (job, attempt and a random suffix), the last final (an
            empty library sends one empty final call, so the server marks every
            title gone), then Enrich (enrich.go) for each matched book without an
            ASIN that no second title claimed (counted from the claims: contested), no preorder matched
            (not out yet: another edition), whose title is not another volume
            (OtherVolume: the exact same-title check; Other titles kept no
            match), not moved to its own volume (Claim.Moved), and the spans
            agree (importjob.SpanMismatch).
            A folder at the first volume's position may hold that volume alone.
            Enrichment is PACED: one PUT per 200 ms, a 429 waits
            its Retry-After (else 1 to 2 s with jitter, doubling) and halves the pace (to 2 s at the
            slowest), and a wait over 1 min, 5 429s in a row or 10 min of
            enriching leave the rest to the next poll (enrich_deferred: those books
            still have no ASIN, so the next poll picks them up); asin_set and a
            moved book are skipped, other failures counted (enrich_failed). Polled/Failed record the account's outcome (a
            poll stopped, cancelled or lost records nothing). The result is counts
            only (no titles, no credential). v2.7.0: a refused listing fails coded
            (Failure as result and error: audible_refused with ThrottledText for a
            device refusal, else audible_sign_in; the server reads no poll code yet);
            a title matched to a book whose path is over MaxBookPath (4096 bytes,
            the server's cap) goes out contested with no contested_path (Overlong;
            bridge#56: unmatched it would be a title Back up everything downloads
            again); a fuzzy match on a book the library holds twice
            (importjob.Twins) is kept but never enriched (bridge#40).
            Phase 4b, import.go: audible.import (download lane; one per account at a
            time, a per-account gate; params {account, asin, library_id, dest_path,
            template}, unknown fields ignored, the rest validated). Steps reported
            as progress {step, done, total}: license (also while waiting for the
            gate or the mapping check), download, decrypt, place, rescan, enrich.
            Checks the account (this Bridge's, mapped on this server, else
            unknown_account) and the library (the account's, a books one, mapped
            AND writable at the mount in use, else not_writable; an account that fails
            either is read again first with audibleacct AwaitedAccount, as the poll's, past a
            sign-in or mapping the server has and this Bridge is still storing). A mapping check
            not made yet for that mount is waited for (transfer.MappingPoll, 1 s), no park;
            an unwritable mapping refuses a NEW job at once, while a resumed job,
            and any job at the place step (checked again before the copy), parks
            not_writable (progress.park.code, Reporter.Park) and waits for it to
            come back, then runs on unparked. Each of those mapping looks first
            asks whether the Bridge is still paired as when it claimed the job
            (Job.Under(ImportOptions.Pairing())); once not, the import ends
            (errImportPairingGone) without writing to the library listed now,
            which may be another server's of the same id, and removes its
            decrypted copy and partial download, a stopped or lost claim's
            too (no later claim, under another pairing, may use them), as
            does an import that ends otherwise once the Bridge is paired
            otherwise (run's defer asks Job.Under again).
            Then the title (preorder, or not in the library but a preorder the
            poll remembers (RememberedPreorder), not_released, no rights / not in
            the library no_rights, a refusal
            audible_refused; a license denied as audible.ErrThrottled, the device on
            an older profile, is audible_refused with ThrottledText: "Audible
            refused this device. Sign in to Audible again on the Bridge (Accounts):
            that registers a new AudioSilo device Audible allows downloads to, and
            removes this one." (never "remove it at Amazon": the new device has the
            same name), never no_rights; the account then reads refused, and every
            later import of it fails audible_refused at once, before the title read
            or a license (ThrottledText for a throttled account, else the sign-in
            refusal's; the account read again first, with SettledAccount, since a sign-in may
            have ended it while the job waited for the mapping, or be storing itself, and
            checked as the first read is: none, another server's or another library's), after a
            marker's rescan-only resume,
            until a sign-in again) and the destination (Destination, a wrapper over
            destination(), which also returns the plan's kind and siblings and
            which the poll's plans share: dest_path FIRST, the
            template not consulted, else the template, else Auto from the paged
            books listing's siblings, an empty author folder dropped; a last
            segment ending .m4b, .m4a or .mp4 names the file, another audio
            extension is not_writable, anything else is a FOLDER and the title's
            file name goes in it; transfer.CleanRel's refusals, a hidden segment
            included, are not_writable), spelled as the library spells the folders
            that exist (transfer.OnDisk: the path the server indexes, on a
            case-insensitive disk), all BEFORE the download: a path the Bridge
            can't follow there (a file where a folder goes, a link out of the
            mapping, a folder it can't read) is not_writable, anything at the
            destination exists, and so is a destination inside a book the
            library already has (its folder is a listed book's, or already
            holds audio: a backup is a book of its own, and the server refuses a
            done import whose book isn't the title's). spelled and vacant are free
            functions over a transfer.LibraryFS (the import's methods open the
            mount's os.Root and call them; vacant's exists failure carries the
            conflict, link.ConflictFile|Book|Audio, for the console (conflictOf
            reads it), bridge#47; listedBook is its books-listing part;
            formerDirs adds the folder the destination's was under the name rule
            before bridge#47, found on disk as a name Sanitize now turns into
            the folder's, so a title backed up as "Who Moved My Cheese?" is
            exists, not downloaded again; formerFile does the same for a file at
            the library's root ("{Title}.m4b"), and a name Windows reserves
            ("Con", now "Con_") counts as a former name, bridge#80). License (denials mapped as the title's; a title
            only offered as a DRM-free MP3 fails drm_free: not backed up yet), download to <data>/audible/tmp/<acct>-<asin>.aaxc.part (free
            space: the tmp folder 2.2x the size less what the partial holds, the
            library 1.1x, else disk_full; a free space that can't be read is no
            refusal; a dropped connection, a stall or a 5xx resumes from the
            partial, and only 3 attempts in a row that add nothing to it fail the
            job, so a long download over a link that drops now and then finishes;
            a 401/403/410 licenses ONCE more, then offline_url_expired), decrypt
            (audible.Decrypt to .m4b; out of space or quota, in ffmpeg's words too,
            is disk_full), install (transfer.Local.Place; a read-only filesystem or
            a permission refusal is not_writable), rescan (the placed file; the
            server answers the book path, retried 3 times, link.RescanWait apart;
            failing says the book is placed), enrich (the ASIN; asin_set is enriched false, no failure; 429s
            waited out as the poll's enrichment does, enrichLimit, then enriched
            false). The books of the library the file could join (joinedBooks: at
            its own path, its folder or a disc set's folder above it) each get a
            verdict, the BookMatcher picking that book for the title, the
            book holding no other volume (OtherVolume, the poll's rule), not
            SpanMismatch and not a twin (importjob.Twins,
            bridge#64); the book the rescan answers decides: one of those takes
            the ASIN only on its verdict, any other is new (the title's own, a pack
            placed as a pack included) and takes it, except the parent of a disc
            folder destination: the server joins a disc there only beside another
            disc (indexed or not), so that parent takes it only on its own
            listed verdict, never unlisted (an older marker's included). A joined book
            whose verdict lets it take the ASIN is read again for the title's
            Not this book mark first (unknown_account there fails the import
            as unknown_account; any other failed read, a 429 or 5xx, leaves the
            placed book unenriched, logged, and the import done: bridge#158). Result
            {library_id, path (the book's, from the rescan), files [{path, size}],
            bytes, enriched}; a failure is Failure {code, message} as both result
            and error. The license's key and iv live in memory and ffmpeg's argv
            only: never a log, progress, result, error or file (tests walk them
            all). Cleanup (from the gate on): a stop (jobs.Resumes) or a lost claim
            (jobs.Lost: the server hands the job out again) keeps the partial and
            its state for the next run; a cancel or a failure deletes it; Abandon
            deletes it for a job the runner ends unrun, unless its claim was lost
            or another import of the account holds the gate (tryGate: never
            waited for; the temp files are then that import's, and the sweep's).
            The decrypt goes to <acct>-<asin>.ready.m4b.partial (opened first, so
            ffmpeg keeps its 0644 mode) and becomes .ready.m4b, with a .json beside
            it (server, pairing, the title, the planned placement, size, mtime_ns),
            only once ffmpeg succeeded and it is synced. A stop, a lost claim
            or a temporary placement failure keeps that pair, and so does a 404
            for the job at the lease check (a proxy answers one while the server
            restarts; the start-up sweep bounds a removed job's). Cancellation,
            a permanent refusal of the book or a recorded install clears it.
            The next run with a staged book (readStaged: the same server,
            pairing, ASIN, size and mtime) skips the title read, the license, the
            download and a refusal since. A crash between the install and the
            marker is adopted (transfer.Matches: the same bytes at the planned
            path), marker written. The install links the staged copy where it can
            (PlaceRequest.LinkSource) and confirms the lease just before it
            publishes (BeforeInstall: rep.ConfirmLease, which asks a transient
            answer again inside the lease; a refusal fails the job).
            The account's gate (accountGate) is first come first served: a ticket
            queue, handed on at release, a cancelled waiter leaving its place (or
            passing on a gate handed to it meanwhile); Abandon's tryGate never jumps
            the queue (bridge#157).
            An import waiting for its account's gate gives its lane slot back only
            while the holder holds none (parked, or still reclaiming one: HoldsSlot; gatePoll),
            and holds every audible.import claim while the holder holds none
            (Importer.HoldClaims, jobs.ClaimHolder; the server's claim filters by
            kind only, so another account's imports wait too, and the lane's other
            kinds, LibriVox, still claim): lifted once the holder holds a slot
            again, the waiter goes on or gives up, or after gateHoldMax (10 min) in
            all, waking the runner when the last hold lifts (ImportOptions.Wake): a
            parked holder draws one more import of the queue at most per
            gateHoldMax, never the whole queue; a
            parked import (mapped) gives its slot back and reclaims it before going on. Without a
            dest_path, imports of one pairing and library share a books listing for
            15 minutes (booksFor, the rescanned books refreshed by their page:
            importjob.Listing.BookAt), checking the destination's paths on the
            server before vacant (booksAt: a book there reads the whole listing;
            a disc folder's sibling discs are never asked about, finish's
            parent rule covers them).
            After the install a placement marker
            (<tmp>/<acct>-<asin>.placed.json: library_id, the request's dest_path
            and template, path, size, mtime_ns, the joins' verdicts) is written:
            while the library holds exactly that file (its size, and its time
            within markerSlack, 2 s, as a share may keep it), a retry of the same
            request goes on from the rescan (no second license or download, the
            same result), and a request whose destination turns out to be that
            file finishes it too; a request for another destination places anew
            there (the earlier copy stays); a changed or replaced file drops the
            marker (exists), and one that can't be read now keeps it, failing to
            try again. The result removes it. sweepTmp keeps only
            *.aaxc.part younger than 7 days (PartialMaxAge) with their state, and
            markers and *.ready.m4b (with their .json) as young (decision 6), and
            every file of an import running now (its <account>-<asin> base, an
            atomic write's dot-prefixed temp included, Run's begin..end); Importer.Sweep runs it under activeMu, which an import
            starting meanwhile waits for. The app runs it at start and daily
            (bridge#157: it ran only at start-up). Deps: audibleacct (types), audible,
            fsutil, importjob, jobs, link, mapping, placement, source, store,
            transfer.
  audiblesync/ Phase 4c: an account's places both ways. A title the Bridge remembers as a
            pending preorder (store.AudiblePreorders, 0012) is synced in neither direction: the job
            leaves it out of its params before listing (unlisted, so never read nor pushed;
            Result.SkippedPreorder, its waiting place forgotten) and the push's due skips it until then: the server lists
            a preorder fuzzy-matched to another edition, and Audible denies its content reference.
            audible.sync (light; params
            link.AudibleSyncParams, strict): the account read with audibleacct.AccountWhen (ready:
            mapped here and not refused, so one wait past a change in flight at most); a
            device refusal fails audible_refused (the server stops
            queueing until a sign-in again maps the account), a sign-in refusal audible_sign_in (the
            server keeps queueing: the next poll Audible answers ends it), another server's or none
            unknown_account (after that one read, as the poll's); lists the titles (store.ListAudibleSync) first, then while sync_retry_at
            is ahead ends "waiting" without calling Audible; reads the push's rows, then lastpositions
            (in batches of 25 ASINs, split on 400/414, in a new random order each sync; a 429/503 waits Audible's Retry-After from when
            it came back, at least 2 min; a read Audible stops partway still syncs the places it gave,
            then fails as a whole failed read does, bridge#50; a failure after Audible gave places
            reports the counts so far beside its code and message, the console's "before it
            stopped", bridge#80), skips a place under 1 s, past the runtime (5% + 2 min), older than 85 days
            or within 5 s of the place last written (its echo), posts a listen of no length (from_pos =
            to_pos, started_at = ended_at = last_updated, start jump; id EventID: "aud-" + 32 hex of
            sha256(account|asin|position_ms|last_updated|kind|library_id|path), kind "" or "finish", so
            a re-matched title's place is a new event; last_updated "" when Audible gave none, the form
            the server re-derives to correct those places by the Bridge's sent_at, so TestEventID pins
            its vectors) and a finish at the book's end (98%, or 3 min
            left past 90%), 200 a call; a place answered (not rejected) records heard_ms
            (store.AudibleHeard: it clears a last_ms written before the job began, and an applied one
            drops a place waiting from the row the push had then, or one not further on recorded since
            while the push hasn't written since the job began: it would move Audible back); sync_off
            ends it quietly, user_unavailable fails coded; a rejected duration_mismatch (the book's length
            disagrees with the title's runtime) is counted (Mismatched), sent once a job, never retried
            in it. Pusher (not a job): every PushEvery (1 min)
            per account mapped on the server of the link it pushes on (the id read off that link,
            never apart from it), not refused, not waiting, not paused (in memory: sync_off 5 min,
            user_unavailable or unknown 15 min, the server's 429/503 its Retry-After, at least 2 min,
            a feed 404 for a missing route (not_found or no code: a server before 2.6.0) 1 h with a sync_error saying to
            update, bridge#50, but only the second in a row, 2 min apart: the first is asked again with nothing
            recorded, as a proxy answers a bare 404 while the server restarts, bridge#79; this loop only): reads the feed from push_cursor (it pages in the server's write order, change_seq, and
            may give a row again with updated_at unchanged, so a row is new by its place alone (a new version at the same place is none),
            never its time; the baseline, every read until one reaches the feed's end, takes only rows
            of the last 10 min by updated_at (counted back from the page's server_time, the server's
            clock, else the Bridge's from a server before 2.7.0, bridge#50), history after it is none; a row it fails to record keeps
            the cursor, so the pass reads it again; a cursor the server refuses
            (ErrBadCursor: unreadable, another feed's, past the feed's end), goes back to the feed's start, bridge#50, and that read, push_reread until one reaches
            the feed's end, keeps the baseline's line (historyCutoff: a row changed more than 10 min before push_from,
            moved onto the server's clock by the page's server_time (skew against the Bridge's clock when the
            page came back, not the pass's start),
            is history again whatever its place, so a server restored from a backup has no place
            from before the baseline written over Audible's) and drops a title's place no later than the one last
            read for it (olderThanKnown: updated_at not after row_read, the latest updated_at read for the title's book,
            never moved back by a row written later with an earlier one, server time against server time with no skew (a Bridge clock wrong at the read and put right since
            moves nothing), never at nor row_seen: a place
            another device wrote between the read and the write to Audible, or a re-arm, is new; so a backup's row changed
            after the baseline but older than the place handled since is history too; a row changed since is a
            new place); refused resetStrikes (3) times with no pass between that had its kept cursor taken (a read
            from the start has none to send, so it neither counts nor ends the run, whatever cursors it follows
            to the feed's end; a server refusing even the cursors it
            gave), the account waits resetWait (1 h), logged once, a push_error each refusal from then on,
            until a pass has the cursor kept from the one before taken), skips rows by audible:<account>, keeps a
            row on a title the last sync didn't list for that book pending (listed 0,
            store.PendAudiblePush) until a sync lists it; for the places still for StillFor (3 min, since
            row_seen: the Bridge's clock) it drops one under 1 s, within 5 s of last_ms (debounce) or
            heard_ms (echo) or past the runtime (a book whose length disagrees with the runtime
            never reaches it: the feed leaves it out, duration_mismatch), reads Audible's places once (Positions) and drops one Audible moved on from since
            (over 5 s further on and neither last_ms nor heard_ms: furthest wins, the next sync brings
            it in), else writes it: ContentACR once per ASIN (cached; a cached one a write answers
            400/404 for is read again and the write tried once more), SetPosition. A 429/503 keeps the
            place and waits its Retry-After (at least 2 min) counted from the failure; a 5xx or no
            answer keeps it and leaves the account 2 min (this loop only); another 4xx or a denied
            license (audible.IsDenial) drops it, a throttled device also leaving the account 15 min;
            never a refusal. Health (the job's sync_at/sync_error, the push's push_at/push_error, each
            written by its own side only, bridge#50/#80; the push's error also ends at a pass that
            read the feed and wrote what was due with no failure, as nothing else clears it;
            sync_retry_at, which no later call shortens) feeds the setup item's detail only. A sync_off reply or a changed mapping
            clears the stale sync_error and push_error without recording a successful sync,
            keeping Audible's wait (same device); only a new sign-in (a new device)
            clears the errors and the wait. bridge#51 (v2.7.0): the Audible app may upload the older place it still
            held over one the push wrote; the sync then answers it behind and, when the
            Bridge wrote the title's last place (last_ms), the server row it last read is
            still that place (within 5 s) and Audible's is behind it by more than 5 s,
            re-arms the push (store.RearmAudiblePush: want_ms = row_ms, row_seen the time of the
            re-arm, row_read kept, last_ms -1 so the debounce keeps it, only while listed, nothing waiting, no push and no new row since the job read it;
            Result.Reasserted). The push's read before the write still drops it if Audible
            moved further on. At most once per place the Bridge wrote (reasserted_ms, within 5 s,
            migration 0014; owner decision after review): a sync can't tell the app's stale
            upload from a listener who rewound in the Audible app, so Audible behind the same
            written place again is left alone until the push writes a new place (AudiblePushed
            of another place resets it, as does another book for the title).
            Deps: audible, audibleacct, jobs, link, store.
  importjob/ matching and placement against a library (the manager's, ported):
            BookMatcher over []link.LibraryBook (reused pkg/match.NewIndexWith under
            match.ImportOptions(), the import rules the server's own callers don't
            use: ASIN exact first, then author + series + title tokens; a book in
            several series is a candidate under each; narrators join the person
            gate; an Audible range position "5-6" is matched at its start, so the
            title's "Pack 3" never stands in for it. A listed range such as
            LAM05-06 is eligible for a range starting at 5 or a pack Audible
            identifies by title without a position. The latter needs a unique
            best pack by name and person (two copies of one pack, Twins' key and
            label alike, are no tie: the first is the match). Bounds in its title
            must agree with the folder's range, or with those a labeled pack's
            title or folder states. A single volume cannot claim a listed range
            by words, nor a pack title a single volume. A book labeled a pack
            only by its title or folder ("Four: A Divergent Collection") is
            claimed by a single volume that scores better there than on any
            single, unless it is the series-named opener. A range at 1 that
            found no pack falls back for display to the best single that is not
            the series-named opener (firstRangeFallback). A pack title is a pack
            word (Collection included), a range, a publisher's pack, a complete
            series or collection, or a duology or trilogy (bridge#162), but not
            a trilogy word beside one volume's number ("Shadow and Bone (The
            Grisha Trilogy, Book 1)", a folder "Grisha Trilogy 1 - ...":
            oneVolume, that volume's series, on either side); a library book
            the listing numbers as one volume whose label holds that number
            too (a box set filed at 1 with no 1 in its label stays a pack), or whose label holds those words
            only in a series it is in ("Otherlife Awakenings: The Selfless Hero
            Trilogy"), is no pack by them (marksPack: the series' name), nor is a
            store's title so numbered or so named when it is matched
            (recordPack, the same rule on the title side, in MatchScored;
            SpanMismatch asks it with no position, so a numbered title's
            series pack words still keep its ASIN off a single volume); a pack
            named with none of them, its title only the book's own title or (on
            a series-named opener) a series' name and count or box words
            ("Books One to Three", "3-Book Bundle", "Saga": countTitle; never
            "Book 1" or a store's " Series"; Stories, Novels or Novellas only
            beside a number, "Exhalation: Stories" being one book), claims no
            such book unless the book's title is that form too (packOnOpener)
            and tries the packs by name instead (bestPackTitle: a pack the
            library holds is never backed up again). An exact ASIN still
            wins), MatchScored (the match's
            score, match.ScoreASIN for an ASIN), KeepBest
            (of the claims on one path the single best score keeps it; a tie keeps
            none, unless every tied claim is one WorkKey: folded title, folded
            author set and position, the same book owned twice, and a claim of the
            keeper's work keeps it at any score; a title that folds to nothing has
            no key, nor (bridge#43) a title with no position or sequence that is its
            series' bare name (folded alike, or alike under match.NormalizeSeries, a
            name it reduces to nothing aside), the volumes Audible lists so; 4b owner fixes: when the best is no ASIN match and some claims'
            position agrees with the book's (Claim.Agrees), only those compete, so
            the volume whose number is the book's keeps it even over a higher
            score, else only those not another volume (Claim.Disagrees,
            bridge#162); KeepBest also returns contested: every losing claim but
            one of another volume (Claim.Disagrees)), NewClaim(rec, b, score)
            (Disagrees: the positions disagree or OtherVolume, and not
            TitleAgrees; Other: OtherVolume on a match no ASIN made, and not
            TitleAgrees), TitleAgrees(rec, b) (rec's title words, or for a title
            with no number its CleanTitle words, end b's title or folder; a
            title with a number, or one CleanTitle shortened, may run on with
            no volume's number after it; never the series' bare name, nor bare
            words a series' volumes open with: "Dungeon Lord" in "Dungeon Lord:
            Ancient Traditions"),
            OwnVolume(rec, b, score) (for a match no ASIN made to another
            volume: the book by one of rec's authors at rec's position, or 1 for
            the series' bare name, in rec's series or one named by its first
            words, that is no other volume and TitleAgrees, or is the
            series-named opener), PositionAgrees(rec, b)
            (agrees/disagrees: rec's SeriesPosition as one number against b's
            position in rec's series, else b's main series' only when rec names no
            series or the number is the folder code leading b's folder (bridge#43).
            OtherVolume(rec, b) gates the poll's match and enrichment: the positions disagree, unless
            both titles clean to the same words (one book numbered two ways:
            "New Spring" 0 and 0.5), or b's title is rec's series name and a
            number (1 to 3 digits) other than rec's position, or than 1 for a
            series-named title with none, whatever b's series is called.
            folderCodeIs follows the server's metadata.FolderCodePosition.
            C marks a volume in any named series. Other codes use the series' initials.
            DH06-2019 and DH06-07x read 6. A pack word or a doubled code
            gives no single position. A proper range keeps both ends.
            A franchise's number alone says nothing. A range
            or no number on either side is neither; MatchScored is not gated by
            it), SpanMismatch (protects ASIN enrichment across packs and single
            volumes, including a range record's display fallback, and between
            packs: a range record needs the folder's own range in its series
            (rangesIn; a franchise's range says nothing), not only its start,
            or a labeled pack stating exactly that range, and a positionless
            pack the range its title's bounds name,
            else, stating none, a range opening the series; a labeled pack's
            bounds come from its title or folder, and one stating none is taken
            for the opening pack, so a title naming later bounds keeps off it),
            Twins (the paths of books listed more than once:
            folded title, authors and series alike, positions by value; no
            enrichment by words), Planner (NewPlanner(books), Plan(rec, mode,
            template): destinations only, each item's RelPath, Kind
            (placement.Kind), Siblings (the series' books listed) and
            SeriesElsewhere, over one
            library: AuthorFolders once and the books indexed by normalized
            series, siblings by tolerant author + series in list order (the one
            sibling rule; bridge#47 removed SiblingsFromBooks and the batch Plan,
            which only tests used); with none, Planner.anchor looks the series
            up alone (bridge#67): exactly one author folder holding it whose
            books share any credit with any of the record's Authors (a co-author
            credited first) is joined, series_existing, beside the books of it
            that share one (a genre folder above the authors' holds others'),
            with that folder as the record's author when its name is one of the
            record's credits, else the first credit they share (a template's
            {Author} too); several folders, or one with no credit in common (a
            pen name, an unrelated author's same-named series), are never
            merged: the plan stays as it was and SeriesElsewhere names their
            series folders (path.Dir of each book, sorted, at most
            MaxSeriesElsewhere 5, less the one the plan goes into; books at the
            library's root count for neither; a series name match.Normalize
            drops letters of, non-Latin or accented, is compared whole by
            match.Fold); Expect(recs) names a batch, so the records
            of a series the library has none of (one author by the sibling
            rule, none anchored by the series alone) are planned beside each other, the first by position as its
            series' first and each other one beside the ones before it (as a
            backup in that order leaves them: bookPath, the folder a template
            names alone or the file's, a loose file at the root itself), its
            Siblings the group's others, each placed once, bridge#43; a template
            error keeps the item's Kind and Siblings; AuthorFolders reusing an
            existing author folder spelling. match.CleanTitle takes the store's
            series name directly and drops the adjoining article and separator
            ("The Orchard Cycle: Books 1-3" gives "Books 1-3"). Whether
            the library holds a record is BookMatcher's). Run, the existence check
            and ApplyDestinations went in Phase 4b: audiblejob's import runs the
            steps. The manager's serverapi client went: the Bridge holds
            the paged listing. AllBooks (books.go, LibriVox L6) reads that listing
            whole for audiblejob and librivoxjob (a cursor the server refuses,
            link.ErrBadCursor, sends it back to the start once with the whole page bound again, bridge#50). Deps: link, placement, source,
            audiosilo-server/pkg/match.
  placement/ where a new book goes (the manager's): Auto (series siblings'
            folder and shortcode convention, else author/title) and templates.
            Phase 4b: a generated segment loses its leading dots too ("...And
            Ladies of the Club", ".hack"): a hidden name is never indexed.
            bridge#47: Sanitize drops what an SMB share or a Windows disk can't
            store (? * < > dropped, " as ', | as -, control characters as a
            space, the spaces a drop leaves closed up).
            bridge#80: a name Windows reserves (Reserved: CON, PRN, AUX, NUL,
            COM0-9, LPT0-9, CONIN$, CONOUT$, alone or before an extension, any
            case) gets an
            underscore after its stem; a standalone title Sanitize leaves empty
            ("???") is named by its ASIN (named), and so is a series book's
            with no letter or digit (bridge#111: its series alone would name
            every such edition alike; a title that is its number keeps the
            series name and the number); Suggest drops the book's own
            leading position from its titles as SuggestWith does (bridge#47).
            LibriVox L6 exports Sanitize (librivoxjob names its section files
            with it; an Audible backup's file name, audible's safeFileName, is
            Sanitize too, "audiobook" when it leaves nothing).
  librivoxjob/ LibriVox L6 (LIBRIVOX-PLAN.md), librivox.fetch on the download lane
            (capacity 1, shared with audible.import and an ordinary podcast.fetch:
            one book at a time). Params
            {librivox_id, work_id, recording_id, library_id} (server-built,
            strict; unknown fields ignored). Manifest from the Bridge's OWN meta
            base (metaops.LibrivoxAudiobook: /api/v1/librivox/audiobooks?id=N&
            extended=1&coverart=1, LibriVox's shape; decision 5, the server's
            mirror is never asked) and the work (metaops.LibrivoxWork, works/{id};
            a 404 there is no failure, the project names the folder then). meta
            unavailable (5xx, a dropped connection) is never terminal: each read
            is tried 4 times (5, 10, 20 s apart), then the run fails uncoded
            (keepStaging) with its staging folder and state kept for the next
            attempt; only meta's definite 404 ends the fetch as not_found
            (bridge#69: a permanent 4xx, metaops.ErrRefused, ends it at once,
            uncoded, read once and its staging removed). Every
            section URL must be https on archive.org or *.archive.org
            (AllowedURL, checked before anything is fetched or written, and on
            every redirect through netguard's per-request Allow; never
            librivox.org; a padded URL is refused as it stands, so the check
            and the request see one spelling), fetched by the app's own netguard client (public
            addresses only, not the podcasts' allow_networks). Placement:
            placement.Suggest standalone (an existing author folder from
            importjob.AuthorFolders reused verbatim, else the sanitized author),
            NOT importjob.Planner.Plan: its match.CleanTitle drops "(version 2)"
            and "Vol. 001", which tell two projects of one work apart. Title =
            the work's, or the project's own when the work has more than one
            LibriVox recording; author = the first credit, Various over three;
            no author places at the library root; nothing left of a title is
            "LibriVox <id>". Names: Sanitize (which folds control characters and
            space runs), cut to 180 bytes on a rune boundary; files "NN - <section
            title>.<ext>" (NN the 1-based position, at least two digits, the
            count's width; never section_number; a title opening with the
            section's own number and a separator ("1 - ", "1. ", "1: ", "1) ",
            matching its section_number or position) loses it, so 5495's "1 -
            Chapter 01 ..." is "01 - Chapter 01 ...", while "1984" stays; an
            untitled section, or one that was only its number, is "Section N"; the URL's audio extension, else .mp3). The title's
            folder taken, once "<Title> (LibriVox <id>)", else exists; a folder
            already holding this project's librivox.json is the book (rescan
            only, the result's adopted true; its folder as the disk spells it,
            transfer.OnDisk, so a case-insensitive disk rescans the indexed
            spelling); an author folder that is a listed book or holds audio
            (scannerAudioExts: the server scanner's extensions, mirrored by
            hand, wider than the section names' audioExts) is exists. Staging <parent>/.audiosilo-librivox-<id>/ (a dot folder the
            scan skips), every write through the mount's os.Root (0755/0644):
            each section to <name>.part, its strong ETag and size recorded in
            the state before the body (the ETag only beside a stated size; a
            body from its start removes the old partial BEFORE the new
            validators are saved, so a stop between the two never leaves old
            bytes a later 206 would be proven to continue), a resume asks
            Range/If-Range (netguard.ResumeAction proves the 206; anything
            unproven starts the file again), renamed to its name only at the
            stated size and never empty, and only audio (a Content-Type other
            than none, audio/*, octet-stream or application/ogg is never written;
            a whole file whose first bytes (past zero padding in its first 4 KB)
            are no ID3 or APE tag, MPEG frame sync, RIFF WAVE (RIFF-MP3), OggS,
            fLaC or MP4 ftyp is removed;
            both tried again like a dropped
            connection, then archive_unavailable; a finished file is skipped on
            resume);
            three attempts in a row that add nothing fail archive_unavailable
            (adding = past the MOST the partial has held, section's high-water
            mark, so restarts from zero that only pass the last cut don't
            count) and, since bridge#69, KEEP the staging folder and the state
            like a meta outage (keepStaging wrapping the Failure: the code
            stays archive_unavailable, the next attempt resumes); a 4xx other
            than 408, 416 and 429 (tried again) fails archive_unavailable and
            removes them;
            the library's free space 1.1x each file's rest, else disk_full.
            The mapping is checked again before each section, before the cover
            and marker, and before the rename (recheck): not writable parks; a
            mapping moved to another mount fails not_writable (bridge#69: a
            parked fetch, or one waiting on a mapping check that doesn't stand
            (mapping's unknown), gives its download-lane slot back with
            jobs.Reporter.Yield, so Audible imports and podcast downloads run
            while it waits, and takes one again with Reclaim once the mapping is
            back, then looks at the mapping again, since the slot's wait may be
            long, before any write: downloads stay one at a time, sections
            serial) (the staging
            folder isn't there), and the library is opened per section, not
            held across a park. cover.jpg best effort (only a
            sniffed JPEG from archive.org), then .audiosilo/librivox.json
            {version 1, librivox_id, work_id, recording_id, archive_id} (decision
            3), the mapping checked again (a resumed or late job parks
            not_writable), the staging folder swept to this manifest's files
            (sweep: a partial or a section an earlier run staged under a title
            the manifest changed since is removed, a missing section fails; an
            entry is the manifest's by its name or by os.SameFile with the file
            found under that name, since a mount may list NFD for NFC, and the
            sections are looked for again after the removals),
            ONE fsutil.RenameNoReplace staging -> book folder (a
            folder that raced in takes the fallback once, never replaced), then
            the rescan (up to 3 tries, link.RescanWait apart, with 429s handled by link alone). State <data>/librivox/<library_id>-<id>.json,
            one per library and project, so fetches of one project into two
            libraries never touch each other's staging (state.go: the
            library, the paired server's id (bridge#69: a state of another
            server is dropped by loadState, so a run plans afresh and Abandon
            and the sweep never follow it into this server's same-numbered
            library; none recorded counts as this server's for a run and the
            sweep, and one recorded while the paired server's id isn't known now
            is left alone by the sweep, bridge#71, serverUnknown), the id of the
            job that last planned or resumed it (job_id: a resumed run of another
            job takes the state over), parent and whether
            the fetch made it, destination (staging is
            <parent>/.audiosilo-librivox-<id>, never stored),
            the partials' validators, then placed + count + bytes): a resumed run
            follows it rather than planning again, Abandon finds the staging
            folder by it, and once placed it is the placement marker (a failed
            rescan keeps the book and the state; the retry goes on from the
            rescan). A placement the state never recorded (a kill between the
            rename and the state's write) is adopted by the marker: staging
            gone and the folder or its fallback holding this project is placed
            (adopt), never fetched again. A stop or a lost claim keeps staging
            and state; a cancel, a
            failure or Abandon (not on a lost claim; only a state proven the
            abandoned CLAIM's own: its server's id, job id, attempt and pairing
            recorded (state.claimedBy; a run takes a state up for its claim,
            state.claim), in its own
            library, and the pairing's server the job's, so the libraries listed
            are its server's, while unpaired too; a state of another job, of a
            later claim of the same job (handed out again at a later attempt,
            under a pairing made since too, while this claim's release was on
            its way), of none
            recorded, or a job of another server is left to the sweep) removes
            the staging folder, the author folder it made when empty, and the
            state (removeStaging reports whether the folder went: one that
            can't be removed now, a cancel while the mount is away or a library
            not listed yet, keeps its state for the sweep). A fetch already running here (the same library and project,
            the handler's active set) holds a second run back up to ~2 min
            (awaitPolls: a re-add claimed while a cancelled parked run is still
            ending, since the server cancels a parked job at once and the run
            hears it at its next report), then fails it; Abandon leaves it. sweep.go (bridge#69, audible.import's 7 days): Sweep, run by the
            app after each mapping check (not at start-up: the staging folders
            are in the libraries, known only after a heartbeat and the check),
            removes a state unused for StagingMaxAge (a run touches it when it
            loads it and when it ends; the age is read again under the fetch's
            reservation) with its staging folder and the author folder it made;
            it skips an active fetch and one whose job the runner still holds
            (the app names the running librivox.fetch rows' params from
            store.OpenServerJobs: a recovered job waiting for its lane or one a
            refused token stopped has no run yet; rows it can't read, no sweep),
            keeps one whose library isn't a checked writable mapping now or
            whose staging folder can't be removed, drops only the state of a
            placed book or of another server, and removes other old regular
            files in the state folder (never a folder). bridge#71: an unplaced
            fetch whose library's mapping is gone (not listed by the server, or
            checked unmapped; an unwritable one isn't gone) gets the time in the
            state (Unmapped, forgotten when a run finds it mapped again) and
            ends StagingMaxAge later, its staging folder left in place (bridge#65:
            "gone" needs a definite look: a check that failed to look at the
            folder, or found it empty (a share not mounted now leaves an empty
            mount point), isn't gone, nor is a check of another folder than
            the library's mount now; with no mapping configured for the
            library (MountFor's same-path fallback, a compose stack's) a
            missing folder at the server's own path is gone, an empty one
            isn't; the time is forgotten once a
            check finds the library mapped again, writable or not, the state
            keeping its age); once a
            day (strayWalkEvery) sweepStrays calls stagedProjects (project_dirs.go) in each checked writable
            books library's root and author folders (each folder read bounded,
            fsutil.ReadDirWithin, the author folders' reads together by
            strayWalkTime, 2 min, in a random order each walk) for folders named exactly
            .audiosilo-librivox-<id> of a project no state in any library, run
            or held job knows (projectKnown), holding only what a fetch writes
            there (stagingContents: "NN - title.ext" sections and their .part,
            cover.jpg, .audiosilo/librivox.json, atomic-write temps; no folder
            or symlink), its newest entry older than StagingMaxAge, and removes
            them (the project held in every library first, beginProject, so no
            fetch of it starts anywhere between projectKnown and the removal;
            the mapping checked again first; never the author folder):
            clearStray opens the folder once, through the mount's root, and
            looks and removes through that (a root of its own, so nothing
            outside the folder looked at can go), the mapping checked once more
            in between. It removes what it saw, each by its name, a folder only
            when empty and never recursively, so a file put there since the
            look stays, and a folder that is no longer the one looked at
            (renamed away, a symlink in its place) is left. The look
            and the removal run aside, the sweep waiting strayWorkWait for them:
            a library that hangs after the walk listed it is left for the next
            walk, and the removal is given up (bridge#71): it removes nothing
            more once the mount answers, and the project is free again at once,
            so a fetch of it runs rather than failing as already running.
            Pairing (bridge#71): a run writes to the library only while the
            Bridge is still paired as when it claimed the job (stillPaired,
            Job.Under(Options.Pairing()): the same server and pairing; a refused token ends
            neither), looked at before the first write and in every mapping
            look (mapped, so before each section, the cover and the rename, and
            while parked), and once more right before the rename (place, after
            its sweep of the staging folder); once not, it ends (errPairingGone) writing nothing
            more, and removes its own staging folder (through the mount it took
            at the claim) and its state on the way out, as does a run the runner
            drops after its pairing ended: a sweep paired with another server
            could find neither, and a claim under the next pairing starts clean.
            Steps manifest, download (done/total = sections), cover, place,
            rescan. Result {library_id, path (the rescan's), librivox_id, files,
            bytes, adopted} (files and bytes: the sections and the cover;
            adopted, always sent since bridge#69, false only when this run
            itself renamed staging into place (the server treats that folder
            as new), true for any run that finds it already placed); a failure is
            Failure {code, message} as result and error, codes not_writable,
            exists, disk_full, not_found, archive_unavailable, metadata_off,
            never a URL. Deps: fsutil, importjob, jobs, link, mapping, metaops,
            netguard, placement, timeutil, transfer, audiosilo-server/pkg/match.
  source/   Record (normalized metadata of one importable book: the ASIN,
            UnavailableReason; Phase 4a: Authors (every credit), SeriesPosition as
            the source spells it, ReleaseDate YYYY-MM-DD or "") (source.go only;
            the Source/Acquirer interfaces and the manager's Key went in Phase 4b;
            the manager's folder walk, probe and OpenAudible reader were not
            imported). ParsePosition reads a single number for Audible listings,
            importjob matching and metaops' series positions: a plain decimal
            only (digits, at most one fraction, spaces around it ignored), never
            ParseFloat's sign, exponent, hex, underscores, NaN or Inf (bridge#161).
            importjob.rangeStart reads ranges.
  transfer/ Local only (SFTP and Index were not kept): CleanRel (mapping.SafeJoin's
            rules, no empty path, no hidden (dot) segment anywhere: the server
            never indexes one), OnDisk(fsys, rel) over a LibraryFS
            (fs.ReadLinkFS + fs.ReadDirFS: RootFS(root), or the poll's caching
            view) (rel as the disk spells the
            folders of it that exist, by an exact name or os.SameFile in a listing (same name folded first),
            the rest as given; an Lstat error other than not-exist is an error) and
            Place (Phase 4b, hardened before it writes a library): the mapping's
            root opened first (a missing root, or a file, fails before the source
            is read), every call through that os.Root (a symlink can't lead out); the same bytes
            already there are AlreadyPresent, anything else (a different file, a
            folder, a link) ErrExists; DefaultHeadroom (1.1x) free at the nearest existing
            folder else ErrDiskFull (a free space that can't be read is no
            refusal; ENOSPC/EDQUOT during the copy is ErrDiskFull too); staged as a
            .audiosilo-import-*.part dotfile beside the destination (0644, synced,
            size-checked), installed with fsutil.InstallNoReplace, a file that
            raced in kept (ErrExists, or AlreadyPresent when it is these bytes); a
            failure or cancel leaves no staged copy. LinkSource stages a hard link
            of the caller's finished private file instead (linux, darwin), unless
            the folder would give a copy another group (set-group-ID, macOS) or a
            default ACL, or the link fails (EXDEV, no links, EPERM, EACCES): a copy
            then, its free space checked. BeforeInstall runs between the staging
            and the install. A failed or cancelled Place removes the folders it
            created (MakeParent's list) that are still empty, innermost first, never
            recursively (bridge#157). Matches is sameAt for crash recovery. SweepStaged
            runs after a books mount passes a writable check, once per daily round
            (app's audibleSwept, cleared each round, bridge#157), each folder read and
            stat bounded by mapping.LookTimeout (a hung mount ends the sweep; the
            root's open too, each sweep its own root: openRootWithin; a staged
            file's folder open and remove too, each the sweep's own: ownWithin). It visits
            folders named by the staged and placement records the temp sweeps found
            (every round's, those since expired included).
            With no recorded folder it walks a library only if an Audible
            account on this server maps to it. The sweep
            removes only .audiosilo-import-<16 hex>.part files at least 7 days old,
            no hidden folder or link followed, never one a Place here still uses
            (staging), stopping when the mapping changes.
            Audible imports and LibriVox fetches use MappingWait.Mapped to
            check the pairing and writable mount, yield the download slot and
            recheck after reclaiming it (mapping.WritableAt's rule).
            PrivateDir names their files, creates the private directory and
            runs each job's sweep policy. Both use the seven-day StagingMaxAge.
            MakeParent creates library parents through the open root, for
            Local.Place and librivoxjob's staging folder (its project_dirs.go,
            moved there from here, bridge#161: LibriVox-only).
            Deps: fsutil, jobs, link, mapping, progress.
  progress/ throttled byte-progress Reader (1 MiB) for the download; the
            transfer copies in EmitEvery steps for the same cadence.
  generate/ sidecars.generate (Phase 1a): turns a server job into an ENGINE BOOK, follows
            it to the end reporting its stage, ETA, spend and parks, then writes the
            validated characters and recaps into the book's .audiosilo/ and asks the
            server to re-read them. Pipeline lane: the engine's scheduler does the
            throttling. Params {source auto|audio|ebook, contribute local (default) |
            issue, work_id <= 200 bytes, no control characters} are decoded leniently
            (a field a later server adds is ignored) but checked strictly. A NEW job
            with contribute=issue fails BEFORE ANY SPEND when no GitHub token resolves
            (Options.ContribCredential; the contribution is the last stage), worded
            apart when the sign-in only couldn't be refreshed (errCantContributeUnrefreshed);
            so does a resumed one that makes a new engine book after all (its id
            reused from another job's mapping, its book deleted or swept: create
            checks, cantContribute). Once the server says share_off (the claim, or
            any report answer: its Contributions module is off, server#218), a
            contribute=issue job keeps its results local instead (keepShareLocal):
            before its engine book exists the book is made in local mode (no GitHub
            check; Run asks once the engine is up, and create again, as prepare
            can wait), after, the store turns the book local with the job's
            share_off (store's keepSharedOffLocal: a book the run takes up later too,
            in the write that maps it: a resumed or re-claimed job's at the claim,
            before prepare, which can wait while the engine runs it; a chapters or
            read-along run it continues), Reporter.OnShareOff waking the run
            (wakeOnShareOff: a re-admit at a contributing park before the run's next
            look, an idle poll away, would otherwise file in issue mode; once a run,
            as every answer carries share_off while the module is off and a wake at
            each had book_not_writable's save tried again at every report), and a book parked
            at contributing over the share (contrib_unavailable, share_unconfirmed,
            core_needed, core_pending) runs the stage again, once a run, whenever it parks (a stage
            running in issue mode when the answer came parks after it; a lift that
            failed doesn't count, and the look after a lift comes at once); a book done
            already, or a dimension the stage had begun to file, is left as it is (the
            stage reads the book's mode again before each dimension's gist and issue,
            and keeps the rest local, asking the server first: ShareOff has each
            open generate-and-share job following the book report now through the
            runner (AskThrough, jobs.Runner.ShareOff; a job waiting for its lane
            slot included), its answer heard as any other: the first job with its
            share off answers contributions_off, an answer that stopped the job
            included when it carried share_off, and it errors when one couldn't be
            asked; without ask only what is known here answers; a book no open
            share job follows, a contribute=local job's or none, answers
            no_share_job and stays local, nobody asked). A later
            run of the job that finds its engine book local keeps the share dropped
            (the module on again since), except no_share_job: a share job that
            follows the book again (claimed again after a lease lapsed, or resumed)
            with its share on shares it (keepShareLocal, owesShare): a book not done
            turns back to issue under the engine's hold (store.ResumeShare) for its
            stage to file, a done one is filed by finish as sidecars.contribute
            files (shareOwed, shareConfirmed); a share_off still wins.
            shareConfirmed files nothing on an answer carrying share_off
            (errShareOffNow), nor, for shareOwed, once ShareResumable no longer
            holds when asked again under the hold after the answer; keepShareLocal
            reads the book again under its hold and leaves one done since to
            finish. shareOwed files through pipeline.Executor.ShareChecked with
            stoppedBy asked before each dimension (the server again, its share_off,
            ShareResumable; the first check asks too, as the share step resolves
            the sign-in and looks the work up first), as the stage asks before
            each filing; a share_off heard while a try ran drops the share at
            once rather than parking it; a park the
            stage would wait on in the same case (contrib_unavailable for a GitHub
            sign-in missing or not refreshed, share_unconfirmed for a server not
            asked or a store not read mid-filing) parks the job with the stage's
            code, reason and retry_at rather than failing it (shareOwedParked:
            tries again at the retry_at, on Retry, which pokes a job whose book is
            done, or on WakeParked, which the app's githubChanged calls for
            contrib_unavailable); a GitHub rate limit still fails it, as it fails
            the stage's book (a transient stage error, not a park); the contributing
            stage takes a book's issue mode back from the store when the dispatch
            read it local (a share resumed since). The result says share_skipped for a book
            kept local unless something was filed: the book's own reason
            (books.share_skipped: no_share_job when the stage found no run of the
            job to ask), else "contributions_off" (the console words both, an
            unknown one plainly).
            prepare: the library from the
            registry; waitMapped needs its check mapped AND writable at the mount the
            Bridge uses NOW (a new job fails otherwise; a resumed one parks
            library_not_writable and waits, its engine book going on); fetchBook waits
            out an answer that may change (unreachable, a refused token, 408, 429,
            5xx: mapping.BookReadSettled) with a backoff to 1 min and fails only
            on a definite one (no_book, another 4xx), so a restart
            while the server is down doesn't end a long run; the one wait with
            an end is a 2xx it can't use (link.ErrUnusableAnswer, a proxy's
            sign-in page): mapping.BookReadBudget of nothing else, the last ask
            at its end, fails the job saying to check the address; CompareFiles through the
            mount must match; locate SafeJoins the path (a folder book, or a
            single-file book whose attachments get a "<stem>." prefix); waitWritable
            probes the BOOK's own folder (spike 3), parking book_not_writable and
            checking again every minute or on Retry. A comparison or probe the
            folder doesn't answer within mapping.LookTimeout waits instead,
            looking again every Poll (or on Retry), unparked (compareFiles,
            waitWritable). create: chooseSource (auto takes
            exactly one readable .epub directly in the book's folder, dot files
            skipped, or "<stem>.epub" beside a single file; readable = its OPF parses,
            so a DRM-wrapped file falls back to the audio with a note; several .epub
            files fail an ebook job and make auto read the audio), both paths
            contained by metaops.AllowedPath under the mount; an earlier engine book at
            the same source_path is deleted first unless another open job follows it
            (refused: cancel it first) or a stage of it runs (scheduler.ErrBusy: try
            again in a minute). An open job in the way is asked to report now
            (Reporter.Refresh through the handler's runHandle, BRIDGE-01): one the
            server still holds is refused at once, one its answer stopped (an admin
            cancelled it a moment ago) or that can't be asked is waited for, up to
            openJobWait (30 s), as chapters jobs do in openJobRefusal, read-along jobs in reuseForReadalong and describe jobs in notesBook, and
            awaitChaptersGivingWay asks a chapters job to give way at once; the new book takes its identity from the server's book
            block (identity_sources "server"), its work id from params else the
            server's metadata cache, kind ebook with an epub, contrib_mode from the
            params; generate_books maps the job to it in the same write
            (store.CreateMappedBook). RESUME: a mapping that can't be read is tried
            again (stopTries, a poll apart); a job that still can't read it, or is
            cancelled meanwhile, releases the earlier run's book as Abandon does
            before it fails. A mapping is the job's
            own only for the same library AND path (the server's ids repeat across
            servers and reinstalls, and following another book's run would write its
            sidecars into this one); otherwise the old book is stopped and a new one
            made. attach re-admits a book this job's own cancel stopped (the engine's
            RetryAsRead of the cancel it read; a status changed since is followed as it
            is), unless its transcripts were swept meanwhile, which starts over,
            as a deleted book does. follow polls 3 s while a stage runs, 30 s while
            queued/paused/parked, at once on Retry; describe() maps the book to the
            job's progress: the stage as step ("waiting" while queued), a plain-words
            label (stageLabels), the stage's done/total, and Extra {stage, source,
            cost_usd (budget basis, rounded to the cent), eta_seconds (not while parked
            or paused), park {code, hint, retry_at, message (added by the
            Reporter)}}; an engine park is
            Reporter.Park(code, error), its end Unpark. A book parked AT contributing
            (core_needed and co.) still gets its local files written. FINISH: the
            sidecars (pipeline.FinalSidecarsPaths) must decode into the meta model and
            fit the server's 4 MiB cap; .audiosilo/ is made 0755 (refused when a link
            or not a folder), and characters.json, recaps.json and bridge.json
            (provenance: generator, version, kind, job_id, generated_at, source,
            work_id, inputs [{path, size, mod_time}] relative to the library) are
            written 0644 through fsutil.WriteFileAtomic, ONLY those names, once per
            content hash, at the path the book is at NOW (Reporter.Path: the server
            moves the job with its book; the move is recorded in generate_books, an
            ended run at the new path replaced, a live one parking book_not_writable). The
            mapping is checked again before each write; a failed write on a done book
            parks book_not_writable and tries again every minute or on Retry (the
            sidecars stay in the work dir, never lost to a failed job). Then
            RescanAttachments, up to 3 tries, with 429s handled by link alone. A
            failure is only logged (the server's next scan
            reads them). Result {library_id, path, source, files, characters, recaps,
            cost_usd, work_id, contributed {characters|recaps: issue url}, optional
            warning: the chapters the run went on without all of their text, from
            the latest qa_sweep's lost_text (bridge#165), shown on the Bridge's Jobs
            tab}. END: unless
            jobs.Resumes (the Bridge stopping, a refused token), the job's end is
            recorded (ended_at), a book that didn't finish is cancelled (stopBook
            leaves a done or failed one alone: a cancel would overwrite its error,
            one failed or done between its read and the cancel's write included,
            store.ErrSettled; a cancel that fails is tried stopTries (3) times, a
            poll apart, then the book is kept local, no_share_job, so a book that
            runs on alone never files),
            and retention 0 purges its transcripts now, unless a read-along still needs
            them (purgeUnlessClaimed, skipForChain); another claim of the job's
            id holding its row (claimMoved: a later attempt running here, or,
            BR-LINK-RULE-2, another server's or pairing's claim of the same id and
            attempt, of a kind that follows an engine book: a podcast.fetch under
            the id follows none, so the book is still this claim's to stop; only
            a live one, still running here, or a later attempt of the claim's own
            server and pairing: a finished row of another server, left under the
            id when this claim's RecordClaim failed, never keeps it from stopping
            its own book) is
            left alone: the cancel and the end are
            guarded writes (store.StopGuard, the claim's id, attempt, server and
            pairing: SetBookStatusUnlessFollowed through the engine's
            CancelUnlessFollowed or scheduler.CancelStoredUnlessFollowed,
            EndGenerateBook taking the guard), so a claim landing between the check
            and the write is never stopped nor its mapping ended. Abandon reads the
            mapping only while the row is its claim's (ownMapping: the mapping is
            keyed by the job's id alone, and a new pairing's claim may have mapped
            its own book there). Abandon (jobs.Abandoner)
            does the same for a job the runner ended without running it, before it
            returns even when the engine hasn't started (stopBook then cancels the book
            in the store alone, scheduler.CancelStoredUnlessFollowed: nothing runs it yet; and once
            the engine is up, stopStartedStage stops a stage its scheduler began on the
            book before that write, or a status such a stage wrote over it, through
            the engine's guarded cancel, and only then purges a retention 0 book's
            transcripts (no engine, no hold on the book), unless
            another open job follows the book or another claim of the job's id does:
            an Attempt higher, another server's or pairing's claim, or the job's
            mapping reopened by its attach (checked
            in the cancel's own write, StopGuard.Ended), as in release, bridge#65; that wait runs through Options.Background, the app's
            Bridge.bg tasks, so it ends with the Bridge), and waitEngine for a
            run cancelled (or taken back) while it waits for the engine, which never
            reaches end(). Retry(job): the engine's RetryAsRead of the parked engine
            book as Retry read it (a Cancel landing since is never taken up as a Retry
            of the cancelled book), else a poke for a job waiting in its own park
            (ErrNotParked, store.ErrNotFound otherwise; ErrBookChanged when the book was
            parked again or cancelled after Retry's read, bridge#65).
            ParkHint words every park code
            for the console and the page (a fresh start says to cancel this job first:
            the server keeps one open job per book). The budget_exceeded hint and the
            pipeline's budget park reasons (budgetExceededMsg, monthlyBudgetExceededMsg)
            read the same for every job kind and stage: a monthly cap resumes on the
            1st or at once when raised on the Settings tab; a cap set in config.yaml
            or the environment is raised there and the Bridge restarted, then the job
            carries on with no Retry (a start re-admits an engine book's budget park,
            scheduler restartReadmitCodes, and runs a describe job again). The reasons
            speak of "a job paused at the cap": a generate job's description and the
            contributing stage's only log the description step's. Estimates (the heartbeat's): the
            ASR rate for the current route in seconds per audio hour. Until its first
            measured decode a route starts at its seed: 900, or 10,000 for the Bridge's
            own CPU (the pipeline Executor's ASRRoute, read live). Agent spend per
            audio hour summed over finished audio books, per ebook averaged, nil until
            one finished; this month's spend (MonthBounds, deleted books included).
            A new job reuses an ended run's transcripts (fromKeptTranscript, retention
            above 0: a fresh engine book seeded with the raws, on at sanitizing, or at
            chapter_detecting for a chapters job after a windowed read-along run, so
            QA and every agent stage run afresh). transcriptRepaired says which runs,
            continueReadalongRun's too: done, or stopped at or past readalong_aligning
            (bridge#206), never one its transcript may have failed (bridge#24).
            KeptTranscription (every raw complete, the same settings; a done read-along
            needs only the settings, its lost text named in a warning, bridge#165),
            AudioCurrent and the retention still decide, and store.ReplaceMappedBook
            swaps the books only while the old one is as it was read.
            Retention (decision 5) is policy here: SweepTranscripts (daily) purges
            each finished (done, or failed/cancelled) book whose job ended at least
            retention_days ago and wasn't swept, through scratch.PurgeTranscripts,
            then marks it swept. Phase 1c: each purge takes the engine's Hold on the
            book (Engine.Hold, the scheduler's reservation); the sweep leaves a held
            book for the next one, and a job end's purge (retention_days 0) waits a
            few polls for it (a stage the end just stopped) before leaving it too.
            Under the hold the book is looked at again (purgeHeld): one no longer
            finished, or that an open job follows again (a later claim of its job
            re-opened and re-admitted it while the purge waited), keeps its
            transcripts and stays unswept; a job end's purge also leaves a book to
            another claim of the job's id recorded before its attach reopened the
            mapping (store.OtherClaim).
            Phase 1c, DESCRIPTIONS (describejob.go): Options.Describer is the
            engine's description step (pipeline.Executor.Describe). A generate job's
            write() saves the characters and recaps first, then runs it
            (describeOnce, with noWait: the step can still wait for an agent slot
            behind other books, so it never holds the files back) when the sidecars
            are final (done, or parked at contributing; a contributing park is
            reported before the write), and a description it got follows in a
            second save. It asks once per run, and once more at done when it first
            asked at a contributing park: the contributing stage may have resolved
            the work and sources since, and the step's free re-compose makes the
            description name the work the characters do; a try at the park that
            failed without spending gets its second go there too. The engine's own
            try at the start of contributing is what it usually finds (reused,
            nothing spent, its checked_against kept); when the book's latest
            describing run failed after spending (that try's, or an earlier run of
            this job's before a restart), it asks no more (describeFailedPaid: no
            second payment, and an ebook's second try at done would be checked
            against nothing). The
            description NEVER fails, parks or holds the job: any error (the engine
            keeping its hold, see below, included) is logged and
            the result says {"description": false, "description_error": "<short
            plain reason>"} (descriptionErrorText), else "description": true and
            description.json is written beside the others in the same finish (same
            rules: known names only, once per content hash, at the book's current
            path, mapping re-checked) with bridge.json's description object
            {job_id, generated_at, from "opening_notes", chapters,
            checked_against}. Only the description the run's step read back under
            the hold is written (the work dir's file is never read again for it);
            the cost is read again after the step (a failed try's spend included).
            The contribution never carries it. A regenerate whose step got none
            leaves an earlier run's description.json in place (nothing deletes into
            a library yet), and its bridge.json carries over the existing one's
            description object (keptDescription: only beside a description.json
            that is a regular file, read through readProvenance), so the kept file
            stays vouched for.
            sidecars.describe (DescribeJob, DescribeKind, pipeline lane): params
            decoded leniently (any JSON object). prepare as generate does, strict
            when new (nothing spent yet) and not when resumed (jobs.Job.Resumed: an
            earlier run may have paid; it parks library_not_writable like a
            resumed generate job); notesBook finds the engine book (the latest at the
            book's source path, else LatestGenerateBookAt for library+path, else the
            generate run the book's own bridge.json names, for a book that moved
            after its job ended (that file moved with it, the Bridge's records did
            not; the job's mapping and the run's source path then follow the
            book, unless a job still follows the run and records it itself);
            never a run whose source
            lies outside this library's folder: library ids and paths repeat across
            servers): none is
            errDescribeNoNotes ("The Bridge has no notes for this book ..."), a
            single-chapter book errDescribeOneChapter, one an
            open generate job follows or the engine still has queued/running is
            errDescribeGenerating. Both jobs describe through describeHeld: the
            scheduler's Hold on the engine book (holdBook tries every poll for
            holdTries polls, else errBookBusy, "The engine is busy with this book;
            try again in a minute.") for the call and the read-back of the file, so
            no stage, Retry's dispatch, Delete, purge, sweep or supervisor terminate
            acts on the book meanwhile (a new generate job waits giveWayTries polls for
            a held earlier run, deleteEarlier: the server asks a describe job to give
            way to it, which it does at its next report; then "try again in a
            minute"); a park waits with the hold let go (a rate limit parks at once,
            never waited out under the hold). The job sets r.bookID once
            it has its engine book, so its own parks are lifted by the save that
            clears them, never between two tries. describeParked runs it: an agent park
            (rate limit, budget, credential, unavailable) is the job's park (code,
            hint, retry_at in progress) and it tries again at retry_at or on Retry
            (the shared pokes, so the page's Retry and Handler.Retry reach it;
            WakeParked(code) pokes every describe job parked with code, which a
            monthly budget saved on the page does for budget_exceeded and an
            agent credential changed on the Accounts tab for
            agent_credential_refused and agent_unavailable, since these wait in
            their own loop, not as engine books: each park is registered in
            loopParks (parkInLoop, which a generate job's owed share shares)
            with its run's own channel and removed only by that
            run, and every wake is numbered (wakeSeq, woken per code) so a try
            that parks with a code woken while it ran tries again at once rather
            than lose the wake to the drain below),
            staying parked while it tries so a park that holds isn't announced
            again (a Retry pressed during a try at a timed park is answered by that
            try; the success lifts the park, one the runner restored after a restart
            included); validation exhausted fails it ("Couldn't write a description
            that passed the checks."). Handler.Retry only pokes a sidecars.describe
            job (its id may map to another server's generate run in generate_books).
            saveDescription writes description.json and
            bridge.json (describedProvenance: the existing file's fields kept, its
            description object added or replaced; a fresh one when there is none or
            it isn't a regular file holding a JSON object; readProvenance reads it
            inside the .audiosilo as an os.Root, the opened file the one looked at,
            non-blocking and capped, as agentproto.ReadRegular does) through save, the write
            loop generate's write() uses too (saveSpec: the files composed once the
            book is located, relocate following a moved .epub, parking
            book_not_writable until it can, adoptMove following a move: no mapping
            to record), then RescanAttachments. Progress {step describing|writing|
            rescanning|done, message, done, total, stage "describing", source,
            cost_usd}; result {library_id, path, description: true, files, cost_usd,
            checked_against} ("description" is always true; the server console's
            shared result parser reads it).
            Phase 1d, CHAPTERS (chapters.go): .audiosilo/chapters.json (ChaptersFile:
            version 1, generator, generated_at, from "narration", files [{path
            relative to the book's folder (a single file's name), size, duration_ms}]
            in the server's order, chapters [{title, start_ms, length_ms}] contiguous
            from 0) composed from the engine book's pipeline.DetectedChapters when it
            is current for its manifest (composeChapters: no file for one chapter or
            over 2000; titles control-free, chapterdetect.ClipTitle's bound, "Chapter
            N" for none); bridge.json's chapters object {job_id, generated_at, from,
            chapters}. refreshChapters reads the list and returns (the list, current):
            it reads and checks it again only when pipeline.DetectedStamp (local stats
            of chapters_detected.json and the manifest) changed since the last look,
            so the poll it runs on costs a stat or two (checked against the book's
            audio where the job has it now, bookFileNow: the path the server's last
            answer moved the job to, which adoptMove takes up only at the next save,
            else the run's place; one that can't be looked at is not current,
            detectedUnseen, and asked again at the next look, never kept so). A
            write never goes without the run's chapters only because their audio is
            out of sight (awaitChapters: the done writes park book_not_writable and
            look again every Recheck; the contributing park's write and
            chaptersFromEarlier return errAudioUnseen, the latter failing the job
            rather than clearing the earlier run unseen); saveChaptersEarly saves
            only a list current now, and a write with no chapters.json keeps the
            chapters object of the one in place (keptObject), never the run's own
            beside no file; chaptersJSON composes the file
            at each write, from the book's files and path as they are then (the server
            moves a job with its book: a list naming the old file would never apply),
            at the time the run first noted the list. sidecars.generate (r.kind ==
            Kind: startRun keeps every run's kind) saves them as soon as the engine
            has them (saveChaptersEarly from step(), once per detected list; it never
            waits: not while the library isn't checked mapped and writable (mappedNow),
            a failure tried again a Recheck later) and with the rest at the finish
            (files lists it); never beside characters and recaps made without
            chapters found in the narration (sidecarsWithoutChapters: no chapters
            object in bridge.json), whose positions the server would then gate by this
            list. A run with none keeps an earlier chapters object beside a
            chapters.json in place (keptObject[T], the description's rule too; the
            merge, mergedProvenance, takes fresh's object by its key). create()
            CONTINUES a goal-chapters engine book at the same source path (not swept,
            no open job, the audio read): a done one whose manifest names the book's
            one file and whose list is current for it (CheckCurrent; the file out of
            sight fails the job with errAudioUnseen, the run kept), from splitting; one cancelled at chapter_detecting
            whose kept windows can run it again (pipeline.DetectionRerunnable), going
            on there, so the detection runs again from the window layer with the
            whole pipeline after it and nothing is transcribed again; or one
            cancelled at asr (a chapters job parked asr_worker_waiting,
            cancelled as a generate job is queued, bridge#24) whose windows manifest
            is in place for the file inspected (pipeline.TranscriptionContinuable),
            from splitting (its kept sentinel passes it on; a purge took that too),
            asr transcribing only the windows it hadn't finished (one that failed
            there for a reason of its own is cleared, never continued, bridge#24);
            each only
            while the book is still the one file it was (markersFile, through
            audio.ResolveSourceWithin: a folder that gained an audio file is a
            multi-file book now; a look that doesn't answer in time, or that the
            file system refuses, fails the job with errAudioUnseen, the run kept,
            never cleared unseen)
            (continueChapters -> store.ContinueChapters with the state it checked and
            the one to go on at, under the engine's Hold, waited for as the delete
            would (holdBook: a stage the cancel just stopped may still be finishing;
            one that stays busy fails the job, errEarlierRunBusy, rather than the
            run being deleted unseen) and the book read again once held (that stage
            may have finished: done), the job's identity, the cleared status and the
            mapping in one transaction on the job's context). The server queues a
            generate job beside a chapters.detect
            job only once that one is cancelled (a PARKED one it cancels as it queues
            it; a working one refuses it, 409 detect_open, until an admin cancels
            it), and the Bridge hears that cancel at the chapters job's next report,
            so create() first waits up to giveWayTries polls (awaitChaptersGivingWay,
            40: two minutes at the 3 s Poll, a 30 s keepalive or two lost)
            while that chapters job still follows the book, whatever the book is
            doing, or no job does but the book isn't stopped yet (its job's end is
            stopping it; one still not stopped when the wait runs out is stopped
            there, stopBook), handing back the open job it last saw (firstOpenJob); a
            job that stays open is refused as before. stopBook leaves alone a book
            another open job follows (a late end of the chapters job would stop the
            continued run). chapters.detect
            (ChaptersJob, ChaptersKind, pipeline lane, Abandoner; params any JSON
            object): the same resume and follow as generate (resumeMapping +
            runEngineBook: prepare strict when new, a resumed job's own book found
            again, one that moved while the job was away followed and recorded,
            another book's run stopped); new, refused beside characters and recaps
            made without chapters (errChaptersBesideSidecars: generate it again), an
            engine book at the source path with a current list is written from (no
            run, runEngineBook's fresh hook; the job takes that book to report on, so
            its own park is never lifted between two tries, and records no move); one
            an open generate job follows is refused (errChaptersGenerating); a
            finished whole run is never cleared for it (errChaptersKeepsRun); else an
            engine book with goal chapters and no series (createChapters: clearEarlier
            and queueBook, generate's create tail; a chapters-only run makes nothing
            a later volume carries on from, so it never holds the series' lock),
            followed like generate (progress without cost_usd), written at done
            (chapters.json + bridge.json merged: mergedProvenance keeps every other
            field) and rescanned; an inspect that refuses the run (the book
            has chapters, or a file whose chapters can't be found in the narration:
            pipeline.ChaptersRefusals) fails the job with that sentence, read from the
            inspecting run's own error (hasChaptersFailure: a supervisor escalation
            of the failure into a park ends it the same way). Result {library_id, path, chapters, files, source:
            "audio"}. Retention as generate's (its mapping in generate_books).
            ParkHint words chapters_not_detected (add chapter markers, then cancel:
            the server reads them, a new generate job works from them; a recording's
            chapter list reaches the server, never the Bridge); stageLabels
            chapter_detecting.
            Phase 2b: contributejob.go, sidecars.contribute (light lane; "Share
            with the community"): ParseContributeParams is LENIENT (a later
            server's field ignored; dimensions characters/recaps, each once; a
            work id one line of at most 200 characters). prepareRead resolves the
            book without a writable mapping (it writes nothing into the library),
            notesBook finds the engine book that keeps the results, holdBook holds
            it, and Options.Sharer (pipeline.Executor.Share) files them once the
            server confirms the share still stands (shareConfirmed: asked
            just before filing, as the server stops a share whose Contributions
            module was turned off only in an answer to the job's next report, a
            keepalive away): an answer that stopped the job files nothing, a server
            that couldn't be asked parks the job share_unconfirmed (ShareUnconfirmedMsg)
            and asks again every Recheck or on Retry, and so does a share step
            whose work lookup the community database didn't answer (its
            share_unconfirmed park, ShareLookupMsg, BR-LINK-RULE: it failed the
            job). The ask (jobs.Reporter.AskShareOff: with no link to the job's
            server it confirms nothing; paired with another server the job is
            dropped) comes BEFORE the engine's hold, not under it
            (an answer can take the request's 30 s, and another job wanting the
            book gives up as busy after holdTries polls); a busy book is waited
            for, let go and asked about again, so it is held only right after an
            answer; under the hold shareHeld reads again, with no request, what
            changed since (a stop, share_off heard, the link, stands), and
            anything it can't confirm parks and asks again (an owed share's
            stoppedBy asks before each dimension, under the hold, as the stage
            does). A sidecars.contribute park Yields its
            light-lane slot (two parks would hold both) and Reclaims one once
            the server confirms, asking again after that wait; a sidecars.generate
            run keeps its pipeline slot as it does through engine parks. Failures
            in words: not signed in, a sign-in whose refresh failed
            (Options.ContribCredential answering contrib.ErrSignInUnrefreshed,
            or a contrib_unavailable park whose Cause is it), refused, nothing kept
            here, a generate job still running, not matched. Result {library_id, path, work_id,
            contributed, covered}. The hints for agent_unavailable,
            agent_credential_refused and contrib_unavailable point at the Accounts
            tab.
            Phase 3c-1, readalongjob.go: readalong.align (ReadalongJob, the pipeline
            lane, Abandoner; generate's strict prepare). createReadalong refuses before
            any work a book the server names no ebook for ("this book has no ebook"),
            one outside the mapping, not a regular file, over 256 MiB, DRM or not an
            EPUB (readalong.OpenEPUB). The earlier engine book is audioRun's: the
            book's own run, unless that is an ebook run, which a read-along or chapters
            job never continues, converts nor clears (its kind, ebook path, manifest and
            notes are describe's and a contribution's): then the audio run beside it
            (store.AudioRunKey), a new one made there. One another open job follows
            refuses the job (a generate job's in words); one a
            stage holds says try again in a minute; else, held, readalongReuse (decision
            6, pure, table-tested) picks: a whole run past qa_adjudicating (or stopped
            at readalong_aligning) -> readalong_aligning, goal kept; a read-along done or stopped at aligning ->
            aligning; transcribed but not repaired (chapters done; stopped from
            sanitizing to retranscribing) -> sanitizing, goal readalong; stopped at asr
            and TranscriptionContinuable -> splitting; a finished whole run swept or
            with other audio -> inspecting, goal readalong, its transcripts purged
            first when another recording's, its notes kept (a read-along with a fact
            pass behind it counts as a whole run: holdsWholeRun, which createChapters'
            errChaptersKeepsRun applies too; read from the notes on disk, else any fact
            pass that ever succeeded, so a Reconcile rewind doesn't lift it); else cleared for a
            new book (goal readalong, no series, no contribution). An audio file that
            can't be looked at now says try again, never "the audio changed"; a file the
            server has no length for fails before any work (rescan). prepareContinue
            removes the sentinels of to (not splitting's) and of the read-along stages
            after it and retires their successes and those of every stage a purge took
            the sentinel of (a restart's Reconcile would rewind to them), drops asr.json
            going on from inspecting (pipeline.ForgetTranscription: a new manifest), and
            resets the repair round before qa_sweep. ContinueReadalong clears old progress
            in its transaction. A job awaiting the ASR lane reports a wait without counts or ETA. A generate job reading the audio
            takes on the audio run beside an ebook run (earlierRun for both; the audio
            run continued, re-keyed to the book's path, the ebook run cleared inside
            the continue under the audio run's hold, or both cleared, the audio run
            first, so a refused continue keeps both, bridge#34); one reading the ebook leaves it alone, and describe's
            latestGenerated skips it (no notes). A generate job never continues a
            read-along transcribed in windows (its chapters were never found). The request is written
            before the book goes on, and again (readalongAsk) when a resumed run first
            looks or the server moved the job with its book. At done: under 50% body
            coverage (the report's body_coverage, else the map's text coverage) it
            fails ("the ebook and the narration don't match: N% lined
            up", words the server's console matches; the report's lost-chapter
            warning, when present, is in the failed job's result {warning}, shown on
            the Jobs tab, with from_narration: true for a narration read-along, warning or
            not), an ebook whose sha256 now differs from the map's fails ("the ebook
            changed while aligning; run it again"), else readalong.json
            (<stem>.readalong.json) is saved where the book is now (save:
            book_not_writable park until it can), bridge.json untouched, then
            RescanAttachments. Result {library_id, path, file, coverage, sections,
            spans, audio_gaps, heal_windows, transcribed (an asr run since the job took
            the book), ebook_sha256, optional warning from align_report.json, shown
            on the Bridge's Jobs tab}; no cost_usd in its progress. The job's end
            records ended_at (release), the retention's clock. A generate job continues a
            read-along run, done or failed lining up (transcriptRepaired; a failed one
            only with every raw complete, KeptTranscription, else it is transcribed
            again), at qa_sweep with goal "" (continueReadalongRun via ContinueChapters,
            decision 7). Before that sweep it restores a chapter
            marked from_incomplete_raw if the complete raw is available, dropping
            its repaired and corrected text (made from the partial one; a stale
            file that can't be removed keeps the chapter partial and named). Alignment applies the same restore
            before it reads the chapter's words, but only to a chapter with no
            repaired or corrected text, since nothing in the read-along flow makes
            those again; one that has them aligns as it is. A chapter that stays
            partial is named in the job's warning. A chapters job clears a read-along run rather than
            refusing it as a whole run.
            Phase 3d-1, read-along from the narration: a book with no real ebook
            whose library has the option on (BookInfo.ReadalongFromNarration) runs
            in narration mode (no CheckEPUB; the request carries the server's
            chapters and Narration.File <prefix>readalong.epub). At done it looks at
            the book again before every try of the save (saveSpec.still, a park's
            wait included): a real ebook now fails it (errEbookArrived), the option
            off fails it (errNarrationOff, nothing written); else it saves the EPUB
            first (skipped when the same bytes are there) and then the map. A map
            made from a REAL ebook removes the generated EPUB (regular files only,
            through an os.Root), the map having replaced the generated one by
            name. A generate or chapters job that a narration read-along follows
            (the server chains it: only while the heartbeat says readalong_narration,
            Options.ReadalongNarration) skips the retention-0 purge at its end, so the
            read-along reads the transcript (skipForChain, in memory): the purge
            runs as any read-along job of that book ends, however it ends
            (chainEnded, from ReadalongJob's Run and Abandon), or chainPurgeAfter
            (24 h) after the skip when none did. While one is claimed here unended
            (readalongClaimed on store.RunningBookJob: its server's readalong.align of
            the book, running or parked; a store error counts as one) nothing purges:
            chainEnded and any job's end on the book (purgeUnlessClaimed) leave the
            transcripts to the other claim's end, the asking claim excepted by id and
            attempt, and the timer looks again every chainPurgeAfter (its own skip's
            only: a later skip of the same engine book has its own wait). The skips
            are in memory, so the sweep (at start and daily) leaves a skipped book and
            also asks the store (awaitsReadalong): a book with a claimed read-along is
            left at any retention, and one whose last job is a generate or chapters job
            done under 24 h ago, too;
            HeldTranscripts lists the finished audio books' until (ended_at +
            retention, latest first past either of the server's bounds: 20000 rows
            or a 16 MiB body, capHeld; paths over 4096 left out) of the link's
            server alone (generate_books.server_id, migration 0023; a mapping that
            names none is never listed) and of the libraries that link names
            (Options.Libraries) for the
            server, sent by app after every sweep, job end, adopted move, earlier
            run deleted (deleteEarlier) and changed library list
            (Options.TranscriptsChanged).
            v2.7.0 (bridge#24): every job end here (release) closes the Handler's end
            signal (endSignal/signalEnd), and the give-way waits (awaitChaptersGivingWay,
            awaitOpenJobEnd) wake on it, their bounds now time (giveWayTries-1 polls,
            openJobWait) rather than a count of wake-ups; a waiter takes the signal before
            it reads what it waits on, so an end in between still wakes it.
            BRIDGE-09 (bridge#35, the owner's call): a chapters job whose book's chapters
            run was cancelled at asr or chapter_detecting (cancelledChapters: goal
            chapters, scheduler.IsCancelled, and a single file by markersFile, whose
            look that doesn't answer in time or is refused fails the job with
            errAudioUnseen, the run kept; one that failed for a reason
            of its own is cleared, so asking again never fails the same way forever)
            takes it up again (resumeChapters, under the hold,
            through store.ContinueReadalong with goal chapters; resumesAt, shared with
            continueChapters: splitting for a continuable transcription, chapter_detecting
            for a rerunnable detection) instead of clearing it and transcribing again; one
            it can't trust (the file replaced, the windows gone, swept) is cleared as before.
  agentproto/ the staging protocol between the Bridge and the agent container (decision
            15), shared by both sides so they can't drift; a LEAF (standard library
            only). Protocol 1 (both sides refuse another). A job dir <staging>/<16 hex>/:
            the Bridge writes work/ (the staged copy, work/out/ writable by the agent
            uid), prompt.txt, then request.json.tmp renamed to request.json (ready);
            the runner takes `claim` (an atomic mkdir: whichever side makes it owns
            the job), touches `heartbeat` every 5 s, writes stdout.txt, stderr.txt,
            last_message.txt (codex) and exit.json, opens work/out/ for the Bridge,
            and renames done.tmp to done; the Bridge may write `cancel`, harvests
            after done and deletes the dir. runner.json {protocol, version,
            heartbeat_at, slots, clis {claude|codex: {version, credential KIND
            (oauth_token | login | api_key | ""), credential_since}}} is rewritten
            every 15 s and counts as up while under 30 s old (two intervals, so one
            slow write doesn't flap it); credential_since moves when the credential
            is replaced, never a token. Request is TYPED {protocol, cli, model,
            effort, web, no_tools, max_turns 0-1000, timeout_seconds 1-86400}: the
            Bridge never sends argv; DecodeRequest refuses an unknown field, trailing
            data and over 64 KiB; a model name can't start with a dash and an effort
            is letters only (it lands in a codex -c override). Exit {exit_code,
            timed_out, cancelled, duration_ms, error, unavailable}: error is a job
            the runner couldn't run or stopped itself, unavailable the kinds the
            Bridge treats as the agent unavailable rather than a failed run. Size
            bounds for each file both sides read (prompt 32 MiB, stdout 64 MiB, stderr
            8 MiB). Nothing is trusted by the side that didn't write it:
            OpenRegular/ReadRegular read inside an os.Root, refuse a link (Lstat
            first), open O_NONBLOCK (a FIFO swapped in never blocks), require the
            opened file to be the one Lstat saw, and enforce the size limit on the
            open file and again while reading (ReadRegularInfo also returns the
            open file's FileInfo: the owner of the very file read); Exists Lstats a marker, never
            following a link.
            Phase 2b (decision 19, the agent credential hand-off): runner.json's handoff says the runner
            takes the Bridge's credential; the Bridge then writes
            credential/credential.json (Credential {cli, kind, value}) in the job
            dir, in its own NON-sticky subdirectory so the runner (another uid) can
            delete it, before request.json. runner.json's groups (bridge#25) are
            the runner's gids: when they hold the Bridge's, the dir is 0770 (the
            runner's os.Root opens it, so the group needs read too) and the file
            0440, both chowned to that group, any ACL inherited from the staging
            dir removed (no other uid can read it); else
            (an older runner, no shared group, or a staging volume that refuses
            the chown or the ACL change: NFS, CIFS) 0777 and 0444 as before.
            exit.json's credential_denied: the runner's uid was denied the file
            (refused before the CLI starts). DecodeCredential is strict (unknown
            field, trailing data, over 4 KiB, another CLI, a kind that CLI doesn't
            take, or a value that isn't one printable line all refused; the value
            never in an error).
            bridge#84: Request.endpoint {base_url} (omitempty, codex only, a model
            required) sends a codex run to an OpenAI-compatible endpoint;
            runner.json's endpoints says the runner takes one (an older runner
            refuses the unknown field, so the Bridge sends none to it). Credential
            kind endpoint_api_key (codex only) is the endpoint's key. CheckBaseURL is
            the one rule for the address (config, the page's check and the runner):
            http/https with a host, printable ASCII without spaces, quotes or
            backslashes (it lands in a -c override), no user info, query or fragment,
            at most 512 bytes; ValidModel exports the model-name rule.
            runner.json's endpoint_only: the endpoint's own agent service
            (agent-runner --endpoint-only), which alone runs endpoint requests
            and runs nothing else; own_credentials (that service's): it holds a
            credential in its environment, can reach the agent home or has the
            agent volume, a CLI's login or the Bridge's vault mounted anywhere
            (the runner refuses an endpoint run while it does); found (BR-OPENAI-2,
            with own_credentials): what it found, a variable's name or a path in
            that service, never a value, TrimFound (printable, MaxFoundBytes 512)
            on both sides, as runner.json is that service's to rewrite.
  agentbox/ the Bridge's side of the agent container: an agent.Runner that runs no CLI,
            drops each invocation into the staging dir, waits for agentrun, and
            harvests the outputs back into the pipeline's staged dir; the outcome is
            classified by agent.ClaudeResult/CodexResult, so a container run reads
            exactly like a local one. Status reads runner.json: Available (fresh,
            protocol match, the backend's CLI present WITH a credential not refused),
            Refused (all that, but the provider refused the same credential on the
            last run: runs still go through, a refused call costs nothing and the
            first that works clears it; a credential the runner reports as changed,
            by kind or credential_since, clears it too), Live (fresh, whatever its
            CLIs; fresh is judged on the Bridge's clock (BR-OPENAI-2, heartbeatAge):
            a heartbeat_at that changed since the last read is fresh now and stays
            so for 30 s, whatever date it carries (a runner on another clock, a VM
            that slept); the first read of a dir's runner.json goes by its own date,
            within 30 s before now and at most runnerClockSkew, 5 s, after it, so a
            stopped runner's file or a future-dated one isn't live until it
            changes; a job's heartbeat likewise counts when its or the claim's
            mtime changes, staleFor after the last change on the Bridge's clock),
            each "why not" worded for the page
            and a park (claude: `claude
            setup-token` -> CLAUDE_CODE_OAUTH_TOKEN; codex: agent-login; and when the
            OTHER CLI is signed in, how to switch agent.backend), never naming a
            Bridge path (a Detail becomes a park reason the server's console and
            bell show; a staging dir that can't be opened is logged with its path,
            once per outage). Detect: Available =
            Available || Refused, RetryAfter ALWAYS 10 min (whatever makes the
            container unavailable is expected to pass by itself). Run: stage() makes
            the job dir 0700 and writes it ONLY through an os.Root opened on it
            (checked to be the dir just made: the agent uid can write the staging dir
            and swap entries), inputs 0444, work/out/ 0777 with files 0666 (a
            validation retry patches them), the dir opened to the agent (sticky 0777)
            only when whole, request.json renamed last. wait polls done every 1 s
            (polling: shfs may not deliver inotify), the heartbeat every 5 s; an
            unclaimed job past claim_timeout is taken back by the Bridge's own claim
            mkdir (if the runner won that race it runs after all) and is a
            NotAvailableError; a heartbeat older than 60 s writes cancel and fails the
            stage; Request.Heartbeat beats every 60 s; req.Process is never called (a
            pid in another container means nothing). A ctx cancel takes back an
            unclaimed job, else writes cancel and waits up to 30 s for done (the
            usage it reported is still returned, nothing harvested). An exit.json
            with unavailable: true (the container stopped or restarted mid-run) is a
            NotAvailableError that still carries the usage its stdout shows (parsed
            by ClaudeResult/CodexResult, nothing else kept), so a paid run cut short
            counts toward the budgets. The harvest follows ANY
            finished run, failed ones too, into a temp dir then renamed over out/:
            regular files only, depth 8, 8 MiB a file, 64 MiB in all, 2,000 entries;
            a broken limit (harvestLimitError) fails the stage and leaves out/ as it
            was. The Bridge's own trouble with the staging dir (can't write the job,
            can't read exit.json back) is NotAvailable, worded without its paths,
            never a failed stage. A request timeout rounds up to whole seconds; none
            is the protocol's 24 h ceiling. New makes the staging dir and chmods it
            0777 (not sticky: the entrypoint's first-start chown must not stop the
            runner replacing runner.json), removes job dirs older than a day and
            RECLAIMS the rest (one Bridge per staging dir, and this one just started:
            a finished or unclaimed dir is removed, its claim taken first; a running
            one gets a cancel). EnforcesNoTools only for claude (codex's read-only
            sandbox still reads); SupportsWeb true.
            Phase 2b: Options.Credential (the vault's credential for a CLI, from
            accounts.Agent) stands in for a container that has none of its own and
            takes a hand-off: Status counts the agent available, billed as that
            kind, its set time standing for credential_since (so replacing it on
            the Accounts tab ends a refusal); stage() writes credential.json
            (synced) in credential/ before the request: the Bridge's group's
            alone (0440 in 0770) when runner.json's groups hold it
            (Status.ShareGroup), else 0444 in 0777, logged once a process with
            the fix (group_add with the Bridge's PGID); a volume that refuses
            the chown or the ACL drop falls back to those modes too, logged
            once, never a failed run (bridge#79: only a refusal, EPERM, ENOTSUP or
            ENOSYS, groupRefused; any other error giving the group, a
            groupFailedError, fails the stage as the agent unavailable, in both
            modes, and is kept, groupFailed: Status then says not ready with
            the reason, Problem handoff_failed, and no later job is staged,
            until a group probe gives the group again or finds the volume now
            refuses it). A group-only credential the runner is
            denied (credential_denied: the containers map the volume's ids
            differently, a user namespace) re-stages that job once in those
            modes (nothing ran) and later runs use them, logged
            once (groupDenied), until a group probe ends it (below). Only the runner's own files may move
            the credential off the group (trust.go): the runner's uid as
            the volume shows it is pinned by the first live runner.json
            (never the Bridge's own uid; a live one from a second uid ends
            the pin until a restart), and a runner.json naming no group
            or an exit.json's credential_denied written by any other uid,
            or with a second link, is ignored for it (the group's modes
            kept, the job refused, its reason saying to restart the Bridge
            if the agent container now runs as another user), logged once:
            the staging dir is open to every uid on the volume, so a forged
            file could otherwise hand the credential to all of them (the
            pin is trust on first use: trust.go names its limits). An
            exit.json's owner says only that the runner wrote it somewhere
            (it runs any job dir it finds, so another uid's dir, holding a
            credential the runner may not delete, gets a credential_denied
            of the runner's own that can be moved into a real job), so a
            denial also needs the job's own dir to bear it out (deniedHere):
            the claim a 0700 dir of the runner's uid (a dir can't be moved
            in by a uid that may not write it) and the credential in place,
            still so 2 s later (a runner that had only just claimed the job
            takes it within that); else it is the job refused. agent.require_group
            (Options.RequireGroup, off by default) never moves it off the
            group: a runner outside it, a volume refusing the chown (the
            job is never opened to the runner) and a denied runner each
            make the agent unavailable in Status (Problem group_required,
            the page, heartbeat and checklist saying so; the last two kept,
            groupBlocked, as only a run learns them, until a group probe ends
            them). The group probe (probe.go, bridge#79): Probe, called at
            every heartbeat, runs one in the background while groupDenied,
            groupBlocked or groupFailed holds, probeEvery (5 min) after the fallback began or
            the last probe, for a live runner that takes a hand-off and lists
            the group: a job with a credential.json in the group's modes
            holding no credential (kind group_probe, which DecodeCredential
            refuses after the take) and no prompt.txt, so no CLI ever starts;
            the runner's take ends both fallbacks (logged): its claim, the file
            gone (not-exist, never another error) and its exit.json refusing
            the probe's kind by name; the runner is the pinned uid, or
            runner.json's owner as it is then while the pin is contested or
            unset (a new id mapping, one user for both), which is safe as the
            end only ever moves the credential onto the group. A claim,
            exit.json or done of another uid (the Bridge's own claim aside), a
            claim open to other uids, an answer with no claim of the runner's
            or older than that claim (another job's, moved in),
            or the runner finding the credential already gone spoils the probe
            (probeSpoiled): the fallback stays (no flap back to the group for
            the next run to be denied again), a Warn names the uid (once per
            uid in a row), and while groupDenied holds Status.Warning
            (SpoiledWarning: the Accounts tab's warning, the checklist's
            DetailAgentShared) says the credential is every user's because
            something else on the staging volume interfered, or under
            agent.require_group the block's Detail says so, until a probe gets
            the runner's own answer (taken, denied or refused); a denial borne
            out as a run's is (deniedHere) or a volume still refusing the
            group keeps them; a probe ends by itself after the claim timeout plus
            staleFor, and Wait (the app's Run, last) waits for one in flight
            at a stop, so its job dir still goes. Status.HandoffMode says how a
            handed credential reaches a live runner: group, world (not in the
            group, denied, or the last stage's volume refused the group,
            volumeRefused), group_required, or failed (ProblemHandoffFailed:
            a non-refusal error giving the runner the group's file); the heartbeat's setup block
            carries it as agent_credential. A container
            credential always wins; a runner that can't take a hand-off gets
            nothing and is told to update. A refusal's detail says where to
            replace the credential: the Accounts tab for the handed one, the agent
            container for its own.
            bridge#84: Backend openai-compatible runs CLI codex (Runner.cli; ID()
            stays openai-compatible for telemetry, routing and pricing) against
            Options.Endpoint(), the base URL read for every Status and Run (the page's
            change applies at once; "" is ProblemNoEndpoint). Status gives the backend
            its own CLIs entry (codex's version; the credential only the vault's
            endpoint_api_key, handed over: the container's own codex login or OpenAI
            key never counts for, nor goes to, an endpoint); no key is no problem (a
            local server takes none); a runner without endpoints is ProblemOutdated.
            Run sets req.Endpoint, stage writes it into request.json, and the handed
            credential's CLI is codex. SupportsWeb is false for it; a refusal's advice
            points at Settings > Agent, and another address clears it (a refusal is
            kept with the address its run went to, not the address when it came
            back). A run with no
            model (cleared on the page while another backend waits for the restart)
            is the agent unavailable, never staged. Run reads the address once and
            asks Options.Credential(cli, endpoint) for that address's own key
            (accounts.Agent hands one only to the address it was entered for), so
            no key read after a save can be another address's. The handed credential is cut
            from the CLI's output before it is read (an endpoint may repeat the key
            in its error), when it is minCutSecret (8) bytes or more: a short
            stand-in key ("x", "none", "ollama") would be cut out of codex's JSON
            stream and its answer, losing the usage and the result. A group probe goes as an endpoint request (probeModel,
            probeEndpoint), which the runner takes the credential for whatever the
            container has of its own.
            An endpoint's model is whoever answers at the address, and codex runs
            its commands as the runner's uid with its sandbox off, so in the agent
            container such a run could read the subscriptions' credentials, plant
            /agent/codex/config.toml for a later subscription run, or leave a
            process behind. So the backend's runs go to the endpoint's OWN agent
            service (service.go): Options.Dir is agent.endpoint_staging_dir and
            Options.AgentDir the agent container's staging dir, and Status is
            ProblemEndpointService (not ready, nothing staged) with none set, a dir
            shared with the agent's (one dir, or one inside the other, by path or
            os.SameFile), a runner.json without endpoint_only, or one owned by the
            uid of a live runner.json in the agent's dir (the same user); then
            ProblemOwnCredentials while that service holds a credential or reaches
            /agent (runner.json's own_credentials, or a CLI entry with one;
            Status.Found is its found, for Settings > Agent alone, never Detail;
            judged before ProblemNoEndpoint, which Settings > Agent shows as a
            running service). A
            not-running Detail on this backend names agent-endpoint and its start
            (docker compose --profile endpoint up -d agent-endpoint) and the
            agent.endpoint_staging_dir setting, never the agent container. The
            claude and codex backends refuse an endpoint-only runner in their dir
            (ProblemEndpointOnly). Dir() is the dir the runs go to (the page's
            staging_dir, the engine's log).
  agentrun/ `audiosilo-bridge agent-runner`, the ONLY thing in the agent container (Linux
            only). It sees the staging dir and /agent (secrets/, codex/), never a
            library or the Bridge's data. Main sets umask 077 for the whole process
            (os/exec can't set a child's, and nothing the runner writes relies on the
            default: what the Bridge reads is chmod'ed 0644 explicitly), so whatever a
            CLI or its helpers write is private. --slots 1-8 (each a concurrent CLI
            run; the Bridge follows it as its agent concurrency). The loop: CLIs
            detected at the start and again every 10 min or when a run finds its CLI
            missing (in the background, so runner.json never goes stale); runner.json
            rewritten every 15 s; ORPHANS (claimed, not running here, heartbeat older
            than 30 s: an earlier runner's) finished at the start and with every
            status write, before the Bridge's 60 s stale limit; the staging dir
            scanned every 1 s while a slot is free, oldest request first, everything
            through an os.Root, the claim made inside the job dir already opened
            (never through its path: the Bridge reads the claim as the runner's word
            that it ran that very dir, agentbox's trust.go). execute: request.json decoded strictly, a missing CLI
            or credential is Exit unavailable, prompt.txt bounded, the argv built HERE
            with agent.ClaudeArgs / agent.CodexArgs(CodexSandboxOff) (one copy of the
            flags). The child's environment is an ALLOW-LIST: PATH, LANG, TZ, a
            per-run TMPDIR and HOME, DISABLE_AUTOUPDATER=1, the CLI's own config dir
            (a per-run CLAUDE_CONFIG_DIR; CODEX_HOME on /agent/codex, where the login
            lives) and exactly ONE credential, a subscription first
            (CLAUDE_CODE_OAUTH_TOKEN; codex's device login in auth.json), else the
            API key (ANTHROPIC_API_KEY; OPENAI_API_KEY, also passed as
            CODEX_API_KEY), each from the environment else
            /agent/secrets/<lowercase name>; never the other CLI's, never argv, a log
            or a file the Bridge reads. CODEX_HOME is wiped of everything but
            auth.json and config.toml when the first concurrent codex run starts and
            when the last ends (codex writes the whole environment into
            shell_snapshots/, spike 2). credential_since comes from an in-memory
            fingerprint of the credential, never written. spawn: its own process
            group, stdout/stderr capped, the heartbeat touched every 5 s, cancel
            checked every second; a cancel, the timeout or the runner stopping sends
            SIGTERM to the group and SIGKILL 10 s later, and what is left of the group
            when the CLI exits is killed. A run cut short by the container stopping
            is Exit unavailable (the book parks and resumes). finish writes exit.json
            (O_EXCL, never replacing a file), copies codex's last message (a link
            refused), opens work/out/ for the Bridge (files 0644, dirs 0777 so the
            Bridge can empty them, links skipped, never followed) and renames done.tmp
            to done. Login: codex runs `codex login --device-auth` with the
            allow-listed environment and CODEX_HOME on the volume; claude prints how
            to give the container a `claude setup-token` token.
            Phase 2b: runner.json says handoff: true (and, bridge#25, its groups,
            its own effective gid first); execute reads the job's
            credential.json (agentproto.DecodeCredential) and DELETES it before
            the CLI starts, and childEnv uses it only when the container has no
            credential of its own for the CLI (claude: the OAuth token or
            ANTHROPIC_API_KEY; codex: OPENAI_API_KEY and CODEX_API_KEY).
            bridge#84: runner.json says endpoints: true. A request with an endpoint
            takes only an endpoint_api_key credential.json (another kind is refused,
            and a non-endpoint run refuses an endpoint key), whatever the container
            has of its own, and runs keyless without one; endpointEnv is baseEnv, a
            per-run empty CODEX_HOME under the run's tmp dir (the device login out of
            reach; /tmp works for exec, checked on the image) and
            AUDIOSILO_ENDPOINT_API_KEY only: never OPENAI_API_KEY, CODEX_API_KEY or
            the shared CODEX_HOME, whose wipe brackets skip such a run.
            Options.EndpointOnly (--endpoint-only) makes the runner the
            endpoint's own agent service: it runs only requests with an endpoint,
            and any other runner refuses those (both Exit unavailable, after the
            hand-off is taken and deleted, no CLI started: endpointOnlyRefusal,
            endpointElsewhere), never touches --home (/agent), and refuses its
            runs (endpointBlocked) while credentialProblem (logged with each
            refusal: a variable's name or a path, never a value): one of the
            four credential variables or the Bridge's vault variables
            (AUDIOSILO_BRIDGE_SECRET_KEY, AUDIOSILO_BRIDGE_GITHUB_TOKEN) in its
            environment, homeReachable (the
            home listable, writable or searchable by its uid: not missing or
            closed, the image's 0700 /agent of uid 10002 as an anonymous volume
            being closed to 10003), or credentialMount (mounts.go, over
            /proc/self/mountinfo on Linux; unreadable counts as holding): a
            mount (anywhere, /dev included; only the kernel's own filesystems
            are passed over, by type) that is compose's agent volume by name,
            whole or a subpath, is mounted by a credential file's name (at its
            point or from its source), or holds a credential's file or the
            agent home's marker .audiosilo-agent-home (markHome writes it into
            the agent container's home at the start) anywhere within
            maxMountDepth (8) folders (or links: a run follows one; a link to a
            folder already walked, by device and inode, is not walked again,
            while a folder's own entry always is, as two folders can share an
            inode on overlayfs, Unraid's user shares or mergerfs) below its
            point, breadth first, matched by name from the listings
            (credentialRel), a folder another mount is mounted at left to that
            one's walk (Unraid's /mnt/user mounted whole: the vault at
            appdata/audiosilo-bridge/secret.key); a tmpfs (a host's /dev/shm
            or /run/user/<uid> bound in) and the container's own root at
            their point and one dir below (the rules and the file list are
            in mounts.go), the Bridge's vault
            (secret.key, secrets/<name>.enc, or those names mounted alone) and a
            container runtime's socket (docker.sock, podman.sock,
            containerd.sock: every container's files; runtimeSocketPaths names
            them where a host's /run, a tmpfs, keeps them a folder or two down:
            podman/, containerd/, docker/containerd/) included. BR-OPENAI-2: the
            walk fails closed: a folder it can enter but not list, one deeper
            than maxMountDepth, more than maxWalkEntries (100,000) entries over
            the whole walk (each folder read up to one past it, never whole; a
            library mounted by mistake: the compose example mounts only the
            staging volume), the root with more than maxMountChildren (1024), a
            look past lookTimeout (5 s, through fsutil.StatWithin/LstatWithin/
            ReadDirNWithin: a hung NFS or SMB mount) or the walk past walkBudget
            (20 s) each count as holding, saying to mount narrower folders.
            Passed over as a run's own, never a host's: the per-run folders
            the service holds in its TmpDir (run-<id>, version-*), by their
            exact paths (Runner.ownTmp, held from before each is made until
            it is gone; codex keeps config.toml there), and a file of a
            credential's name a run planted to lock the service out (prompt
            injection: `touch /tmp/auth.json`), in its TmpDir alone and only
            while that is a tmpfs of its own (runAreaMount, from mountinfo:
            the mount holding TmpDir a whole tmpfs, root "/", mounted at
            TmpDir itself, alone at its point, hidden by no later mount; the
            compose example's `tmpfs: ["/tmp"]`) that held no entry at all
            when the service started and is still on the device it showed then
            (Runner.tmpFresh, tmpFreshDev: looked at before detect makes its
            version-* there), and never while the service runs as uid 0 or as
            the overflow uid 65534 (runFilesPass; mountinfo can't tell the
            container's own tmpfs from a host's bound whole at TmpDir,
            /dev/shm, /run/user/<uid>, a shared emptyDir: the service is pid 1
            and its tmpfs starts empty, so one that doesn't held a host's
            files; root owns a host's files, and a user namespace shows every
            unmapped owner's as nobody's): owned by the service's uid,
            reached from TmpDir through folders alone, never a link nor
            another mount's point, and on the device mountinfo shows for that
            tmpfs (its major:minor, mount.dev: never a file system mounted
            over TmpDir since mountinfo was read; runMade). Such files are
            swept (sweepRunFiles: a fresh walk, then each removed, deepest
            first, through its folders opened without following a link and on
            that same device, while still the service's, a folder only when
            empty) after each job that ends while the service runs (a stopping
            one leaves them, the heartbeat touched first), never when it
            starts: a file found then refuses the runs, named on the Settings
            card, and stays. Ownership alone is no
            proof (a host folder bound there, or a share squashing owners,
            CIFS uid=10003 or NFS all_squash, shows a host's secret.key as the
            service's), so the staging dir, on any file system, passes no such
            file and sweeps none: it refuses the runs and the Settings card
            names its path for the admin to remove (fail closed); a TmpDir that
            is not a verified tmpfs passes and sweeps nothing either, nor does
            any other place. Another uid's file still refuses. The walk runs once
            per status tick (tickMounts, which leaves a walk in flight to stand
            for its own rather than queue behind it: two slow walks in a row
            would hold runner.json past RunnerFreshFor) and again before each
            endpoint run starts (execute's refreshMounts: a credential that
            appeared since the tick refuses the run); every other call takes
            the last answer (mountProblem,
            which walks only when there is none); spawn's poll reads the last answer every second and
            ends a run in progress (exit unavailable, endpointBlocked) once a tick
            finds a credential. runner.json says endpoint_only, own_credentials
            and found for the Bridge's Status. The agent container's runner
            (not --endpoint-only) chmods its home, secrets/ and codex/ 0700 at
            the start (closeHome; a folder only, never through a link: closeDir
            opens it O_NOFOLLOW and fchmods what it opened). Main
            makes that runner a child subreaper and not
            dumpable (endpointHardening, Linux only; elsewhere it refuses to
            start): whatever a run starts becomes the runner's child however it
            detaches, and no run reads the runner's memory or environment (later
            runs' keys pass through it). Every CLI runs in a session of its own
            (Setsid, so nothing joins another run's group), and the sweep
            (sweep.go, killStrays over /proc) before each CLI starts and after it
            ends SIGKILLs the runner's children in a session that isn't a running
            CLI's or the runner's own, with all they started, and reaps them;
            where the pid namespace holds nothing else (onlyStrays) a kill(-1)
            follows, which no fork slips past. The sweep, the CLI's start and
            its session's record hold sweepMu together, so another slot's sweep
            never takes a CLI just started for a stray. That service never runs
            a job its own uid made (planted: the job dir or request.json owned
            by selfUID): a run could leave one in the staging dir to run again.
            It runs one job at a time (New refuses --slots over 1, and the
            Bridge's Status caps the endpoint backend's slots at 1 whatever
            runner.json says): concurrent runs share its user. Main refuses to
            start unless it is its container's pid 1 (no tini): any other
            process there shares its user, dumpable and traceable by a run.
            Accepted residual risk: a run still going shares the runner's uid,
            so it can write its job's done and exit.json itself, and the Bridge
            stages the next job while that run goes on (until its CLI ends and
            the sweep after it). With one slot and the sweeps, and an endpoint run
            holding its own key already, all it can reach is the next job's key
            after the address changes (another endpoint's). Per-run uids would
            close it: bridge#86.
  endpoint/ bridge#84: Settings > Agent's Test connection, a leaf (standard library
            only). Check(ctx, client, base, key): GET <base>/models (Bearer key
            when set), then POST <base>/responses with {} to learn whether the
            Responses API is there (404/405 no; 400/422/2xx yes, the route
            answered; else unknown with the status). NewClient: 15 s, redirects
            never followed (the key would go along; the error names where to), no
            proxy from the environment.
            Bounded: 4 MiB read, 1000 models, printable ids of 200 bytes at most,
            sorted, deduplicated. What a model says: context from context_length,
            context_window, max_context_length or max_model_len; tools from
            supported_parameters, or capabilities (a list, or an object's
            tools/function_calling/tool_calling). Errors are the page's sentences
            (refused the key, ends before /models, redirects, answered N, not a
            model list, couldn't reach), the endpoint's own words cut to 300 bytes,
            one line, the key replaced by "[the key]".
  workerproto/ Phase 1b: the worker wire protocol, a leaf (standard library only)
            shared by api (the routes), workers (the dispatcher) and worker (the
            worker), so the two sides can't drift. Version (1) rides every call in
            X-AudioSilo-Worker-Protocol; another is 409 protocol_mismatch with the
            Bridge's version. Bump it only for a change an installed worker can't
            follow (it refuses every installed worker until it updates); a new field
            isn't one (the routes decode leniently). The unit is a SEGMENT (a FLAC,
            its start and duration in the book, the decode options, an opaque id,
            the FLAC's size and sha256), so Phase 1d's duration windows need no bump.
            The result's raw transcript is the request BODY with ResultMeta in the
            query: mlx output may hold NaN, which isn't JSON. The errors
            (ErrUnauthorized, ErrUnknownTask, ErrNotHeld, ErrInvalidResult) are the
            dispatcher's and map to 401/404 unknown_task/409 not_held/422.
  workers/  Phase 1b, the Bridge's side. Hub: the in-memory segment queue (the
            engine's work dir is the truth), 60 s leases renewed by 15 s beats, and
            the registry of workers heard from (connected = a call within 45 s).
            Tokens: asw_ + 64 hex, kept as sha256 in the workers table, deleting the
            row revokes (and requeues what it held); only Authenticate adds a worker
            to the registry (revokeMu orders it against RevokeWorker), so a call in
            flight when its worker is removed is refused, never brings it back. Run(seg) queues and waits;
            ErrNoWorker as soon as the segment sits unclaimed with none connected
            (none was, or the holder's lease ran out). The task id hashes the audio's
            sha256 + options, so a restarted Bridge asks for the same task; a beat on
            a QUEUED task ADOPTS it (a new attempt) for the worker still decoding it;
            a result is taken whoever holds the task (same audio, same options); a
            finished or cancelled id is remembered 10 min so a late beat hears
            not_held (stop), not unknown (carry on). Results must pass
            transcript.Complete. WhenConnected closes on a connection after none (the
            edge is read from the state in touchLocked, never kept): a local decode
            yields, app's followWaiting looks at once. Router: the engine's
            asr.Backend. Remote while a worker is connected (writes the raw where a
            local decode would, fsutil.WriteFileAtomic), else Wait() (asr.
            worker_fallback == wait, read per segment) parks asr_worker_waiting, else
            the Bridge's own backend (prepared lazily, stopped and re-routed when a
            worker connects mid-decode, never started for one that connected while
            it was prepared); no usable local backend is a wait too.
            Detect is always available (so the executor never re-detects), CanRun
            says whether a segment would run now (followWaiting's condition). ID/
            Detect report the route available now. Each completed segment records its
            actual backend, device, model, route and decode time in asr.json. Detected
            chapters retain the original window numbers under windows. Old raws use
            the saved stage defaults. The top-level backend, model and language stay
            the configured ones KeptTranscription compares, whoever decoded; a resume
            that decodes under another configured model (locally) or language marks
            asr.json settings_changed, which KeptTranscription never reuses (with no
            raw made yet, the new settings simply replace the recorded ones). A reuse
            also needs each recorded segment's model to be one that would decode it
            now (the Bridge's own, or a paired worker's, connected or not:
            Hub.PairedModels, the model each worker's last hello stored, so a
            restart or the only worker offline never rules its segments out; a
            revoked worker's, or one whose model changed, does), and settings that
            have loaded (blank: none);
            SettingsMatch is that rule for the reuses that take the transcripts as
            they are (the read-along reuse table, a chapters or read-along run
            continued, chapters an earlier run found, except a finished whole run's,
            which a chapters run never replaces, so its list is written as it is;
            bridge#159). The scheduler learns local and remote rates
            separately and the heartbeat reads the current route on each beat.
  worker/   Phase 1b, `audiosilo-bridge worker`: client (token + protocol header on
            every call; the FLAC checked by size and sha256), Run (Select +
            EnsureReady, ffmpeg checked for mlx-whisper; hello; then a loop: send
            kept results, resume the segment in hand, claim), keepLease (beats every
            HeartbeatEvery from the claim on, through the FLAC's download as well as
            the decode, since a big FLAC on a slow link outlasts the 60 s lease; stops
            both on not_held or a refused token, tolerates an unreachable or
            restarting Bridge for unknownGrace = 30 min, follows an adopted attempt)
            and the spool (<data>/spool: current.json + <id>.flac = the segment in
            hand; results/<id>.json + .meta.json = transcripts not yet taken). A
            refused token or another version is retried every 5/10 min and never
            exits (a service manager would loop). install.go: Service renders a
            launchd plist (KeepAlive, ProcessType Interactive, the install's PATH,
            the log in <data>) or a systemd user unit (Restart=always, every word
            quoted with % doubled), Install/Uninstall run launchctl/systemctl
            through an injected Run; the token goes to <data>/worker.token (0600),
            never into the service file. A decoder outlives a kill -9 of a worker
            started by hand (spike 4); launchd and systemd end the job's process
            group/cgroup, so an installed worker doesn't leave one. Install on
            macOS waits for launchd to unload the old job after bootout
            (launchctl print, up to 10 s; bootout returns while it is still
            tearing down) and retries the bootstrap with a growing pause (it
            fails with exit status 5 meanwhile); a final failure names the
            manual launchctl bootstrap command. Sleep is injectable for tests.
            InstalledArgs reads the service file back into its argv (the
            plist's ProgramArguments in XML, converting binary plists with plutil; the unit's first ExecStart,
            "quoted" or bare words with only \\ and \" escapes and %% $$
            undoubled), Render's inverse (a round-trip test holds it); no
            file wraps fs.ErrNotExist, and anything else systemd would read
            differently (a specifier, a $VAR, a prefix, another escape, a '
            in a bare word, a lone ;) is an error, which `worker install`
            prints before any --bridge refusal. `worker install` (cmd
            worker.go carryForward) parses that argv with the same flag set
            that wrote it and keeps each written flag (--bridge, --data, --backend, --model, --whisper-cli; never
            --token) the command line didn't give, so an update keeps a
            customised worker. On install, --data takes precedence over
            AUDIOSILO_WORKER_DATA, followed by the installed folder and the
            default; the environment replacing a different installed folder
            prints one line naming both. --reset-model clears the saved model override. A file that doesn't
            parse keeps nothing and says so on stderr. Uninstall names the
            kept --data. The client appends each route to the --bridge path as
            written (EscapedPath), so a proxy prefix's "(" or "!" reaches it
            unescaped.
  workerdist/ the worker's own distribution, a leaf: the gzipped builds the
            images carry in /usr/local/share/audiosilo-bridge/workers
            (DefaultDir; audiosilo-bridge_<os>_<arch>.gz for the fixed Platforms
            darwin/arm64, darwin/amd64, linux/amd64, linux/arm64, the Bridge's own
            VERSION, never embedded in the binary), Open (the file name comes from
            the set, never the request; ErrUnknownPlatform, ErrMissing with the
            releases URL when the folder is absent: a native run), Available, and
            install.sh (go:embed, POSIX sh): Address baked in single-quoted by
            Script. Address validates the request's Host first (ErrAddress for a
            host a script can't carry, whatever public_url says), then takes
            public_url as set (scheme and path prefix, trailing slashes trimmed,
            so it equals the Workers tab's command) when it is a plain http(s)
            address (no user, query or fragment; a plain path) on the request
            Host's host and port: hosts case-insensitive, a missing port on
            either side public_url's scheme's default (a TLS proxy's request
            arrives as plain http with the client's portless Host). The prefix
            may hold RFC 3986's pchar (unreserved, %XX, the sub-delims and
            ":" "@") but never "'", which would end the single-quoted
            bake-in; each sink carries the rest as written (install.sh's
            double-quoted expansions, curl, which globs only "[]{}", the plist
            XML-escaped, the unit quoted with % and $ doubled), a test per
            character. Otherwise the
            request's http://Host, reachable from that computer by
            construction. The admin sets public_url; the Host shows the fetching
            computer reached that host. The download URLs are under it, prefix
            included. When install.sh can't be served (no folder, a bad Host) the
            route still answers 200 with ErrorScript: it prints why to stderr and
            exits 1, since `curl -fsSL` drops an error status's body and sh would
            exit 0 on nothing. The script
            (one main function, called on its last line, so a download cut
            short runs nothing) takes --token (required the first time; an
            update reuses the data dir's saved token), --run (says a --run start
            doesn't save a --token it was given; one that lands in the folder the
            installed service runs from says the service keeps the old program
            until it restarts, with the restart command), --dir; detects uname (a Rosetta terminal on
            Apple Silicon takes arm64). With no --dir it reuses the installed
            service's folder (installed_dir: the launchd plist's first
            ProgramArguments string, the systemd user unit's first ExecStart word,
            as `worker install` writes them; only an absolute path to an existing
            folder this user can write, with nothing the file had to escape,
            `\ % $ & < >`, else the default ~/.audiosilo-bridge-worker/bin, which
            `worker install` then points the service at) and says so; an explicit --dir
            wins. It downloads to a temp file in the target dir, checks `version`
            runs, moves it to <dir>/audiosilo-bridge and runs `worker install` (or
            `worker` with --run). On a tokenless update with no data or token in
            the environment, the downloaded binary runs worker install --check-token
            before replacing the old binary, so the data folder is found by
            `worker install`'s own carryForward, escaped paths included (the
            script reads no --data itself). A first install or
            foreground start takes AUDIOSILO_WORKER_DATA or the default. Its tests run it end to end with a fake curl
            (and a fake uname for the other OS's service file), each run in a
            temp HOME holding service files rendered by worker.Service, so no
            test reads this computer's own.
  app/      bridge#84: agent.go is Settings > Agent. AgentSettings answers the
            saved backend, the running one (box.ID(); a backend applies at the next
            start), the endpoint, config.ModelStages, the endpoint key's state
            (agentCreds, never the key), the env-locked keys and, while the
            openai-compatible backend runs, Service (endpointService over
            box.Status(): not_running, running (no problem, or no endpoint set),
            else refused with detail and found). SaveAgentSettings
            refuses (ErrLocked) a change to a value the environment sets, saves,
            hands the engine EndpointModels (SetCompatibleModels) and, when the
            running endpoint's address or models changed, agentChanged (the books parked on
            the agent try again; agentCredentialChanged goes through it too).
            CheckEndpoint runs endpoint.Check from the Bridge (the agent container
            has no way to be asked; both reach the network alike) with
            b.endpointClient, and with the endpoint's key ONLY for the saved
            address the key was entered for (agentCreds.EndpointKey; KeySent says
            which): an address typed into the form is checked without it. The
            endpoint failing is the answer's error. A save that changes the
            address removes the key (dropStaleEndpointKey, also run at the start
            for an address config.yaml or the environment moved), so the page
            asks for the new address's. SetAgentCredential passes the address the
            page showed beside an endpoint key (normalized) to agentCreds.SetFor.
            engine.go's agentBackend names codex or openai-compatible, else claude;
            the box takes Endpoint as a func reading config each time.
            Phase 4b: audible.go also builds audiblejob's Importer (the
            mapping registry, the mount, the engine's ffmpeg else tools.ffmpeg_path,
            <data>/audible/tmp swept at start) and registers audible.import;
            the Importer is the runner's ClaimHolder and its Wake is
            runner.Wake. sweepAudibleLoop runs every audibleSweepInterval (24 h):
            Importer.Sweep over the tmp dir (running imports kept), then
            audibleSwept cleared and sweepAudible re-run over every placement
            folder seen so far (audibleFolders, a union across rounds).
            Phase 4a: audible.go wires audibleacct (OnChange kicks a beat) and
            registers audiblejob (so the heartbeat's kinds, and the server's
            features, gain audible); the Backend's Audible section: Audible (the
            accounts, the heartbeat's books libraries, the server's people read
            live from GET /bridge/users, other_server when the mapping's server_id
            isn't the pairing's), Start/FinishAudibleSignIn, MapAudibleAccount
            (each checks the library is a books one the server listed and the
            person is one GET /bridge/users lists), RemoveAudibleAccount; the
            setup checklist's audible input. The server's Audible routes are not
            behind the console's module toggle (the podcasts precedent): the page
            signs in either way and says the module must be on for polls.
            Phase 2c-1 wires the guarded client and both podcast handlers,
            advertises their kinds (2c-2a also fetch/download and retain/light),
            opts fetch into the generic interactive pool (2c-2b),
            uses the resolved engine probe for podcast audio, warns for allowed
            non-public CIDRs at start
            and on Status, and redacts podcast params/results/errors for page
            job lists and details. The warning reflects the running client until
            restart, including after an unrelated settings save.
            The wiring and the page API's Backend: Conn holds the pairing (settings
            pairing.*, the token in the vault) and the link; the heartbeat loop beats
            every 30 s or when kicked, records the server's libraries (under b.mu,
            beatGen-checked, before the link counts as ready), wakes the runner
            to compare negotiated eligibility on every successful reply (2c-2b),
            and starts a mapping
            check (in the background; one asked for while another runs is queued
            and beaten once, by it) when they changed or one is due, then beats
            again with the results. Phase 2b: the beat carries the setup checklist
            (setup(ctx), setup.Checklist) once the server accepts it (see link/).
            accounts.go wires internal/accounts: newAccounts (the GitHub sign-in
            with the token source's onChange, the agent vault), a start deletes an
            earlier Bridge's sealed github_pat once (forgetSealedGitHubPAT, best
            effort: one sealed with another key, or a failed delete, never stops
            the start; the env token is read live), githubChanged kicks a beat
            and re-admits contrib_unavailable books when the Bridge can contribute,
            and wakes a generate job's owed share parked contrib_unavailable in its
            own loop (wakeParked) (a sign-in resumes the sidecars.generate job waiting on one; a refresh
            that works again re-admits them through OnChange, and their park carries a
            retry_at besides, bridge#25; sidecars.contribute
            never parks: it fails asking for a sign-in, or for the sign-in's
            refresh to go through, and a share again); generate gets contribCredential (why
            no token resolves) as Options.ContribCredential,
            agentCredentialChanged re-admits agent_credential_refused and
            agent_unavailable; the Backend adds Accounts, StartGitHubSignIn,
            SignOutGitHub, SetAgentCredential, DeleteAgentCredential. A budget
            saved on the page (SaveSettings, agent.monthly_budget_usd) records
            BudgetReviewedAt (the checklist's budget item) and re-admits
            budget_exceeded books. meta.correct (correct.New over
            metaops.NewClient(metadata.base_url)) and sidecars.contribute (the
            engine's sharer) are registered, so the heartbeat advertises them. The runner sees the link (server()) only once a
            heartbeat on it went through, so no job, a resumed one included, runs
            before the server's libraries are known. A 401 on the CURRENT link
            refuses it with a reason the page shows (Conn.Refuse(cl) and accept(cl)
            ignore any other link: one a re-pair or an unpair replaced, still in use
            by a job or a call that started before). The pairing's identity
            (pairing.id, jobs.Options.Pairing = Conn.jobsPairing, carried by the
            link: link.Client.WithPairing) is made by Pair (kept by a pairing with
            the same server while the token is refused), deleted by Unpair, and
            made at the first start of a paired Bridge that has none (an
            upgrade: openConn gives the job rows from before 0021 of its server
            to it, so a job running then resumes; another server's, or all while
            unpaired, to an id no pairing has). Pair's save and Unpair are
            serialized (Conn.pairMu), so an unpair is never undone by a refused
            pairing's re-pair that read the id it keeps. An
            unpair on the page forgets the token and the id, then stops the
            pairing's jobs (Conn.onUnpair -> jobs.Runner.Unpaired, which doesn't
            wait: the runner releases their work, releaseDropped), a failed forget
            included. A forget that failed (the token's or the id's: the data
            couldn't be written just then) is tried again at every heartbeat's
            time and as the Bridge stops (Conn.unforgotten, finishUnpair; never
            once a pairing was made since, whose token and id are the stored
            ones): left in the stores, the next start would read the pairing
            back under the same id, and a job of it a stop left running (its
            release cut short, jobs' rule) would be resumed and reported to a
            server the page showed as unpaired. With the id gone such a row is
            another pairing's at any start, paired or not, and dropped. Refusal, unpairing and
            replacing a pairing withdraw claim_min_priority from the old link;
            each new link negotiates on its own heartbeat. A 401 does NOT drop the token:
            Conn.Refuse keeps it and the heartbeat retries it every RefusedRetry (5
            min), since a demoted admin's Bridge works again once they are an admin
            again (an unpair or a new pairing revoked it for good, so a retry just
            fails); Client() is nil
            while refused, so nothing else calls in. Run LISTENS BEFORE pairing from
            AUDIOSILO_BRIDGE_PAIR_CODE, so a start that can't serve doesn't spend the
            code; a page server that fails stops the heartbeat and the runner, and
            Run returns its error. Edits go through config.SaveFile (one at a time:
            each loads, edits and writes config.yaml) and reload the config.
            Phase 1d: chapters.detect (b.gen.ChaptersJob()) is registered beside
            sidecars.describe, so the heartbeat advertises it.
            Phase 1b: workers.go: the hub (made in New, behind the page server's
            /worker/v1/*), the router (engine.go: the asr.Select backend becomes its
            Local), Workers/CreateWorker/RevokeWorker for the page, linkWorkers for
            the heartbeat (only workers that have connected; platform = GOOS/GOARCH
            plus backend and device), and followWaiting: ONE level-triggered loop that
            re-admits asr_worker_waiting books whenever router.CanRun(), looking
            every 30 s, when a worker connects (hub.WhenConnected), at the engine's
            start and after a settings save (kickWaiting). engineStarted also
            re-admits the books parked contrib_unavailable once a GitHub token
            resolves (a sign-in during the start re-admitted nothing, bridge#25),
            and starts the daily transcript sweep only once the engine is the
            running one (its hold on a book goes through the engine; with none it
            is a no-op). Those re-admits, githubChanged's and agentCredentialChanged's, and
            a changed monthly budget's (SaveSettings), run as
            Bridge.bg tasks (bgTasks), as does an abandoned generate job's wait for
            the engine (generate.Options.Background): Run stops them (their context
            ends, none starts after) and waits for them before the store closes, on
            every return, a failed listen too (bridge#80).
            Phase 1a: engine.go wires the ENGINE the way sidecars' daemon did, minus
            the folder scan, and runs it in the background from Run (the first start
            may download ffmpeg; the generate job waits for it): the event hub with
            its durable persister (enqueue never blocks; a full or closed queue
            drops), toolfetch, asr.Select, the agentbox runner as the ONLY agent
            runner, the executor, the scheduler, the supervisor (deterministic lane;
            supervisorApply, see supervisor/), the contribution poller, and two daily
            jobs (prune the 30-day event log, sweep the transcripts past
            transcripts.retention_days). The agent concurrency is the container's
            --slots: read once at the start, then followAgentSlots (every
            RunnerInterval) calls scheduler.SetAgentCapacity +
            executor.SetAgentConcurrency when a live runner.json reports another
            number. New wires generate.Handler into the runner (beside verify) with
            ServerID = the pairing's server_id. AUDIOSILO_BRIDGE_GITHUB_TOKEN was
            sealed into the vault as github_pat at every start until Phase 2b; it
            is read live now (contrib.TokenSource), and canContribute is the token
            source resolving (env, device sign-in, gh) and not refused. The heartbeat carries estimates (nil until the engine
            started): generate.Estimates, cached 5 min or until a job finishes done
            (can_contribute computed with them, since resolving can shell out to
            gh), with ASR speed, agent readiness and the budget read fresh each beat. The
            Backend adds Job(id), RetryJob (generate.Retry: ErrNotFound -> 404,
            ErrNotParked and ErrBookChanged -> 409) and Engine (the agent container from
            agentbox.Status, ASR capability, budgets and this month's spend, the
            retention).
  api/      bridge#84: agent.go, behind requireAuth: GET /api/settings/agent
            (AgentSettings), PUT (backend + openai_compatible; answers the settings
            saved; 409 locked for an env-set value, 400 for one config refuses) and
            service (AgentService {state: running|not_running|refused, detail,
            found}, null unless the endpoint backend runs);
            POST /api/settings/agent/test {base_url} (EndpointCheck: models with
            context_tokens/tools when the endpoint says, responses yes|no|unknown,
            or error; key_sent: the check carried the key, which goes to the saved
            address alone). The key is an agent credential (PUT /api/accounts/agent,
            kind endpoint_api_key; 400 with no address saved, and 400 when the
            optional "endpoint", the address the page showed beside the key, is no
            longer the saved one), never in these answers.
            transport-only HTTP of the Bridge's page (/api/*): login (rate limited),
            password (a wrong current one is 403, never 401, which signs the page
            out), status, pair/unpair, libraries + mount edits + check now, settings,
            jobs + one job (GET /api/jobs/{id}) + cancel + retry (POST
            /api/jobs/{id}/retry: 202, 404 when it isn't a sidecars job here, 409
            when it isn't parked), engine (GET /api/engine: the agent container, its
            CLIs' versions and credential KINDS, never a credential; ASR; the budgets
            and the month's spend; the transcript retention), logs, workers (list,
            POST add: the token in the answer only, DELETE revoke). Phase 2b:
            accounts.go, GET /api/accounts (GitHub: signed in, login, refused,
            the pending device code, env_token, from, can_contribute, manage_url;
            the agent: each kind set or not, when they last changed (set_at: a
            save, or a removal that left others) and when each held was saved
            (set_at_by_kind), the container's own
            credential; never a credential), POST /api/accounts/github/device
            (starts a sign-in, answers the code), DELETE /api/accounts/github
            ({accounts, revoke_error}), PUT /api/accounts/agent {kind, value,
            endpoint?},
            DELETE /api/accounts/agent?kind=; status carries setup and
            setup_complete, settings monthly_budget_usd and budget_reviewed.
            Phase 4a: audible.go, GET /api/accounts/audible (accounts, marketplaces,
            policies, paired, books libraries, people, users_error), POST
            /api/accounts/audible/sign-in {marketplace} -> {login, url, marketplace,
            expires_at}, POST /api/accounts/audible {login, redirect_url, label,
            user_id, library_id, policy, sync} (the pasted page's code is taken,
            never answered or logged), PUT /api/accounts/audible/{id} (a mapping),
            DELETE /api/accounts/audible/{id} -> {audible, warning}; session + LAN
            tested allowed and denied.
            workerdist.go: GET /worker/install.sh and GET
            /worker/download/{os}/{arch} (internal/workerdist), outside
            /worker/v1, behind lanOnly, with NO page password (a curl | sh has no
            session; the worker token in the user's command is the credential),
            install.sh's address from workerdist.Address with the saved
            public_url, the download a plain-text 404 naming the releases when
            the image's folder is absent (install.sh an error script that exits 1
            instead); status carries worker_downloads (the folder has a build).
            lanOnly refuses GET/HEAD /worker/install.sh with that error script
            (200, text/plain: a 403's body would never reach sh), knowing it by
            its path.Clean'd path (//worker/install.sh, /worker/install.sh/,
            /worker/./install.sh get it too; from the LAN they get what the
            mux answers); the address's scheme is always http (the Bridge
            serves plain HTTP; a TLS proxy shows only through public_url); every other
            route, the downloads included, keeps the JSON 403 lan_only.
            securityHeaders wraps lanOnly, so a refusal carries nosniff too.
            Phase 1b:
            workers.go serves /worker/v1/* to the injected WorkerHub: a worker token
            only (a page session is 401, and the page's routes refuse a worker
            token), then the protocol header; lenient JSON; a longer write deadline
            for the audio and read deadline for the result. lanOnly refuses any connection not from a
            loopback, private (RFC 1918, ULA) or link-local address (RemoteAddr only,
            never a forwarded header; CGNAT/Tailscale is NOT local); every route but
            login and health needs a session, loopback included (an agent container
            on the Bridge's network could otherwise reach it, spike 2). Backend errors
            are typed (ErrInvalid 400, ErrRefused 422, ErrNotFound 404, ErrLocked 409
            code locked, ErrConflict 409, ErrUnreachable 502), anything else a 500
            that is logged and never echoed.
  logring/  an slog.Handler that tees Info-and-up into a 2,000-line circular buffer
            for the page's log view (levels kept as slog.Level, encoded by name);
            ids start from the clock (Unix microseconds), so they grow across
            restarts and a page still holding the previous process's cursor gets
            the new lines. Attributes whose FULL dotted key holds
            token/password/code/key/secret/cookie/authorization are redacted in the
            ring (the process log keeps their values), groups (slog.Group, a
            LogValuer resolving to one) flattened leaf by leaf first.
            Phase 2c-1 sanitizes BEFORE BOTH sinks: feed_url values and URLs in
            messages/errors lose credentials, paths and queries. WithAttrs and
            nested groups receive the same treatment.
  web/      go:embed of the page (build-tag selected) + SPA-fallback static serving;
            the page itself (/, a client route, /index.html) always goes out with
            its CSP
web/          the Bridge's page: Vite + React 19 + TS + Tailwind v4 (npm, Node 24); dist/ is
              embedded with -tags embedui. Tooling, versions and the visual language are
              sidecars' web/ (the lock file is sidecars' with the name changed). No router:
              the tab rides the URL hash (src/lib/tabs.ts). src/api/types.ts mirrors the
              page API (internal/api) by hand; client.ts sends the bearer token, turns a
              401 into signed-out (never on login) and a 403 into the "local network
              only" screen (the guard's code lan_only; a wrong current password is a
              403 of its own route, shown as its {error}). src/lib holds the pure,
              vitest-tested logic (time, tabs, status, jobs, verify, settings,
              libraries, logs, token: localStorage audiosilo_bridge_token) plus the
              usePoll hook; components/tabs/ are the seven tabs (Status, Libraries, Jobs,
              Settings, Accounts, Workers, Logs), thin over src/lib. Jobs poll every 3 s while one
              runs (a PARKED job counts as needs attention, so it polls at 15 s: it may
              wait for days), else 15 s; a bridge.verify result renders as a file table.
              v2.7.0: the page follows the system's colour scheme (BRIDGE-17): dark by
              default, and under prefers-color-scheme light index.css redefines the brand
              tokens and the stock state shades the page uses with the server console's
              light palette (src/theme.test.ts fails a token or a used red/amber/green/pink
              shade the light block misses, and the wordmark's "Bridge" below 4.5:1 on
              the surface in either theme); public/favicon.svg is the logo's one source
              (linked from index.html, the Wordmark's glyph; the placeholder's byte copy
              is pinned to it by internal/web's test, bridge#65). The Jobs tab names a known kind
              in words only (the kind is the label's tooltip) and leads a park with its
              hint, the engine's message a Details line under it (bridge#13).
              Phase 1a: the hash is a Route (routeFromHash: "#jobs", "#/logs", and
              "#/jobs/<server job id>", the server console's link to one job, which
              the Jobs tab shows alone as FocusedJob); src/lib/generate.ts reads a
              sidecars.generate job (parkOf: a RUNNING job whose progress carries a
              park; effectiveState shows it as needs_attention, as the server does;
              canRetry; the ETA, spend and result wording), and a generate job shows
              its stage, count bar, ETA, spend and source, while parked its park, its
              hint and when it resumes by itself, a Retry button, and when done the
              files written to .audiosilo/ with any contribution links.
              Phase 1d: chapters.detect is a sidecars job too (kind label "Chapters",
              its parks and Retry; parseChaptersResult / chaptersSummary word its
              result). Podcast job labels also word Fetching episode and Checking retention.
              The page lists no stage or park names: the hint comes in the
              progress.
              src/lib/engine.ts words the Status tab's "Characters and recaps" card
              (GET /api/engine every 10 s: the agent container and its CLIs'
              credential kinds, speech recognition, the monthly budget bar, the
              per-book budget and the transcript retention, all config.yaml).
              Phase 2b: the Accounts tab (#/accounts, the console's link; after
              Settings): GitHub sign-in with the device code shown and polled
              every PENDING_POLL_MS while pending, sign out (a revoke_error shown),
              refused and env-token states, the manage link; the agent card, one
              password field per kind (src/lib/accounts.ts: KIND_LABELS,
              githubState, checkCredential). The Status tab's "Get set up" card
              (src/lib/setup.ts) shows until setup_complete, each step linking to
              its tab (agent and github: accounts; asr and budget: settings;
              libraries: libraries). Settings gains the monthly agent budget.
scripts/build-web.sh   build the SPA + embed it into bin/ (-tags embedui)
Dockerfile             multi-stage: node build -> go build (embedui, cross-built on
                       $BUILDPLATFORM, only cmd/ and internal/ copied, Go and npm cache
                       mounts) -> whisper-cpu / whisper-cuda (docker/fetch-whisper.sh:
                       sidecars' pinned release asset, sha256-checked; each target
                       fetches only its own) -> four targets: `slim` (debian-slim +
                       ffmpeg), `cuda` (nvidia/cuda runtime + the CUDA whisper-cli,
                       amd64), `agent` (see below) and `full` (slim + the CPU
                       whisper-cli; the last stage, the default). None of slim, cuda
                       and full carries an agent CLI (decision 15).
                       docker/entrypoint.sh starts as root only to own /bridge-data (a
                       chown -R only when the folder isn't PUID:PGID's yet), sets umask
                       022 and drops to PUID:PGID with setpriv. `agent` (Phase 1a):
                       debian-bookworm-slim + tini + the native claude and codex CLIs
                       (pinned CLAUDE_VERSION/CODEX_VERSION ARGs, fetched by `npm pack`
                       of the one platform package, integrity-checked, no install
                       script, no Node at runtime; codex keeps its vendor layout minus
                       the voice runtime) + this binary as `agent-runner`; uid/gid
                       10002, setuid/setgid bits stripped, /agent (+ secrets/, codex/)
                       0700 and /staging 0777, both volumes; the build runs each CLI's
                       --version, so a release that doesn't install fails there.
                       A `workers` stage (on $BUILDPLATFORM, no page, the same
                       VERSION) cross-builds the four worker builds, gzipped, into
                       /usr/local/share/audiosilo-bridge/workers of slim, cuda and
                       full (not agent). release.yml uploads the same four (with
                       the page embedded, so they also run a whole Bridge) as
                       audiosilo-bridge_<ver>_<os>_<arch>.tar.gz + checksums.txt to
                       the tag's release (made, not as a draft, when missing).
                       image.yml builds all four on v* tags and dispatch (amd64+arm64;
                       cuda amd64; agent -> :<tag>-agent, :latest-agent).
compose.example.yaml   three services: the server (libraries :ro), the Bridge (the same
                       folders :rw, AUDIOSILO_BRIDGE_AGENT_STAGING_DIR=/staging, the
                       optional AUDIOSILO_BRIDGE_AGENT_BACKEND, the commented
                       ..._AGENT_OPENAI_COMPATIBLE_{BASE_URL,MODEL} and
                       AUDIOSILO_BRIDGE_GITHUB_TOKEN) and `agent` (:latest-agent, user
                       10002:10002 with group_add the Bridge's PGID (a YAML alias of
                       the bridge service's PGID, so the two can't differ; the credential
                       hand-off then goes to that group alone), cap_drop ALL,
                       no-new-privileges, read-only root,
                       tmpfs /tmp, its own network (a plain bridge network: the
                       internet and the LAN through the host, not the stack's other
                       containers; no egress filter, so an OpenAI-compatible endpoint
                       on the LAN is reached, and host.docker.internal by a commented
                       extra_hosts line, which the bridge service carries too for Test
                       connection), the credential
                       variables by NAME only, stop_grace_period 20s). The `staging`
                       volume is the only one both mount, outside /bridge-data (whose
                       first-start chown would otherwise reach it); `agent-config` is
                       the agent's /agent.
```

**Dependency direction** (transport-only rule): `cmd -> {app, agentrun, logring,
config}`; `app -> {api, auth, config, jobs, link, logring, mapping, secrets, store,
verify, web, generate, agentbox, agentproto, agent, endpoint}` plus the engine it wires (asr,
contrib, events, metaops, pipeline, scheduler, state, supervisor, toolfetch);
`api -> {auth, jobs, link, logring, mapping, store}` (types only; it calls the
injected Backend); `verify -> {fsutil, jobs, link, mapping, timeutil}`; `jobs -> {link, store, timeutil}`;
`mapping -> {fsutil, link, timeutil}`; `link -> timeutil`; `endpoint` (the endpoint check, bridge#84) is a
leaf (standard library only); `config -> {agent, agentproto, fsutil, ghauth,
pricing, state}`. `generate -> {jobs, link, mapping, store,
scheduler, state, pipeline, contrib, chapterdetect, audio, scratch, metaops, ebook, fsutil,
readalong, timeutil}` (+ the meta
module's extract/model), its engine and server reached through its own Engine and
Server interfaces. The agent container: `agentproto` is a leaf (standard library
only); `agentbox -> {agent, agentproto, fsutil, timeutil}`; `agentrun -> {agent, agentproto,
fsutil}`; neither imports the other, and neither the pipeline nor the scheduler
knows about either (agentbox is just an agent.Runner). The engine:
`scheduler -> {store, state, eta, events, scratch, timeutil}`; `eta -> state` (pure, imported BY
scheduler - never the reverse);
`chapterdetect -> audio` (its number words and Silence only); `readalong -> epubcfi`
(+ x/text) and `epubcfi -> {x/net/html, x/text}`, both pure leaves of the engine;
`scratch -> readalong` (its work-dir names only); `narration` is a pure leaf (x/text); `pipeline -> {audio, asr, transcript, ebook, qa, spelling, agent, repair, toolfetch, chapterdetect,
readalong, narration, scratch, secrets, fsutil, metaops, contrib, pricing, store, state, scheduler, timeutil}` (metaops since M7's
contributing stage, and the spelling stage's series glossary); `contrib -> {store, state, accounts}`
(+ the meta module's model/pack; accounts for ErrUnrefreshed alone, the sign-in reached
through contrib's DeviceTokens interface, so accounts never imports contrib); `agent`/`repair` are leaf helpers (no
scheduler/store deps; `repair -> qa` for the shared Python-compat gram/repr helpers
and the shared clip-floor predicate `qa.ClipStartInRange`/`qa.ClipStartFloorSec`);
`state` is pure. Phase 4a: `audibleacct -> {audible, link, secrets, source, store}`
and `audiblejob -> {audible, audibleacct, fsutil, importjob, jobs, link, mapping, placement,
source, store, transfer}` (Phase 4b's import; app wires both;
neither imports app or api); LibriVox L6: `librivoxjob -> {fsutil, importjob, jobs, link,
mapping, metaops, netguard, placement, timeutil, transfer, audiosilo-server/pkg/match}` (app wires it). Handlers marshal DTOs and call into the injected packages; they
hold no logic (state transitions live in `state`, dispatch in `scheduler`).
