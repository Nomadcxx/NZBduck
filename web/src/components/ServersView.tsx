import React, { useEffect, useRef, useState } from 'react';
import { apiFetch, formatBytes, ServerView, StatsResponse } from '../api';
import {
  IconAlert,
  IconLock,
  IconPlus,
  IconServer,
  IconShield,
  IconSliders,
  IconTrash,
  IconZap,
} from '../icons';
import { ConfirmDialog, ErrorSummary, FormFieldError, Modal } from './Modal';

interface Props {
  onNotify: (msg: string, isError?: boolean) => void;
}

interface EditServer extends ServerView {
  password: string;
  keep_password: boolean;
}

const GiB = 1024 * 1024 * 1024;

const emptyServer = (): EditServer => ({
  name: '',
  address: 'news.example.org:563',
  username: '',
  password: '',
  keep_password: false,
  has_password: false,
  connections: 8,
  backup: false,
  plaintext: false,
  retention: 0,
  enabled: true,
  priority: 0,
  quota_bytes: 0,
  quota_reset_day: 0,
  quota_used: 0,
  expire_date: '',
  active_connections: 0,
});

function validateServer(draft: EditServer): { fieldErrors: Record<string, string>; list: FormFieldError[] } {
  const fieldErrors: Record<string, string> = {};
  const list: FormFieldError[] = [];
  const add = (fieldId: string, message: string) => {
    fieldErrors[fieldId] = message;
    list.push({ fieldId, message });
  };

  const addr = draft.address.trim();
  const lastColon = addr.lastIndexOf(':');
  const host = lastColon > 0 ? addr.slice(0, lastColon).trim() : '';
  const portStr = lastColon > 0 ? addr.slice(lastColon + 1).trim() : '';
  const port = Number(portStr);
  if (!addr || !host || !Number.isInteger(port) || port < 1 || port > 65535) {
    add('srv-addr', 'Enter a valid host:port address (for example, news.example.org:563).');
  }
  if (!Number.isInteger(draft.connections) || draft.connections < 1 || draft.connections > 500) {
    add('srv-conn', 'Connections must be a whole number between 1 and 500.');
  }
  if (!Number.isInteger(draft.retention) || draft.retention < 0 || draft.retention > 100000) {
    add('srv-ret', 'Retention must be between 0 and 100000 days.');
  }
  if (!Number.isInteger(draft.priority) || draft.priority < 0 || draft.priority > 99) {
    add('srv-prio', 'Priority must be a whole number from 0 (main) to 99.');
  }
  if (!(draft.quota_bytes >= 0)) {
    add('srv-quota', 'Quota must be 0 (none) or a positive size.');
  }
  if (!Number.isInteger(draft.quota_reset_day) || draft.quota_reset_day < 0 || draft.quota_reset_day > 31) {
    add('srv-reset', 'Reset day must be 0 (never) or a day of the month from 1 to 31.');
  }
  if (draft.expire_date && !/^\d{4}-\d{2}-\d{2}$/.test(draft.expire_date)) {
    add('srv-expire', 'Expiry date must look like 2027-01-31.');
  }
  const hasCreds = draft.username.trim() !== '' || draft.password !== '' || draft.keep_password;
  if (draft.plaintext && hasCreds) {
    add('srv-tls', 'TLS is required when Usenet credentials are set. Enable TLS or clear username and password.');
  }
  return { fieldErrors, list };
}

type Probe = { ok: boolean; latency_ms: number; error?: string };

