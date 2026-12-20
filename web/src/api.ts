export interface AuthStatus {
  authenticated: boolean;
  setup_complete: boolean;
  initialized: boolean;
  username?: string;
  csrf_token?: string;
  listen: string;
  version: string;
}

export interface SystemWarning {
  code: string;
  level: string;
  /** A few plain words naming the problem. */
  title: string;
  message: string;
  time: number;
  job?: number;
  /** Stable while the warning lasts; dismissals use it. */
  key: string;
}

export interface QueueItem {
  id: number;
  nzo_id: string;
  category: string;
  name: string;
  state: string;
  sab_status: string;
  added_at: number;
  files: number;
  articles: number;
  bytes: number;
  done_bytes: number;
  remaining_bytes: number;
  percentage: number;
  eta_seconds: number;
  reason?: string;
  hold_until?: number;
  password_until?: number;
  priority: number;
  position: number;
  index: number;
  request?: string;
  reserved: number;
  destination_reserved: number;
  cleanup?: string;
  warning?: string;
  attempt: number;
  /** Effective post-processing mode 0-3 from the job or its category. */
  pp: number;
}

export type PPMode = 0 | 1 | 2 | 3;

export const PP_LABELS: Record<number, string> = {
  0: 'Download only',
  1: 'Download + repair',
  2: 'Repair + unpack (keep archives)',
  3: 'Repair + unpack + delete archives',
};

export interface JobFile {
  index: number;
  name: string;
  bytes: number;
  done_bytes: number;
  status: 'queued' | 'downloading' | 'finished';
  parity: boolean;
}

export interface StageEntry {
  stage: string;
  time: number;
  message: string;
}

export interface JobFilesResponse {
  files: JobFile[];
  stage_log: StageEntry[];
}

export interface QueueResponse {
  paused: boolean;
  pause_until: number;
  paused_pp: boolean;
  speed_bytes_per_sec: number;
  rate_limit_bytes: number;
  rate_limit_percent?: number;
  effective_rate_limit_bytes?: number;
  end_of_queue_action?: 'none' | 'pause_queue' | 'notify';
  active_job: number;
  post_job: number;
  items: QueueItem[] | null;
}

export interface StageEntry {
  stage: string;
  time: number;
  message: string;
}

export interface HistoryItem {
  id: number;
  nzo_id: string;
  category: string;
  name: string;
  state: string;
  sab_status: string;
  added_at: number;
  completed_at: number;
  files: number;
  articles: number;
  bytes: number;
  download_seconds: number;
  postproc_seconds: number;
  storage?: string;
  reason?: string;
  cleanup?: string;
  warning?: string;
  can_retry: boolean;
  can_claim: boolean;
  disposed_bytes: number;
  stage_log?: StageEntry[];
}

export interface HistoryDetail {
  job: HistoryItem;
  attempts: Array<{
    id: number;
    started_at: number;
    ended_at?: number;
    outcome: string;
    download_seconds: number;
    postproc_seconds: number;
    cleanup_reason?: string;
    cleanup_error?: string;
    cleaned_at?: number;
    stage_log?: StageEntry[];
  }> | null;
  disposals: Array<{
    attempt: number;
    path: string;
    bytes: number;
    reason: string;
    at: number;
  }> | null;
}

export interface FilesystemInfo {
  available: number;
  floor: number;
  state_headroom?: number;
  reserved: number;
  allocated: number;
}

export interface DiskItem {
  age_seconds: number;
  job: number;
  attempt: number;
  state: string;
  started_at: number;
  allocated: number;
  reserved?: number;
  reason?: string;
  cleanup?: string;
}

export interface OutputReport {
  category: string;
  path: string;
  work_path?: string;
  device: string;
  available: number;
  floor: number;
  reserved: number;
  allocated: number;
  warning?: string;
  items?: DiskItem[];
  unknown?: string[];
}

export interface DiskReport {
  filesystems?: Record<string, FilesystemInfo>;
  tool_errors?: string[];
  path: string;
  available: number;
  floor: number;
  reserved: number;
  allocated: number;
  unresolved?: number;
  block_size: number;
  state_available: number;
  state_headroom: number;
  state_on_download_device: boolean;
  pending_cleanup?: number;
  items?: DiskItem[];
  unknown?: string[];
  outputs?: OutputReport[];
}

export interface DiskResponse {
  report: DiskReport;
  warnings: SystemWarning[] | null;
  low_space_paused: boolean;
  stalled_queue: boolean;
}

export interface ServerView {
  name: string;
  address: string;
  username: string;
  has_password: boolean;
  connections: number;
  backup: boolean;
  plaintext: boolean;
  retention: number;
  enabled: boolean;
  priority: number;
  quota_bytes: number;
  quota_reset_day: number;
  quota_used: number;
  quota_cycle_start?: string;
  expire_date: string;
  /** Why downloads skip this server right now, if they do. */
  unavailable?: string;
  /** Live while a download runs. */
  active_connections: number;
}

