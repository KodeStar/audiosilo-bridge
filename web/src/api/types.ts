// The Bridge page's wire format, mirrored by hand from the Go side (no codegen):
// internal/api/api.go (the routes and envelopes), internal/app/conn.go (Pairing),
// internal/mapping/mapping.go (Entry, FileCheck), internal/link/link.go
// (Library, LibraryStatus, Worker), internal/store/serverjobs.go (ServerJob),
// internal/jobs/jobs.go (Lane, Progress), internal/logring/logring.go (Entry),
// internal/verify/verify.go (Result) and internal/generate (the sidecars.generate
// progress and Result). A change there is a change here.

// POST /api/login
export interface LoginResponse {
  token: string;
}

// app.Pairing (inside Status.pairing).
export interface Pairing {
  paired: boolean;
  server_url: string;
  server_id: string;
  server_name: string;
  // RFC 3339, "" when never paired.
  paired_at: string;
  // Why a Bridge that was paired no longer is (omitted when none).
  unpaired_reason?: string;
}

// jobs.Lane
export interface Lane {
  name: string;
  capacity: number;
  running: number;
}

// secrets.KeySource
export type SecretKeySource = 'environment' | 'key file' | 'new key file';

// GET /api/status (also the reply of POST /api/pair and POST /api/unpair).
export interface Status {
  version: string;
  pairing: Pairing;
  // The last heartbeat went through less than two minutes ago.
  online: boolean;
  last_heartbeat: string | null;
  last_error: string;
  kinds: string[];
  lanes: Lane[];
  secret_key: SecretKeySource;
  public_url: string;
  server_url_default: string;
  // The setup checklist (Phase 2b), the one the heartbeat carries; complete when
  // every required item is done.
  setup: Setup;
  setup_complete: boolean;
  podcast_allow_networks: string[];
  // This Bridge serves install.sh and the worker builds (the Docker image
  // carries them; a Bridge run natively doesn't).
  worker_downloads: boolean;
}

// link.SetupItem ids, in the checklist's order (internal/setup).
export type SetupItemId =
  'paired' | 'libraries' | 'asr' | 'agent' | 'budget' | 'github' | 'audible';

// link.SetupItem
export interface SetupItem {
  // A later Bridge may add ids; the page shows only the ones it knows.
  id: SetupItemId | (string & {});
  done: boolean;
  required: boolean;
  detail?: string;
  library_ids?: number[];
  // The item waits for an ASR worker: the Workers tab fixes it (bridge#28).
  needs_worker?: boolean;
}

// link.Setup
export interface Setup {
  items: SetupItem[];
  can_contribute: boolean;
  github_login?: string;
}

// link.Library
export interface ServerLibrary {
  id: number;
  name: string;
  root: string;
  kind: 'books' | 'podcasts';
}

// link.LibraryStatus
export interface LibraryStatus {
  library_id: number;
  mount_path: string;
  mapped: boolean;
  writable: boolean;
  checked_path: string;
  error: string;
}

// api.Library (mapping.Entry plus locked).
export interface Library {
  library: ServerLibrary;
  // Where the Bridge sees the library.
  mount_path: string;
  // true: set in the Bridge's config; false: the server's root path is used.
  configured: boolean;
  status: LibraryStatus | null;
  checked_at: string | null;
  // When a check since checked_at last got no answer from the server (null
  // when none did): status is the result before it.
  unanswered_at: string | null;
  // When a check since checked_at last found the folder not answering within
  // 5 s (null when none did; never with unanswered_at, the later stands):
  // status is the result before it.
  slow_at: string | null;
  // No state stands (a check the server or the folder didn't answer, or one
  // too old): writes wait for an answered check, and status.error says why.
  unknown: boolean;
  // AUDIOSILO_BRIDGE_LIBRARIES sets the mappings.
  locked: boolean;
}

// GET /api/libraries, PUT /api/libraries/{id}
export interface LibrariesResponse {
  libraries: Library[];
}

// The settings keys that can be locked by the environment (config.Key*).
export type SettingKey =
  | 'public_url'
  | 'mapping.check_minutes'
  | 'libraries'
  | 'server.url'
  | 'asr.worker_fallback'
  | 'agent.monthly_budget_usd';

// What a segment does when no ASR worker is connected (asr.worker_fallback).
export type WorkerFallback = 'local' | 'wait';

// GET/PUT /api/settings
export interface Settings {
  public_url: string;
  mapping_check_minutes: number;
  asr_worker_fallback: WorkerFallback;
  // agent.monthly_budget_usd (0 = no cap); budget_reviewed: an admin saved it
  // (or the environment sets it), the setup checklist's budget item.
  monthly_budget_usd: number;
  budget_reviewed: boolean;
  // The keys the environment sets.
  locked: SettingKey[];
}

