# AudioSilo Bridge

> **Use of AI:** AudioSilo is developed by me (a human), with assistance from AI, primarily Claude Code, to help me write, clean up, document, and review the code. That doesn't mean the app is generated on autopilot or "vibe coded". Nothing goes out until I've read it, tested it, and decided it belongs. AI is what lets one person keep up this pace, and I think it's important to disclose that.

> **An internal name.** "Bridge" is a working name (BRIDGE-PLAN.md decision 14).
> The images are public: pull them from `ghcr.io/kodestar/audiosilo-bridge` with no
> login.

The Bridge is the optional, always-on companion to an
[AudioSilo](https://audiosilo.app) server. It **writes** to the library folders and
runs the heavy jobs: transcription, generated character sheets and recaps,
podcast fetching, read-along alignment, Audible backups and listening place sync.
File moves are planned. The server itself can stay read-only and safe to expose
to the internet.

- **The Bridge calls the server; the server never calls the Bridge.** It pairs once
  with a code from the server's admin console, then sends a heartbeat every 30
  seconds and asks the server for jobs. Remove the Bridge and nothing breaks: its
  buttons just disappear from the server.
- **Every library mapping is checked, not assumed.** The Bridge compares a known
  book's file sizes through its own mount with what the server sees, and probes
  whether it can write there, before any job may write into that library.
- **Its own page** (port 8091) handles pairing, the library mappings, settings, the
  jobs it ran (with Retry for a job that needs attention), the agent container's
  state, the monthly budget, the ASR workers, and its log. It answers only the local network and
  always asks for its password.
- **AI agents never run in the Bridge.** They run in a separate `agent` container
  that sees only a shared staging folder and its own config: no library, none of the
  Bridge's data, and a network of its own with internet access only.

What it does today: on top of the pairing, heartbeat, job queue with leases,
mapping checks and the proof job `bridge.verify`, the Bridge **generates characters,
recaps and descriptions** (`sidecars.generate`, `sidecars.describe`), **finds a
chapterless book's chapters** in its narration (`chapters.detect`), **shares** kept
results with the community metadata (`sidecars.contribute`, `meta.correct`),
**subscribes to and fetches podcasts** (`podcast.*`), **makes read-along maps**
(`readalong.align`), and **backs up Audible books and syncs listening places**
(`audible.poll`, `audible.import`, `audible.sync` and the push loop). An admin starts
a job from the server's console or the player; the Bridge transcribes the book (or reads its
.epub), runs the AI agents in a separate container, and saves the results with the
book in its `.audiosilo/` folder, where the server picks them up. Transcription can
run on another computer with an **ASR worker** (below). The plan lives in the
workspace's `BRIDGE-PLAN.md`.

Code is licensed **AGPL-3.0** (see [LICENSE](LICENSE)).

## Run it beside a server (Docker)

[compose.example.yaml](compose.example.yaml) runs the server, the Bridge and the
agent container together. The server mounts the library folders read-only, the
Bridge mounts the same folders read-write. Mount them at the same path in both
containers and the Bridge needs no mapping. The Bridge and the agent container share
one `staging` volume, and nothing else.

1. Start both containers. The Bridge prints the password for its page once, in its
   log, on the first start.
2. In the server's admin console, open **Settings > Bridge** and press **Connect a
   bridge**.
3. Open the Bridge's page (`http://<host>:8091`), sign in, and paste the server's
   address and the code. Or set `AUDIOSILO_BRIDGE_SERVER_URL` and
   `AUDIOSILO_BRIDGE_PAIR_CODE` for the first start.
4. Back in the console, the Bridge shows as online with each library's mapping.
   **Verify** queues `bridge.verify` for a library to prove the loop.