export interface CategoryPolicy {
  video_only: boolean;
  detect_moves: boolean;
  keep_extras: boolean;
  keep_archives: boolean;
  keep_parity: boolean;
  warn_days: number;
  warn_bytes: number;
  expire_days: number;
  password_hold_hours: number;
  priority: number;
  library: string;
  content?: 'any' | 'video' | 'audio';
  pp_mode?: number;
}

export interface CategoryView {
  name: string;
  bound: boolean;
  path?: string;
  stage_path?: string;
  work_path?: string;
  online: boolean;
  error?: string;
  policy: CategoryPolicy;
  /** The post-publish webhook, masked; its URL and secret are never returned. */
  webhook?: { url_masked?: string; has_secret: boolean };
}

export type DuplicateMode = 'off' | 'ignore' | 'pause' | 'fail';

export interface SettingsView {
  listen: string;
  download_root: string;
  state_dir: string;
  floor_bytes: number;
  precheck: boolean;
  rate_limit_bytes: number;
  rate_limit_percent?: number;
  effective_rate_limit_bytes?: number;
  end_of_queue_action?: 'none' | 'pause_queue' | 'notify';
  failure_cap: number;
  failure_window_hours: number;
  nzb_retention_days: number;
  watch_dir: string;
  watch_category: string;
  watch_interval_seconds: number;
  watch_last_scan?: number;
  watch_rejected?: Array<{ name: string; reason: string }> | null;
  allow_private_urls: string[] | null;
  auth_username: string;
  duplicate_mode: DuplicateMode;
  smart_duplicate_mode: DuplicateMode;
  duplicate_window_days: number;
  unwanted_extensions: string[];
  unwanted_mode: 'reject' | 'delete';
  ignore_samples: 'off' | 'delete';
  saved_password_count: number;
  history_retention_days: number;
  history_retention_count: number;
}

export interface StatsResponse {
  providers: {
    day: number;
    week: number;
    month: number;
    total: number;
    missing: number;
    errors: number;
    servers: Record<
      string,
      {
        day: number;
        week: number;
        month: number;
        total: number;
        missing: number;
        errors: number;
        daily: Record<string, number>;
      }
    >;
  };
  uptime_seconds: number;
  speed_bps: number;
}

export interface LogEntry {
  time: number;
  level: string;
  message: string;
}
export type NotificationType =
  | 'discord'
  | 'ntfy'
  | 'pushover'
  | 'gotify'
  | 'telegram'
  | 'webhook'
  | 'email'
  | 'apprise';

export type NotificationEvent =
  | 'startup'
  | 'add'
  | 'complete'
  | 'failed'
  | 'password'
  | 'queue_done'
  | 'warning';

export type NotificationPriority = 'default' | 'low' | 'high';

export interface NotificationTelemetry {
  last_sent_at?: number;
  last_error?: string;
  sent_count: number;
  error_count: number;
}

export interface NotificationView {
  id: string;
  name: string;
  type: NotificationType;
  enabled: boolean;
  url_masked?: string;
  has_url: boolean;
  has_token: boolean;
  user_key?: string;
  has_user_key: boolean;
  smtp_host?: string;
  smtp_port?: number;
  smtp_user?: string;
  has_smtp_pass: boolean;
  email_from?: string;
  email_to?: string;
  events: NotificationEvent[];
  categories: string[];
  priority: NotificationPriority;
  stats: NotificationTelemetry;
}

export interface NotificationsResponse {
  notifications: NotificationView[];
  legacy_notify_url: {
    configured: boolean;
    masked_host?: string;
  };
  supported_events: NotificationEvent[];
  supported_types: NotificationType[];
  dropped_events: number;
}

export interface NotificationTestResult {
  ok: boolean;
  latency_ms: number;
  error?: string;
}

export type ScheduleAction =
  | 'speedlimit'
  | 'pause_all'
  | 'resume_all'
  | 'pause_pp'
  | 'resume_pp'
  | 'enable_server'
  | 'disable_server';

export type ScheduleDay = 'daily' | 'mon' | 'tue' | 'wed' | 'thu' | 'fri' | 'sat' | 'sun';

export interface ScheduleTelemetry {
  last_run_at?: number;
  last_result?: string;
  last_error?: string;
  run_count: number;
}

export interface ScheduleView {
  id: string;
  name: string;
  enabled: boolean;
  days: ScheduleDay[];
  time: string;
  action: ScheduleAction;
  value?: string;
  stats: ScheduleTelemetry;
}

export interface SchedulesResponse {
  schedules: ScheduleView[];
  server_names: string[];
  supported_actions: ScheduleAction[];
  supported_days: ScheduleDay[];
}