export interface SettingsUpdate {
  public_url: string;
  mapping_check_minutes: number;
  asr_worker_fallback: WorkerFallback;
  // Omitted keeps it; sent, it marks the budget reviewed.
  monthly_budget_usd?: number;
}

// --- Settings > Agent (internal/api/agent.go, bridge#84) ---

// agent.backend: the CLI the agent container runs, or codex against an
// OpenAI-compatible endpoint.
export type AgentBackendName = 'claude' | 'codex' | 'openai-compatible';

// The agent settings the environment can set (AgentSettings.locked).
export type AgentSettingKey =
  'agent.backend' | 'agent.openai_compatible.base_url' | 'agent.openai_compatible.model';

// agent.openai_compatible: the endpoint's address, the model every stage uses,
// and the stages' own models.
export interface AgentEndpoint {
  base_url: string;
  model: string;
  models: Record<string, string>;
}

// GET /api/settings/agent
export interface AgentSettings {
  // As saved; running_backend is the one the agent runs now (a new backend
  // applies when the Bridge restarts, the endpoint at once).
  backend: AgentBackendName;
  running_backend: AgentBackendName;
  backends: AgentBackendName[];
  openai_compatible: AgentEndpoint;
  // The stages a model can be set for, in the pipeline's order.
  stages: string[];
  // The endpoint's API key is set (PUT /api/accounts/agent, endpoint_api_key).
  key_set: boolean;
  key_set_at: string;
  locked: AgentSettingKey[];
  // The endpoint's own agent service while the agent runs the
  // openai-compatible backend, null otherwise (absent from an older Bridge).
  service?: AgentService | null;
}

// api.AgentService: the endpoint's agent service (agent-endpoint) as the
// Bridge sees it. detail says why it isn't running or is refused; found,
// while it refuses for a credential within its reach, is what it found there
// (a variable's name or a path in that service).
export type AgentServiceState = 'running' | 'not_running' | 'refused';

export interface AgentService {
  state: AgentServiceState;
  detail: string;
  found: string;
}

// PUT /api/settings/agent
export interface AgentSettingsUpdate {
  backend: AgentBackendName;
  openai_compatible: AgentEndpoint;
}

// One model the endpoint lists; context_tokens and tools are left out when
// the endpoint doesn't say.
export interface EndpointModel {
  id: string;
  context_tokens?: number;
  tools?: boolean;
}

// POST /api/settings/agent/test: the endpoint's models, whether it offers the
// Responses API, or error (why the models couldn't be listed). key_sent: the
// check carried the endpoint's API key, which the Bridge sends to the saved
// address alone (the one it was entered for).
export interface EndpointCheck {
  models: EndpointModel[];
  responses: '' | 'yes' | 'no' | 'unknown';
  responses_detail: string;
  error: string;
  key_sent: boolean;
}

// The states a job can have on the Bridge (store.Job*).
export type JobState = 'running' | 'done' | 'failed' | 'needs_attention' | 'cancelled' | 'lost';

// A park (a job waiting on something: the engine's park codes, plus the
// Bridge's own book_not_writable and library_not_writable).
export interface Park {
  code: string;
  // What it needs, in words ("" for a code with no advice).
  hint: string;
  // RFC 3339: an availability park resumes by itself then.
  retry_at?: string;
  // The park's message for people, without its code (bridge#28); absent from
  // a job parked by an earlier Bridge, whose error carries it.
  message?: string;
}

// The sources a sidecars.generate run reads.
export type GenerateSource = 'audio' | 'ebook';

// jobs.Progress, with the fields a kind adds beside them (Extra; sidecars.generate
// sends stage, eta_seconds, cost_usd, source and, while parked, park;
// sidecars.describe the same but eta_seconds, its stage "describing";
// chapters.detect the same but cost_usd).
export interface Progress {
  step?: string;
  // The English sentence, which this page shows (the code's, filled in).
  message?: string;
  // The sentence's phrase code and its values (Progress.Code and Params,
  // jobs/phrases.go): the server's console words them in the admin's language.
  message_code?: string;
  message_params?: Record<string, unknown>;
  done?: number;
  total?: number;
  // The engine's stage (state.State).
  stage?: string;
  // The engine's whole-book ETA, in seconds.
  eta_seconds?: number;
  // Agent spend so far, in US dollars.
  cost_usd?: number;
  source?: GenerateSource;
  park?: Park;
}

