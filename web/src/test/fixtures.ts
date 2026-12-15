import type {
  AgentSettings,
  Accounts,
  AudibleAccount,
  AudibleAccounts,
  Engine,
  Library,
  ServerJob,
  Settings,
  Setup,
  SetupItem,
  Status,
  Worker,
} from '@/api/types';

// A setup checklist with every item done unless over says otherwise.
export function setupFixture(
  items: Partial<Record<string, Partial<SetupItem>>> = {},
  over: Partial<Setup> = {},
): Setup {
  const ids = ['paired', 'libraries', 'asr', 'agent', 'budget', 'github'];
  return {
    items: ids.map((id) => ({
      id,
      done: true,
      required: id !== 'github' && id !== 'agent',
      ...items[id],
    })),
    can_contribute: true,
    github_login: 'octocat',
    ...over,
  };
}

export function accountsFixture(over: Partial<Accounts> = {}): Accounts {
  return {
    github: {
      available: true,
      signed_in: false,
      refused: false,
      login: '',
      signed_in_at: '',
      last_ok_at: '',
      last_error: '',
      pending: null,
      flow_error: '',
      env_token: false,
      from: '',
      can_contribute: false,
      manage_url: 'https://github.com/settings/apps/authorizations',
    },
    agent: {
      backend: 'claude',
      kinds: ['claude_oauth_token', 'anthropic_api_key'],
      set: {},
      set_at: '',
      set_at_by_kind: {},
      available: false,
      detail: "claude has no credential: set one on the Bridge's Accounts tab",
      handoff: false,
      container_credential: '',
      warning: '',
    },
    ...over,
  };
}

export function statusFixture(over: Partial<Status> = {}): Status {
  return {
    version: '0.1.0',
    pairing: { paired: false, server_url: '', server_id: '', server_name: '', paired_at: '' },
    online: false,
    last_heartbeat: null,
    last_error: '',
    kinds: ['bridge.verify'],
    lanes: [{ name: 'light', capacity: 2, running: 0 }],
    secret_key: 'key file',
    public_url: '',
    server_url_default: 'http://audiosilo:8080',
    setup: setupFixture(),
    setup_complete: true,
    podcast_allow_networks: [],
    worker_downloads: true,
    ...over,
  };
}

export function pairedStatus(over: Partial<Status> = {}): Status {
  return statusFixture({
    pairing: {
      paired: true,
      server_url: 'http://audiosilo:8080',
      server_id: 'srv-1',
      server_name: 'Home',
      paired_at: '2026-10-15T10:00:00Z',
    },
    online: true,
    last_heartbeat: new Date().toISOString(),
    ...over,
  });
}

export function libraryFixture(over: Partial<Library> = {}): Library {
  return {
    library: { id: 1, name: 'Audiobooks', root: '/audiobooks', kind: 'books' },
    mount_path: '/audiobooks',
    configured: false,
    status: {
      library_id: 1,
      mount_path: '/audiobooks',
      mapped: true,
      writable: false,
      checked_path: 'Author/Book',
      error: '',
    },
    checked_at: '2026-10-15T10:00:00.123456789Z',
    unanswered_at: null,
    slow_at: null,
    unknown: false,
    locked: false,
    ...over,
  };
}

export function jobFixture(over: Partial<ServerJob> = {}): ServerJob {
  return {
    id: 7,
    kind: 'bridge.verify',
    library_id: 1,
    path: 'Author/Book',
    params: {},
    attempt: 1,
    server_id: 'srv-1',
    state: 'running',
    progress: { step: 'stat', message: 'Comparing the files', done: 1, total: 4 },
    result: {},
    error: '',
    reported: false,
    claimed_at: '2026-10-15T10:00:00.000000000Z',
    updated_at: '2026-10-15T10:00:01.000000000Z',
    finished_at: null,
    ...over,
  };
}

export function settingsFixture(over: Partial<Settings> = {}): Settings {
  return {
    public_url: '',
    mapping_check_minutes: 10,
    asr_worker_fallback: 'local',
    monthly_budget_usd: 100,
    budget_reviewed: true,
    locked: [],
    ...over,
  };
}