export function TestAll({ servers, source, content }: {
  servers: ServerView[];
  source?: string;
  content?: string;
}) {
  const [results, setResults] = useState<Probe[]>([]);
  const [running, setRunning] = useState(false);
  const controller = useRef<AbortController | null>(null);

  useEffect(() => {
    setResults([]);
    setRunning(false);
    return () => controller.current?.abort();
  }, [servers]);

  const run = async () => {
    const abort = new AbortController();
    controller.current = abort;
    setResults([]);
    setRunning(true);
    for (const [index, s] of servers.entries()) {
      let result: Probe;
      try {
        result = await apiFetch<Probe>(source ? `/api/v1/import/${source}/test` : '/api/v1/servers/test', {
          method: 'POST',
          signal: abort.signal,
          body: JSON.stringify(
            source
              ? { content, server: index }
              : {
                  address: s.address,
                  username: s.username,
                  keep_password: s.has_password,
                  plaintext: s.plaintext,
                },
          ),
        });
      } catch (err) {
        result = { ok: false, latency_ms: 0, error: err instanceof Error ? err.message : 'Test failed' };
      }
      if (abort.signal.aborted) return;
      setResults((previous) => [...previous, result]);
    }
    setRunning(false);
  };

  return (
    <div className="probe-panel">
      <div className="btn-row">
        <button
          type="button"
          className="btn"
          onClick={
            running
              ? () => {
                  controller.current?.abort();
                  setRunning(false);
                }
              : run
          }
        >
          <IconZap size={14} />
          <span>{running ? 'Stop tests' : 'Test all'}</span>
        </button>
        <span className="field-help">
          Probes each provider connection{servers.some((s) => !s.enabled) ? ', including disabled servers' : ''}. No settings change.
        </span>
      </div>

      <div role="status" style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
        {results.map((result, i) =>
          servers[i] ? (
            <div key={i} className="probe-result-row">
              <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0, flexWrap: 'wrap' }}>
                <strong>{servers[i].name || servers[i].address}</strong>
                <span className="field-help mono">{servers[i].address}</span>
              </div>
              <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                <span
                  className={result.ok ? 'badge badge-green badge-wrap' : 'badge badge-amber badge-wrap'}
                >
                  {result.ok ? 'Connected' : result.error || 'Failed'}
                </span>
                <span className="field-help mono tabular">{result.latency_ms} ms</span>
              </div>
            </div>
          ) : null,
        )}
        {running && servers[results.length] && (
          <div className="probe-result-row">
            <span className="field-help mono">Testing {servers[results.length].address}…</span>
          </div>
        )}
      </div>
    </div>
  );
}