// generate.Result (a sidecars.generate job's result).
export interface GenerateResult {
  library_id: number;
  path: string;
  source: GenerateSource;
  // The names written in the book's .audiosilo/ folder.
  files: string[];
  characters: number;
  recaps: number;
  cost_usd: number;
  work_id: string;
  // Intake issue links, with contribute = issue only.
  contributed?: Record<string, string>;
  // Whether description.json was written with the others (absent from a Bridge
  // before Phase 1c); when it wasn't, why, in a few plain words.
  description?: boolean;
  description_error?: string;
  // The chapters the run went on without all of their text; absent when it had
  // every chapter's.
  warning?: string;
}

// What a description's no-verbatim check measured against ("none": the source
// text was already removed: an audio book's transcripts, or an ebook's text).
export type CheckedAgainst = 'transcripts' | 'book text' | 'none';

// generate.DescribeJobResult (a sidecars.describe job's result).
export interface DescribeResult {
  library_id: number;
  path: string;
  description: boolean;
  // The names written in the book's .audiosilo/ folder.
  files: string[];
  cost_usd: number;
  checked_against: CheckedAgainst;
}

// generate.ChaptersJobResult (a chapters.detect job's result).
export interface ChaptersResult {
  library_id: number;
  path: string;
  // How many chapters the narration gave the book.
  chapters: number;
  // The names written in the book's .audiosilo/ folder (none for one chapter).
  files: string[];
  source: 'audio';
}

// generate.ReadalongResult (a readalong.align job's result).
export interface ReadalongResult {
  library_id: number;
  path: string;
  // The map's name in the book's .audiosilo/ folder.
  file: string;
  // The share of the read text and of the audio lined up (0..1).
  coverage: { text: number; audio: number };
  sections: number;
  spans: number;
  audio_gaps: number;
  // The stretches transcribed again to heal the gaps.
  heal_windows: number;
  // Whether the job transcribed the book (false: an earlier run's transcript).
  transcribed: boolean;
  ebook_sha256: string;
  warning?: string;
}

// store.ServerJob
export interface ServerJob {
  id: number;
  kind: string;
  library_id: number | null;
  path: string | null;
  params: unknown;
  attempt: number;
  // The server that handed the job out ("" on jobs from before Phase 1a).
  server_id: string;
  // Typed loosely (any string still fits) so a state added later still renders.
  state: JobState | (string & {});
  progress: Progress | null;
  result: unknown;
  // A finished job's error, or, while it runs parked, the park's message.
  error: string;
  reported: boolean;
  claimed_at: string;
  updated_at: string;
  finished_at: string | null;
}

// GET /api/jobs
export interface JobsResponse {
  jobs: ServerJob[];
  // Present when the page was full: pass it as ?before= for older jobs.
  next_before?: number;
}

// mapping.FileCheck
export interface FileCheck {
  path: string;
  size: number;
  expected_size: number;
  ok: boolean;
  error?: string;
}

// verify.Result (a bridge.verify job's result).
export interface VerifyResult {
  library_id: number;
  mount_path: string;
  path: string;
  files: FileCheck[];
  writable: boolean;
  writable_error?: string;
  elapsed_ms: number;
}

// logring.Entry
export interface LogEntry {
  id: number;
  time: string;
  level: string;
  message: string;
  attrs?: Record<string, string>;
}

export type LogLevel = 'INFO' | 'WARN' | 'ERROR';

// GET /api/logs
export interface LogsResponse {
  entries: LogEntry[];
}

// api.Worker (store.Worker + what the Bridge knows now): a paired ASR worker.
export interface Worker {
  id: number;
  name: string;
  created_at: string;
  // "" until it first connected.
  last_seen_at: string;
  version: string;
  // GOOS/GOARCH, e.g. darwin/arm64.
  platform: string;
  // The speech recognition it runs (mlx-whisper on metal, whisper-cpp on cpu or cuda).
  backend: string;
  device: string;
  model: string;
  // The segments it finished, their audio and the time it took to decode them.
  segments: number;
  audio_seconds: number;
  decode_seconds: number;
  connected: boolean;
  // The segment it decodes now ("" when idle).
  task: string;
}

// GET /api/workers
export interface WorkersResponse {
  workers: Worker[];
}

// POST /api/workers: the token is shown this once.
export interface NewWorker {
  worker: Worker;
  token: string;
}

// api.EngineCLI: one agent CLI in the agent container (the kind of credential,
// never the credential).
export interface EngineCLI {
  version: string;
  // "oauth_token" | "api_key" (claude), "login" | "api_key" (codex), "" for none.
  credential: string;
}

// api.EngineAgent: the agent container as the Bridge last saw it.
export interface EngineAgent {
  backend: string;
  // The container answers and the backend's CLI has a credential.
  available: boolean;
  detail: string;
  version: string;
  slots: number;
  heartbeat_at: string | null;
  clis: Record<string, EngineCLI>;
  // The credential is a subscription login (costs are notional).
  subscription: boolean;
  staging_dir: string;
}