// Settings > Agent as a fresh Bridge has it: claude, no endpoint.
export function agentSettingsFixture(over: Partial<AgentSettings> = {}): AgentSettings {
  return {
    backend: 'claude',
    running_backend: 'claude',
    backends: ['claude', 'codex', 'openai-compatible'],
    openai_compatible: { base_url: '', model: '', models: {} },
    stages: ['fact_pass', 'synthesizing', 'describing'],
    key_set: false,
    key_set_at: '',
    locked: [],
    service: null,
    ...over,
  };
}

// A sidecars.generate job running in the engine's asr stage.
export function generateJobFixture(over: Partial<ServerJob> = {}): ServerJob {
  return jobFixture({
    id: 12,
    kind: 'sidecars.generate',
    params: { source: 'auto', contribute: 'local' },
    progress: {
      step: 'asr',
      message: 'Transcribing (12 of 40)',
      done: 12,
      total: 40,
      stage: 'asr',
      eta_seconds: 5400,
      cost_usd: 3.42,
      source: 'audio',
    },
    ...over,
  });
}

export function describeJobFixture(over: Partial<ServerJob> = {}): ServerJob {
  return jobFixture({
    id: 14,
    kind: 'sidecars.describe',
    params: {},
    progress: {
      step: 'describing',
      message: 'Writing a description',
      total: 1,
      stage: 'describing',
      cost_usd: 0.04,
      source: 'audio',
    },
    ...over,
  });
}

export function engineFixture(over: Partial<Engine> = {}): Engine {
  return {
    started: true,
    agent: {
      backend: 'claude',
      available: true,
      detail: '',
      version: '0.2.0',
      slots: 1,
      heartbeat_at: '2026-10-15T10:00:00Z',
      clis: { claude: { version: '2.1.300', credential: 'oauth_token' } },
      subscription: true,
      staging_dir: '/bridge-data/staging',
    },
    asr: {
      backend: 'whisper-cpp',
      available: true,
      device: 'cpu',
      detail: '',
      worker_fallback: 'local',
      waiting: false,
    },
    monthly_budget_usd: 100,
    month_spent_usd: 12.3,
    book_budget_usd: 75,
    transcript_retention_days: 30,
    ...over,
  };
}

export function workerFixture(over: Partial<Worker> = {}): Worker {
  return {
    id: 1,
    name: 'Mac Studio',
    created_at: '2026-10-16T09:00:00.000000000Z',
    last_seen_at: '2026-10-16T10:00:00.000000000Z',
    version: '0.2.0',
    platform: 'darwin/arm64',
    backend: 'mlx-whisper',
    device: 'metal',
    model: 'mlx-community/whisper-large-v3-turbo',
    segments: 49,
    audio_seconds: 40100,
    decode_seconds: 2005,
    connected: true,
    task: '',
    ...over,
  };
}

export function audibleAccountFixture(over: Partial<AudibleAccount> = {}): AudibleAccount {
  return {
    id: 'acct0001',
    label: 'Chris (US)',
    marketplace: 'us',
    user_id: 3,
    user_name: 'Chris',
    library_id: 1,
    library_name: 'Books',
    policy: 'manual',
    created_at: '2026-11-03T10:00:00Z',
    last_ok_at: '2026-11-03T11:00:00Z',
    last_poll_at: '2026-11-03T11:00:00Z',
    last_titles: 30,
    last_matched: 12,
    refused: false,
    refused_at: '',
    last_error: '',
    other_server: false,
    old_profile: false,
    ...over,
  };
}

export function audibleFixture(over: Partial<AudibleAccounts> = {}): AudibleAccounts {
  return {
    accounts: [],
    marketplaces: ['au', 'uk', 'us'],
    policies: ['all', 'series', 'manual'],
    paired: true,
    libraries: [{ id: 1, name: 'Books' }],
    users: [{ id: 3, name: 'Chris', admin: true }],
    users_error: '',
    audible_module: null,
    ...over,
  };
}