export const ServersView: React.FC<Props> = ({ onNotify }) => {
  const [servers, setServers] = useState<EditServer[]>([]);
  const [stats, setStats] = useState<StatsResponse | null>(null);
  const [editingIdx, setEditingIdx] = useState<number | null>(null);
  const [draft, setDraft] = useState<EditServer>(emptyServer());
  const [showPw, setShowPw] = useState(false);
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [errorList, setErrorList] = useState<FormFieldError[]>([]);
  const [testResult, setTestResult] = useState<Probe | null>(null);
  const [testing, setTesting] = useState(false);
  const [saving, setSaving] = useState(false);
  const [removeIdx, setRemoveIdx] = useState<number | null>(null);
  const errorSummaryRef = useRef<HTMLDivElement | null>(null);

  const load = async () => {
    try {
      const [sr, st] = await Promise.all([
        apiFetch<{ servers: ServerView[] }>('/api/v1/servers'),
        apiFetch<StatsResponse>('/api/v1/stats'),
      ]);
      setServers(
        (sr.servers || []).map((s) => ({
          ...s,
          password: '',
          keep_password: s.has_password,
        })),
      );
      setStats(st);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed to load servers', true);
    }
  };

  useEffect(() => {
    load();
  }, []);

  const openEditor = (idx: number, initial: EditServer) => {
    setDraft(initial);
    setShowPw(false);
    setFieldErrors({});
    setErrorList([]);
    setTestResult(null);
    setEditingIdx(idx);
  };

  const saveAll = async (next: EditServer[], closeModal = true) => {
    setSaving(true);
    try {
      await apiFetch('/api/v1/servers', {
        method: 'PUT',
        body: JSON.stringify({
          servers: next.map((s) => ({
            name: s.name.trim(),
            address: s.address.trim(),
            username: s.username.trim(),
            password: s.password,
            keep_password: s.keep_password && s.password === '',
            connections: Number(s.connections) || 4,
            backup: s.priority > 0,
            plaintext: s.plaintext,
            retention: Number(s.retention) || 0,
            enabled: s.enabled,
            priority: s.priority,
            quota_bytes: Math.round(s.quota_bytes),
            quota_reset_day: s.quota_reset_day,
            expire_date: s.expire_date,
          })),
        }),
      });
      onNotify('Usenet servers saved and reloaded');
      if (closeModal) setEditingIdx(null);
      setRemoveIdx(null);
      await load();
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to save servers';
      if (closeModal && editingIdx !== null) {
        setErrorList([{ fieldId: '', message: msg }]);
        requestAnimationFrame(() => errorSummaryRef.current?.focus());
      }
      onNotify(msg, true);
    } finally {
      setSaving(false);
    }
  };

  const submitForm = (e: React.FormEvent) => {
    e.preventDefault();
    if (editingIdx === null) return;
    const { fieldErrors: errs, list } = validateServer(draft);
    setFieldErrors(errs);
    setErrorList(list);
    if (list.length > 0) {
      requestAnimationFrame(() => errorSummaryRef.current?.focus());
      return;
    }
    const next = [...servers];
    if (editingIdx === -1) next.push(draft);
    else next[editingIdx] = draft;
    saveAll(next);
  };

  const runTest = async (s: EditServer) => {
    const { fieldErrors: errs, list } = validateServer(s);
    if (errs['srv-addr'] || errs['srv-tls']) {
      setFieldErrors(errs);
      setErrorList(list);
      requestAnimationFrame(() => errorSummaryRef.current?.focus());
      return;
    }
    setTesting(true);
    setTestResult(null);
    try {
      const res = await apiFetch<Probe>('/api/v1/servers/test', {
        method: 'POST',
        body: JSON.stringify({
          name: s.name.trim(),
          address: s.address.trim(),
          username: s.username.trim(),
          password: s.password,
          keep_password: s.keep_password && s.password === '',
          plaintext: s.plaintext,
        }),
      });
      setTestResult(res);
    } catch (err) {
      setTestResult({ ok: false, latency_ms: 0, error: err instanceof Error ? err.message : 'Test failed' });
    } finally {
      setTesting(false);
    }
  };

  const serverToRemove = removeIdx !== null ? servers[removeIdx] : null;
  const maxConn = Math.max(50, ...servers.map((s) => s.connections || 0));
  // The lowest enabled priority forms the main tier, as in the downloader.
  const mainPriority = Math.min(...servers.filter((x) => x.enabled).map((x) => x.priority), 99);
  const totalConn = servers.filter((s) => s.enabled).reduce((acc, s) => acc + (s.connections || 0), 0);

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 20 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Usenet Servers</h1>
          <p className="page-desc">
            Primary and backup NNTP providers with TLS transport, connection pools, and live probes.
          </p>
        </div>
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => openEditor(-1, emptyServer())}
        >
          <IconPlus size={15} /> Add Server
        </button>
      </div>

      {stats && (
        <div className="grid-4">
          <div className="stat-card-surface">
            <div className="stat-label">Active Pool</div>
            <div className="stat-value tabular">{totalConn} conn</div>
            <div className="field-help tabular">
              {servers.filter((s) => s.enabled).length} of {servers.length} enabled
            </div>
          </div>
          <div className="stat-card-surface">
            <div className="stat-label">Today / 7 Days</div>
            <div className="stat-value tabular" style={{ fontSize: 19 }}>
              {formatBytes(stats.providers.day)} / {formatBytes(stats.providers.week)}
            </div>
            <div className="field-help">Downloaded volume</div>
          </div>
          <div className="stat-card-surface">
            <div className="stat-label">30 Days / Total</div>
            <div className="stat-value tabular" style={{ fontSize: 19 }}>
              {formatBytes(stats.providers.month)} / {formatBytes(stats.providers.total)}
            </div>
            <div className="field-help">Cumulative traffic</div>
          </div>
          <div className="stat-card-surface">
            <div className="stat-label">Missing / Errors</div>
            <div className="stat-value tabular" style={{ fontSize: 19 }}>
              {stats.providers.missing} / {stats.providers.errors}
            </div>
            <div className="field-help">Article telemetry</div>
          </div>
        </div>
      )}

      {servers.length > 0 && <TestAll servers={servers} />}

      {servers.length === 0 ? (
        <div className="card empty-state">
          <IconServer size={32} />
          <div>No Usenet servers configured yet. Add a primary NNTP provider or import from SABnzbd or NZBGet.</div>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => openEditor(-1, emptyServer())}
          >
            <IconPlus size={15} /> Add First Server
          </button>
        </div>
      ) : (
        <div className="grid-2">
          {servers.map((s, idx) => {
            const label = s.name || `server-${idx + 1}`;
            const st = stats?.providers.servers?.[s.name];
            const poolPct = Math.min(100, Math.max(6, Math.round((s.connections / maxConn) * 100)));

            return (
              <article
                key={`${s.address}-${idx}`}
                className="card"
                style={{ display: 'flex', flexDirection: 'column', gap: 14, opacity: s.enabled ? 1 : 0.7 }}
              >
                <div className="card-header" style={{ marginBottom: 0 }}>
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 4, minWidth: 0 }}>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                      <span className={`live-dot ${s.enabled ? '' : 'paused'}`} aria-hidden="true" />
                      <h2 className="card-title">{label}</h2>
                      <span className={`badge ${s.priority === mainPriority ? 'badge-sky' : 'badge-amber'} tabular`}>
                        {s.priority === mainPriority ? 'Main' : `Backup · priority ${s.priority}`}
                      </span>
                      <span className={s.plaintext ? 'badge badge-amber' : 'badge badge-green'}>
                        {s.plaintext ? (
                          <><IconAlert size={12} /> Plaintext</>
                        ) : (
                          <><IconLock size={12} /> TLS</>
                        )}
                      </span>
                      {!s.enabled && <span className="badge badge-muted">Disabled</span>}
                    </div>
                    <div className="field-help mono">{s.address}</div>
                    {s.unavailable && (
                      <div className="field-error" role="status">Skipped by downloads: {s.unavailable}</div>
                    )}
                  </div>

                  <div style={{ display: 'flex', gap: 4 }}>
                    <button
                      type="button"
                      className="btn btn-sm"
                      aria-label={`Edit server ${label}`}
                      onClick={() => openEditor(idx, { ...s })}
                    >
                      <IconSliders size={13} /> Edit
                    </button>
                    <button
                      type="button"
                      className="btn btn-icon danger"
                      aria-label={`Remove server ${label}`}
                      title="Remove"
                      onClick={() => setRemoveIdx(idx)}
                    >
                      <IconTrash size={15} />
                    </button>
                  </div>
                </div>

                {/* M3 Rounded Connection Pool Bar */}
                <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                  <div style={{ display: 'flex', justifyContent: 'space-between', fontSize: 12 }}>
                    <span style={{ color: 'var(--text-secondary)', fontWeight: 600 }}>Connection pool</span>
                    <span className="mono tabular" style={{ fontWeight: 700 }}>
                      {s.active_connections > 0 ? `${s.active_connections} / ${s.connections} active` : `${s.connections} connections`}
                    </span>
                  </div>
                  <div className="m3-progress" aria-hidden="true">
                    <div
                      className={`m3-prog-fill ${s.priority !== mainPriority ? 'state-held' : 'state-downloading'}`}
                      style={{ width: `${poolPct}%` }}
                    />
                    {poolPct < 100 && <div className="m3-prog-track" />}
                  </div>
                </div>

                {s.quota_bytes > 0 && (
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <div style={{ display: 'flex', justifyContent: 'space-between', fontSize: 12 }}>
                      <span style={{ color: 'var(--text-secondary)', fontWeight: 600 }}>
                        Quota{s.quota_reset_day > 0 ? ` · resets on day ${s.quota_reset_day}` : ' · never resets'}
                      </span>
                      <span className="mono tabular" style={{ fontWeight: 700 }}>
                        {formatBytes(s.quota_used)} / {formatBytes(s.quota_bytes)}
                      </span>
                    </div>
                    <div
                      className="m3-progress"
                      role="progressbar"
                      aria-label={`${label} quota used`}
                      aria-valuemin={0}
                      aria-valuemax={100}
                      aria-valuenow={Math.min(100, Math.round((s.quota_used / s.quota_bytes) * 100))}
                    >
                      <div
                        className={`m3-prog-fill ${s.quota_used >= s.quota_bytes * 0.9 ? 'state-held' : 'state-downloading'}`}
                        style={{ width: `${Math.min(100, (s.quota_used / s.quota_bytes) * 100)}%` }}
                      />
                    </div>
                  </div>
                )}

                <div
                  style={{
                    display: 'flex',
                    alignItems: 'center',
                    justifyContent: 'space-between',
                    gap: 10,
                    flexWrap: 'wrap',
                    paddingTop: 10,
                    borderTop: '1px solid var(--md-outline-var)',
                    fontSize: 12,
                  }}
                >
                  <div className="tabular mono" style={{ color: 'var(--text-secondary)' }}>
                    {st ? `${formatBytes(st.day)} today · ${formatBytes(st.total)} total` : '0 B transferred'}
                  </div>
                  <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                    {st && (st.missing > 0 || st.errors > 0) && (
                      <span className="badge badge-amber tabular">
                        {st.missing} miss · {st.errors} err
                      </span>
                    )}
                    {s.retention > 0 && (
                      <span className="badge badge-muted tabular">{s.retention}d retention</span>
                    )}
                    {s.expire_date && <span className="badge badge-muted tabular">Expires {s.expire_date}</span>}
                  </div>
                </div>
              </article>
            );
          })}
        </div>
      )}

      <Modal
        open={editingIdx !== null}
        title={editingIdx === -1 ? 'Add Usenet Server' : 'Edit Usenet Server'}
        description="Server changes save to config.toml and reload live without restarting NZBduck."
        onClose={() => setEditingIdx(null)}
        maxWidth={640}
      >
        <form onSubmit={submitForm} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <ErrorSummary errors={errorList} summaryRef={errorSummaryRef} />

          <div className="grid-2">
            <div className="field">
              <label htmlFor="srv-name">Display name</label>
              <input
                id="srv-name"
                type="text"
                placeholder="Primary Provider"
                value={draft.name}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              />
            </div>
            <div className="field">
              <label htmlFor="srv-addr">Host:Port *</label>
              <input
                id="srv-addr"
                type="text"
                required
                className="mono"
                placeholder="news.example.org:563"
                value={draft.address}
                aria-invalid={Boolean(fieldErrors['srv-addr']) || undefined}
                aria-describedby={fieldErrors['srv-addr'] ? 'srv-addr-err' : 'srv-addr-help'}
                onChange={(e) => setDraft({ ...draft, address: e.target.value })}
              />
              {fieldErrors['srv-addr'] ? (
                <p id="srv-addr-err" className="field-error">{fieldErrors['srv-addr']}</p>
              ) : (
                <span id="srv-addr-help" className="field-help">Standard NNTP TLS port is 563 (or 443).</span>
              )}
            </div>
          </div>

          <div className="grid-2">
            <div className="field">
              <label htmlFor="srv-user">Username</label>
              <input
                id="srv-user"
                type="text"
                autoComplete="username"
                value={draft.username}
                onChange={(e) => setDraft({ ...draft, username: e.target.value })}
              />
            </div>
            <div className="field">
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                <label htmlFor="srv-pass">Password</label>
                {draft.has_password && draft.password === '' && draft.keep_password && (
                  <span className="badge badge-green">Saved password retained</span>
                )}
              </div>
              <div className="input-group">
                <input
                  id="srv-pass"
                  type={showPw ? 'text' : 'password'}
                  autoComplete="new-password"
                  placeholder={draft.has_password && draft.keep_password ? 'Leave blank to keep saved' : 'Provider password'}
                  value={draft.password}
                  aria-describedby="srv-pass-help"
                  onChange={(e) =>
                    setDraft({
                      ...draft,
                      password: e.target.value,
                      keep_password: e.target.value === '' && draft.has_password,
                    })
                  }
                />
                <button
                  type="button"
                  className="btn btn-sm"
                  aria-pressed={showPw}
                  onClick={() => setShowPw((v) => !v)}
                >
                  {showPw ? 'Hide' : 'Show'}
                </button>
              </div>
              <span id="srv-pass-help" className="field-help">
                {draft.has_password
                  ? 'Leave empty to keep the stored password, or type a new password to replace it.'
                  : 'Stored with mode 0600 permissions in config.toml and scrubbed from logs.'}
              </span>
            </div>
          </div>

          <div className="grid-2">
            <div className="field">
              <label htmlFor="srv-conn">Connections (1–500)</label>
              <input
                id="srv-conn"
                type="number"
                min={1}
                max={500}
                value={draft.connections}
                aria-invalid={Boolean(fieldErrors['srv-conn']) || undefined}
                aria-describedby={fieldErrors['srv-conn'] ? 'srv-conn-err' : undefined}
                onChange={(e) => setDraft({ ...draft, connections: parseInt(e.target.value, 10) || 0 })}
              />
              {fieldErrors['srv-conn'] && (
                <p id="srv-conn-err" className="field-error">{fieldErrors['srv-conn']}</p>
              )}
            </div>
            <div className="field">
              <label htmlFor="srv-ret">Retention (days, 0 = unknown)</label>
              <input
                id="srv-ret"
                type="number"
                min={0}
                max={100000}
                value={draft.retention}
                aria-invalid={Boolean(fieldErrors['srv-ret']) || undefined}
                aria-describedby={fieldErrors['srv-ret'] ? 'srv-ret-err' : undefined}
                onChange={(e) => setDraft({ ...draft, retention: parseInt(e.target.value, 10) || 0 })}
              />
              {fieldErrors['srv-ret'] && (
                <p id="srv-ret-err" className="field-error">{fieldErrors['srv-ret']}</p>
              )}
            </div>
            <div className="field">
              <label htmlFor="srv-prio">Priority (0 = main, higher = backup)</label>
              <input
                id="srv-prio"
                type="number"
                min={0}
                max={99}
                value={draft.priority}
                aria-invalid={Boolean(fieldErrors['srv-prio']) || undefined}
                aria-describedby={fieldErrors['srv-prio'] ? 'srv-prio-err' : 'srv-prio-help'}
                onChange={(e) => setDraft({ ...draft, priority: parseInt(e.target.value, 10) || 0 })}
              />
              <span id="srv-prio-help" className="field-help">
                The lowest number is the main server. Others are tried in order when it is missing an article.
              </span>
              {fieldErrors['srv-prio'] && (
                <p id="srv-prio-err" className="field-error">{fieldErrors['srv-prio']}</p>
              )}
            </div>
            <div className="field">
              <label htmlFor="srv-expire">Account expiry date (optional)</label>
              <input
                id="srv-expire"
                type="date"
                value={draft.expire_date}
                aria-invalid={Boolean(fieldErrors['srv-expire']) || undefined}
                aria-describedby={fieldErrors['srv-expire'] ? 'srv-expire-err' : undefined}
                onChange={(e) => setDraft({ ...draft, expire_date: e.target.value })}
              />
              {fieldErrors['srv-expire'] && (
                <p id="srv-expire-err" className="field-error">{fieldErrors['srv-expire']}</p>
              )}
            </div>
            <div className="field">
              <label htmlFor="srv-quota">Data quota (GiB, 0 = none)</label>
              <input
                id="srv-quota"
                type="number"
                min={0}
                step="any"
                value={draft.quota_bytes > 0 ? Number((draft.quota_bytes / GiB).toFixed(2)) : 0}
                aria-invalid={Boolean(fieldErrors['srv-quota']) || undefined}
                aria-describedby={fieldErrors['srv-quota'] ? 'srv-quota-err' : undefined}
                onChange={(e) => setDraft({ ...draft, quota_bytes: Math.max(0, parseFloat(e.target.value) || 0) * GiB })}
              />
              {fieldErrors['srv-quota'] && (
                <p id="srv-quota-err" className="field-error">{fieldErrors['srv-quota']}</p>
              )}
            </div>
            <div className="field">
              <label htmlFor="srv-reset">Quota reset day (1-31, 0 = never)</label>
              <input
                id="srv-reset"
                type="number"
                min={0}
                max={31}
                value={draft.quota_reset_day}
                aria-invalid={Boolean(fieldErrors['srv-reset']) || undefined}
                aria-describedby={fieldErrors['srv-reset'] ? 'srv-reset-err' : undefined}
                onChange={(e) => setDraft({ ...draft, quota_reset_day: parseInt(e.target.value, 10) || 0 })}
              />
              {fieldErrors['srv-reset'] && (
                <p id="srv-reset-err" className="field-error">{fieldErrors['srv-reset']}</p>
              )}
            </div>
          </div>

          <fieldset className="field-group">
            <legend>Server Options</legend>
            <div className="btn-row">
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={draft.enabled}
                  onChange={(e) => setDraft({ ...draft, enabled: e.target.checked })}
                />
                <span>Enabled</span>
              </label>
              <label className="checkbox-row">
                <input
                  id="srv-tls"
                  type="checkbox"
                  checked={!draft.plaintext}
                  aria-invalid={Boolean(fieldErrors['srv-tls']) || undefined}
                  aria-describedby={fieldErrors['srv-tls'] ? 'srv-tls-err' : undefined}
                  onChange={(e) => setDraft({ ...draft, plaintext: !e.target.checked })}
                />
                <span>Use TLS (required for credentials)</span>
              </label>
            </div>
            {fieldErrors['srv-tls'] && (
              <p id="srv-tls-err" className="field-error">{fieldErrors['srv-tls']}</p>
            )}
          </fieldset>

          <div aria-live="polite">
            {testResult && (
              <div className={`alert ${testResult.ok ? 'alert-ok' : 'alert-error'}`} role={testResult.ok ? 'status' : 'alert'}>
                {testResult.ok ? (
                  <>
                    <IconShield />
                    <span>Connection verified ({testResult.latency_ms} ms)</span>
                  </>
                ) : (
                  <>
                    <IconAlert />
                    <span>Test failed: {testResult.error}</span>
                  </>
                )}
              </div>
            )}
          </div>

          <div className="btn-row" style={{ justifyContent: 'space-between', paddingTop: 4 }}>
            <button type="button" className="btn" disabled={testing || saving} onClick={() => runTest(draft)}>
              <IconZap size={14} /> {testing ? 'Testing...' : 'Test Connection'}
            </button>
            <div className="btn-row">
              <button type="button" className="btn" disabled={saving} onClick={() => setEditingIdx(null)}>
                Cancel
              </button>
              <button type="submit" className="btn btn-primary" disabled={saving}>
                {saving ? 'Saving...' : 'Save Server'}
              </button>
            </div>
          </div>
        </form>
      </Modal>

      <ConfirmDialog
        open={removeIdx !== null && serverToRemove !== null}
        title="Remove Usenet Server?"
        description={
          serverToRemove
            ? `Remove "${serverToRemove.name || serverToRemove.address}" (${serverToRemove.address})? Active downloads will reload and use any remaining enabled servers.`
            : ''
        }
        confirmLabel="Remove Server"
        danger
        busy={saving}
        onCancel={() => setRemoveIdx(null)}
        onConfirm={() => {
          if (removeIdx === null) return;
          saveAll(servers.filter((_, i) => i !== removeIdx), false);
        }}
      />
    </div>
  );
};