// api.EngineASR: where speech recognition runs now (backend "worker" and
// device "remote" while a worker is connected).
export interface EngineASR {
  backend: string;
  available: boolean;
  device: string;
  detail: string;
  worker_fallback: WorkerFallback;
  // No segment can run now: books wait for a worker.
  waiting: boolean;
}

// GET /api/engine
export interface Engine {
  // The engine is up (its first start may be downloading ffmpeg).
  started: boolean;
  agent: EngineAgent;
  asr: EngineASR;
  // 0 = no monthly cap.
  monthly_budget_usd: number;
  month_spent_usd: number;
  book_budget_usd: number;
  // A finished book's transcripts are deleted this long after its job (0 = at once).
  transcript_retention_days: number;
}

// --- the Accounts tab (internal/api/accounts.go) ---

// api.GitHubPending
export interface GitHubPending {
  user_code: string;
  verification_uri: string;
  expires_at: string;
}

// Where a contribution's GitHub token comes from (contrib.From*), "" for none.
export type TokenFrom = 'env' | 'device' | 'gh' | '';

// api.GitHubAccount
export interface GitHubAccount {
  available: boolean;
  signed_in: boolean;
  refused: boolean;
  login: string;
  signed_in_at: string;
  last_ok_at: string;
  last_error: string;
  pending: GitHubPending | null;
  flow_error: string;
  env_token: boolean;
  from: TokenFrom;
  can_contribute: boolean;
  manage_url: string;
}

// The agent credential kinds (the vault's names).
export type AgentKind =
  'claude_oauth_token' | 'anthropic_api_key' | 'openai_api_key' | 'endpoint_api_key';

// api.AgentAccount
export interface AgentAccount {
  backend: string;
  kinds: AgentKind[];
  set: Partial<Record<AgentKind, boolean>>;
  set_at: string;
  // When each kind held was saved (a kind without its own time is left out).
  set_at_by_kind: Partial<Record<AgentKind, string>>;
  available: boolean;
  detail: string;
  handoff: boolean;
  container_credential: string;
  // What the tab says beside the state ('' for nothing): the credential
  // shared with every user because something interfered with the Bridge's
  // group check.
  warning: string;
}

// GET /api/accounts
export interface Accounts {
  github: GitHubAccount;
  agent: AgentAccount;
}

// DELETE /api/accounts/github
export interface SignOutResponse {
  accounts: Accounts;
  revoke_error: string;
}

// --- the Accounts tab's Audible section (internal/api/audible.go) ---

// What an account backs up (audibleacct.Policies).
export type AudiblePolicy = 'all' | 'series' | 'manual';

// api.AudibleAccount: never a credential.
export interface AudibleAccount {
  id: string;
  label: string;
  marketplace: string;
  user_id: number;
  user_name: string;
  library_id: number;
  library_name: string;
  policy: AudiblePolicy;
  created_at: string;
  last_ok_at: string;
  last_poll_at: string;
  last_titles: number;
  last_matched: number;
  refused: boolean;
  refused_at: string;
  last_error: string;
  // The mapping was recorded on another server than the one paired now.
  other_server: boolean;
  // The account's device registered with an older device profile, so Audible
  // refuses its downloads: sign in again to keep backups working.
  old_profile: boolean;
}

// api.AudibleUser: who an account may be mapped to.
export interface AudibleUser {
  id: number;
  name: string;
  admin: boolean;
}

// api.AudibleLibrary: one of the server's books libraries.
export interface AudibleLibrary {
  id: number;
  name: string;
}

// GET /api/accounts/audible
export interface AudibleAccounts {
  accounts: AudibleAccount[];
  marketplaces: string[];
  policies: AudiblePolicy[];
  paired: boolean;
  libraries: AudibleLibrary[];
  users: AudibleUser[];
  users_error: string;
  // The server's Audible module flag (GET /api/v1/server's
  // capabilities.audible, read live): null when it isn't known.
  audible_module: boolean | null;
}

// POST /api/accounts/audible/sign-in: open url, then paste the page Amazon
// lands on back before expires_at.
export interface AudibleSignIn {
  login: string;
  url: string;
  marketplace: string;
  expires_at: string;
}

// api.AudibleMapping
export interface AudibleMapping {
  label: string;
  user_id: number;
  library_id: number;
  policy: AudiblePolicy;
}

// DELETE /api/accounts/audible/{id}
export interface AudibleRemoveResponse {
  audible: AudibleAccounts;
  warning: string;
}