export interface ImportPreview {
  servers: ServerView[] | null;
  categories: Array<{
    name: string;
    priority?: number;
    ignored_dir?: string;
  }> | null;
  notifications?: Array<{
    id: string;
    name: string;
    type: string;
    enabled: boolean;
    url_masked?: string;
    smtp_host?: string;
    email_to?: string;
    events: string[];
  }> | null;
  has_api_key: boolean;
  has_nzb_key: boolean;
  precheck?: boolean;
  rate_limit_bytes?: number;
  warnings?: string[];
}

let csrfToken = '';

export function setCSRFToken(token: string) {
  csrfToken = token;
}

export class APIError extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

export async function apiFetch<T>(
  path: string,
  options: RequestInit = {},
): Promise<T> {
  const headers = new Headers(options.headers);
  const method = (options.method || 'GET').toUpperCase();
  if (method !== 'GET' && method !== 'HEAD' && csrfToken) {
    headers.set('X-CSRF-Token', csrfToken);
  }
  if (options.body && !(options.body instanceof FormData) && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json');
  }
  const resp = await fetch(path, {
    ...options,
    credentials: 'same-origin',
    headers,
  });
  const nextCsrf = resp.headers.get('X-New-CSRF-Token');
  if (nextCsrf) {
    csrfToken = nextCsrf;
  }
  const text = await resp.text();
  let data: unknown = null;
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = { error: text };
    }
  }
  if (!resp.ok) {
    const msg =
      typeof data === 'object' && data !== null && 'error' in data
        ? String((data as { error: string }).error)
        : `HTTP ${resp.status}`;
    throw new APIError(resp.status, msg);
  }
  return data as T;
}

/** apiDownload saves a response as a file, with apiFetch's CSRF handling. */
export async function apiDownload(path: string, filename: string, options: RequestInit = {}): Promise<void> {
  const headers = new Headers(options.headers);
  const method = (options.method || 'GET').toUpperCase();
  if (method !== 'GET' && method !== 'HEAD' && csrfToken) {
    headers.set('X-CSRF-Token', csrfToken);
  }
  if (options.body && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json');
  }
  const resp = await fetch(path, { ...options, credentials: 'same-origin', headers });
  const nextCsrf = resp.headers.get('X-New-CSRF-Token');
  if (nextCsrf) {
    csrfToken = nextCsrf;
  }
  if (!resp.ok) {
    let msg = `HTTP ${resp.status}`;
    try {
      const data = await resp.json();
      if (data && typeof data.error === 'string') msg = data.error;
    } catch {
      // Not JSON; keep the status.
    }
    throw new APIError(resp.status, msg);
  }
  const url = URL.createObjectURL(await resp.blob());
  const link = document.createElement('a');
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let idx = 0;
  let val = bytes;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return `${val >= 100 || idx === 0 ? val.toFixed(0) : val.toFixed(1)} ${units[idx]}`;
}

export function formatSpeed(bps: number): string {
  if (!Number.isFinite(bps) || bps <= 0) return '0 B/s';
  return `${formatBytes(bps)}/s`;
}

export function formatDuration(secs: number): string {
  if (!secs || secs <= 0) return '0s';
  const d = Math.floor(secs / 86400);
  const h = Math.floor((secs % 86400) / 3600);
  const m = Math.floor((secs % 3600) / 60);
  const s = Math.floor(secs % 60);
  if (d > 0) return `${d}d ${h}h`;
  if (h > 0) return `${h}h ${m}m`;
  if (m > 0) return `${m}m ${s}s`;
  return `${s}s`;
}

export function formatTimestamp(unixSec?: number): string {
  if (!unixSec) return '—';
  return new Date(unixSec * 1000).toLocaleString();
}

export type RSSFilterMode = 'accept' | 'reject' | 'require';

export interface RSSFilter {
  mode: RSSFilterMode;
  pattern: string;
  min_bytes: number;
  max_bytes: number;
}

export interface RSSFeedView {
  id: string;
  name: string;
  /** Scheme and host only; the full URL usually carries an API key. */
  url_masked: string;
  has_url: boolean;
  enabled: boolean;
  interval_minutes: number;
  category: string;
  /** null follows the category's priority. */
  priority: number | null;
  filters: RSSFilter[];
  stats: { last_read_at?: number; last_error?: string; items: number; queued: number };
}

export interface RSSResponse {
  feeds: RSSFeedView[];
  min_interval: number;
}

export interface RSSItem {
  key: string;
  title: string;
  size?: number;
  published?: number;
  matched: boolean;
  reason: string;
  seen: boolean;
  job?: number;
}

export interface RSSItemsResponse {
  items: RSSItem[];
  queued: number;
  error?: string;
}