5. Give the agent container a credential, using an account of the Bridge's own:
   put `CLAUDE_CODE_OAUTH_TOKEN` (from `claude setup-token` on any machine) in a
   `.env` file beside the compose file, or sign codex in once with
   `docker compose exec agent audiosilo-bridge agent-login codex` and set
   `AUDIOSILO_BRIDGE_AGENT_BACKEND: codex` on the Bridge. An API key
   (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`) works too, billed per token. Or pick an
   OpenAI-compatible endpoint in the page's **Settings > Agent** (its address, key
   and models, with **Test connection**) and restart the Bridge. An endpoint's runs
   go to an agent service of their own, never to the agent container: the model
   there runs commands where it runs, so the compose example's `agent-endpoint`
   (start it with `docker compose --profile endpoint up -d`) is the same image as
   `agent-runner --endpoint-only`, with its own user, its own staging volume
   (`agent.endpoint_staging_dir`), never the agent volume (at `/agent` or
   anywhere else; docker gives it an anonymous `/agent` volume from the image,
   empty and closed to its user), nor a CLI's login or the Bridge's data, and no
   credential (nor the Bridge's `AUDIOSILO_BRIDGE_SECRET_KEY` or GitHub token), as the
   container's first process (`entrypoint: ["audiosilo-bridge"]`, no tini) and one
   run at a time, and it kills whatever a run leaves behind. The Bridge refuses endpoint runs, saying
   why, while it isn't set up that way (Settings > Agent shows whether the service
   is running and names what it found, the agent home's marker file
   `.audiosilo-agent-home` included), and the service ends a run when a credential
   comes within its reach mid-run. A
   known limit: a run still going shares that service's user, so it can mark its
   own job finished early; the Bridge then stages the next job beside it, and all it can
   read is that job's key, which is only another one if you changed the endpoint's
   address meanwhile (separate users per run are tracked in bridge#86). The endpoint's key is kept for the
   address it was entered for, so saving another address removes it and the page
   asks for the new one's. The Bridge's page shows the agent as ready within
   about 15 seconds.
6. Generate characters and recaps from a book's page in the console (or the
   player, as an admin). The console shows an estimate first, then the job's stage,
   ETA and spend.

Images (`ghcr.io/kodestar/audiosilo-bridge`, public from v0.3.0, no login needed):

| Tag | What | Arch |
|---|---|---|
| `latest` | the full image: Go, ffmpeg and a CPU whisper.cpp for transcription | amd64, arm64 |
| `latest-slim` | Go and ffmpeg only, for a Bridge that never transcribes | amd64, arm64 |
| `latest-cuda` | transcription on an NVIDIA GPU (`--gpus all`) | amd64 |
| `latest-agent` | the agent container: the claude and codex CLIs, run by `audiosilo-bridge agent-runner` (and, with `--endpoint-only`, an OpenAI-compatible endpoint's own agent service) | amd64, arm64 |

Only `latest-agent` carries an AI agent CLI (decision 15). `latest`, `latest-slim`
and `latest-cuda` also carry the ASR worker builds the Bridge serves. Run it as the compose
example does: user 10002 with the Bridge's PGID added (`group_add`, so the agent
credential the Bridge hands it is readable by that group alone), all capabilities
dropped, a read-only root, its own network. The server's console shows which way
the credential goes (Settings > Bridge), and once a fix is in place (the agent
container recreated with the group, or with the same id mapping) the Bridge
notices within a few minutes, with no restart of its own. Moving the staging
volume means recreating both containers. The endpoint's service runs the same
way as user 10003 with a staging volume of its own and never the agent volume
(its `/agent` is an anonymous volume from the image, closed to 10003).

## Add an ASR worker (transcription on another computer)

Speech recognition is much faster on a Mac with Apple Silicon (Metal) or a computer
with an NVIDIA GPU. A worker on such a computer connects to the Bridge over the
local network and takes every book's transcription while it is connected; it needs
no library and no mapping.

1. On the Bridge's page, open **Workers**, name the worker and press **Add worker**.
2. Copy the one-line command it shows and paste it into a terminal on the worker's
   computer (macOS or Linux, arm64 or amd64):

   ```sh
   curl -fsSL http://<bridge>:8091/worker/install.sh | sh -s -- --token asw_...
   ```

   The script downloads the Bridge's own `audiosilo-bridge` build for that computer
   from the Bridge (the images carry them), puts it in
   `~/.audiosilo-bridge-worker/bin`, and installs the worker as a service that
   starts at login (launchd on macOS, a systemd user unit on Linux). `--run` runs it
   in the terminal instead; `--dir <path>` puts the program elsewhere. Running it
   again updates an installed worker (`--token` can be left out then: it keeps the
   saved one).
3. On a Mac the worker uses mlx-whisper on Metal, which needs Python 3 and ffmpeg
   from Homebrew; its first start builds it and downloads the model.

To install by hand, download the archive for the worker's computer from the
[releases](https://github.com/KodeStar/audiosilo-bridge/releases), check it against
`checksums.txt`, and run the commands the Workers tab shows under "Install it by
hand". `audiosilo-bridge worker uninstall` removes the service. More in the user
guide: [Running an ASR worker](https://docs.audiosilo.app/users/getting-started/running-a-worker).

## Configuration

`<data>/config.yaml`, with `AUDIOSILO_BRIDGE_*` environment overrides (a setting the
environment sets is locked on the page; an empty variable counts as unset). The data
folder is `/bridge-data` in the images (`AUDIOSILO_BRIDGE_DATA`), else
`~/.audiosilo-bridge`.

| Setting | Environment | Default | |
|---|---|---|---|
| `listen` | `AUDIOSILO_BRIDGE_LISTEN` | `:8091` | the page's address |
| `server.url` | `AUDIOSILO_BRIDGE_SERVER_URL` | | the server as the Bridge reaches it: where a pairing code from the environment goes, and the pairing form's starting value |
| `public_url` | `AUDIOSILO_BRIDGE_PUBLIC_URL` | | the page as your LAN reaches it; the console links to it |
| `libraries` | `AUDIOSILO_BRIDGE_LIBRARIES` (`<id>=<path>;...`) | the server's own root path | where the Bridge sees each library |
| `mapping.check_minutes` | `AUDIOSILO_BRIDGE_MAPPING_CHECK_MINUTES` | `10` | how often the mappings are checked |
| | `AUDIOSILO_BRIDGE_PAIR_CODE` | | pair on start (first start only) |
| | `AUDIOSILO_BRIDGE_SECRET_KEY` | `<data>/secret.key` | the key that seals the stored secrets (32 bytes, hex or base64) |
| | `PUID` / `PGID` | `1000` | the user the Bridge runs as (Unraid: 99/100); a start as another user (`--user`) needs a data folder that user owns |
| `agent.backend` | `AUDIOSILO_BRIDGE_AGENT_BACKEND` | `claude` | what the agent container runs: `claude`, `codex`, or `openai-compatible` (codex against an OpenAI-compatible endpoint: the OpenAI API, a router such as OpenRouter, or Ollama or LM Studio on your network; it must offer the Responses API). Also set on the page (Settings > Agent); a change applies at the next start |
| `agent.openai_compatible.base_url` | `AUDIOSILO_BRIDGE_AGENT_OPENAI_COMPATIBLE_BASE_URL` | | the endpoint's address up to `/v1` (`https://api.openai.com/v1`, `http://192.168.1.20:11434/v1`); http or https, no user name, password or query. Its API key is set on the page (Settings > Agent), never here, and is kept for the address it was entered for: another address (here, in config.yaml or on the page) removes it. Applies at once |
| `agent.openai_compatible.model` | `AUDIOSILO_BRIDGE_AGENT_OPENAI_COMPATIBLE_MODEL` | | the model every agent stage uses on the endpoint (it must call tools and take a long context); `agent.openai_compatible.models` (config or the page) gives a stage its own. Applies at once |
| `agent.staging_dir` | `AUDIOSILO_BRIDGE_AGENT_STAGING_DIR` | `<data>/staging` | the folder shared with the agent container (an absolute path; compose uses `/staging`) |
| `agent.endpoint_staging_dir` | `AUDIOSILO_BRIDGE_AGENT_ENDPOINT_STAGING_DIR` | | the folder shared with the endpoint's own agent service (`agent-runner --endpoint-only`), where the `openai-compatible` backend's runs go: an absolute path on another volume than `agent.staging_dir` (compose uses `/endpoint-staging`). Unset, endpoint runs don't run. Applies at the next start |
| `agent.claim_timeout_seconds` | `AUDIOSILO_BRIDGE_AGENT_CLAIM_TIMEOUT_SECONDS` | `120` | how long a job waits for the agent container to pick it up before the book waits and tries again (10 to 3600) |
| `agent.require_group` | `AUDIOSILO_BRIDGE_AGENT_REQUIRE_GROUP` | `false` | keep the Accounts tab's agent credential to the Bridge's group in every case: where the Bridge would otherwise hand it to every user on the staging volume (the agent container isn't in the group, the volume refuses the chown, the two containers map ids differently), the agent waits instead, saying why, and goes on by itself once the cause is fixed |
| `agent.monthly_budget_usd` | `AUDIOSILO_BRIDGE_AGENT_MONTHLY_BUDGET_USD` | `100` | the agent spend cap for a calendar month (UTC), across every book; `0` is no cap. Over it, books wait until the 1st |
| `agent.book_budget_usd` | `AUDIOSILO_BRIDGE_AGENT_BOOK_BUDGET_USD` | `75` | the agent spend cap for one book |
| `podcasts.allow_networks` | `AUDIOSILO_BRIDGE_PODCASTS_ALLOW_NETWORKS` (comma-separated CIDRs) | | private networks podcast feeds and artwork may come from; only for trusted feed hosts on your LAN (a list warns at start and on Status). Applies at the next start |
| `podcasts.max_feed_mb` | `AUDIOSILO_BRIDGE_PODCASTS_MAX_FEED_MB` | `32` | the largest podcast feed fetched, once decoded (1 to 64). Applies at the next start |
| `transcripts.retention_days` | `AUDIOSILO_BRIDGE_TRANSCRIPTS_RETENTION_DAYS` | `30` | how long a finished book's transcripts are kept (`0`: deleted when its job ends, or, for a book a read-along from the narration is made of next, when that one ends, or about a day later if none starts); the facts and results stay. While kept, a regenerate reuses a whole run's transcripts and a chapters job a read-along's, if the audio and the ASR model and language they were made with still match |
| | `AUDIOSILO_BRIDGE_GITHUB_TOKEN` | | a GitHub token that can open issues on the community repos, for jobs that contribute their results (`contribute: issue`) or suggest corrections; read live, never stored, and used instead of the Accounts tab's GitHub sign-in while set. An issue it (or the `gh` CLI) files waits for a maintainer to route it to intake; the Accounts tab's GitHub App routes its own |

The engine's other settings (`tools`, `asr`, `supervisor`, `contribution`,
`metadata`, the agent's models and timeout) are carried over from
audiosilo-sidecars and apply at the next start. The supervisor's automatic
recoveries are on by default; its model-assisted lane and backend failover are
always off (they would run an agent in the Bridge). The agent concurrency is the
agent container's `--slots` (default 1).

## Develop

Go 1.26 and Node 24. See [CLAUDE.md](CLAUDE.md) for the gate, the layout and the
conventions, and [PACKAGES.md](PACKAGES.md) for each package's rules.

```sh
go build ./... && go vet ./... && go test -race ./... && golangci-lint run
cd web && npm run typecheck && npm run lint && npm run format && npm test
scripts/build-web.sh                 # the page, embedded into bin/audiosilo-bridge
./bin/audiosilo-bridge --data ./data
docker build --target slim -t audiosilo-bridge:slim .   # slim | cuda | agent | full
```
