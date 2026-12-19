import React, { useEffect, useRef, useState } from 'react';
import { apiFetch, formatBytes, ServerView, StatsResponse } from '../api';
import { IconAlert, IconCheck, IconLock, IconPlus, IconTrash } from '../icons';
import { ConfirmDialog, ErrorSummary, FormFieldError, Modal } from './Modal';

interface Props {
  onNotify: (msg: string, isError?: boolean) => void;
}

interface EditServer {
  name: string;
  address: string;
  username: string;
  password: string;
  keep_password: boolean;
  has_password: boolean;
  connections: number;
  backup: boolean;
  plaintext: boolean;
  retention: number;
  enabled: boolean;
}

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
          body: JSON.stringify(source ? { content, server: index } : {
            address: s.address, username: s.username, keep_password: s.has_password, plaintext: s.plaintext,
          }),
        });
      } catch (err) {
        result = { ok: false, latency_ms: 0, error: err instanceof Error ? err.message : 'Test failed' };
      }
      if (abort.signal.aborted) return;
      setResults(previous => [...previous, result]);
    }
    setRunning(false);
  };

  return (
    <div>
      <div className="btn-row">
        <button type="button" className="btn" onClick={running ? () => {
          controller.current?.abort();
          setRunning(false);
        } : run}>
          {running ? 'Stop tests' : 'Test all'}
        </button>
        <span className="field-help">Checks each connection{servers.some(s => !s.enabled) ? ', including disabled servers' : ''}. No settings change.</span>
      </div>
      <div role="status">
        {results.map((result, i) => servers[i] && (
          <div key={i}>
            <strong>{servers[i].name || servers[i].address}</strong>{' '}
            <span className={result.ok ? 'badge badge-green' : 'badge badge-amber'} style={{ whiteSpace: 'normal', overflowWrap: 'anywhere', borderRadius: 8 }}>
              {result.ok ? 'Connected' : result.error || 'Failed'}
            </span> {result.latency_ms} ms
          </div>
        ))}
        {running && servers[results.length] && <span>Testing {servers[results.length].address}…</span>}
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
            backup: s.backup,
            plaintext: s.plaintext,
            retention: Number(s.retention) || 0,
            enabled: s.enabled,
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

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Usenet Servers</h1>
          <p className="page-desc">
            Configure main and backup NNTP providers with TLS, connection limits, retention, and live connection tests.
          </p>
        </div>
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => openEditor(-1, emptyServer())}
        >
          <IconPlus /> Add Server
        </button>
      </div>

      {servers.length > 0 && <TestAll servers={servers} />}

      {stats && (
        <div className="grid-3">
          <div className="stat-card">
            <div className="stat-label">Today / 7 Days</div>
            <div className="stat-value tabular">
              {formatBytes(stats.providers.day)} / {formatBytes(stats.providers.week)}
            </div>
          </div>
          <div className="stat-card">
            <div className="stat-label">30 Days / Total</div>
            <div className="stat-value tabular">
              {formatBytes(stats.providers.month)} / {formatBytes(stats.providers.total)}
            </div>
          </div>
          <div className="stat-card">
            <div className="stat-label">Missing Articles / Errors</div>
            <div className="stat-value tabular">
              {stats.providers.missing} / {stats.providers.errors}
            </div>
          </div>
        </div>
      )}

      <div className="card">
        {servers.length === 0 ? (
          <div className="empty-state">
            <div>No Usenet servers configured yet. Add a primary NNTP provider or import from SABnzbd or NZBGet.</div>
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => openEditor(-1, emptyServer())}
            >
              <IconPlus /> Add First Server
            </button>
          </div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th scope="col">Name</th>
                  <th scope="col">Address</th>
                  <th scope="col">Role</th>
                  <th scope="col">Connections</th>
                  <th scope="col">Transport</th>
                  <th scope="col">Transferred</th>
                  <th scope="col">Actions</th>
                </tr>
              </thead>
              <tbody>
                {servers.map((s, idx) => {
                  const label = s.name || `server-${idx + 1}`;
                  const st = stats?.providers.servers?.[s.name];
                  return (
                    <tr key={`${s.address}-${idx}`}>
                      <td>
                        <strong>{label}</strong>
                        {!s.enabled && <span className="badge badge-muted" style={{ marginLeft: 6 }}>Disabled</span>}
                      </td>
                      <td className="mono">{s.address}</td>
                      <td>
                        <span className={s.backup ? 'badge badge-amber' : 'badge badge-sky'}>
                          {s.backup ? 'Backup' : 'Main'}
                        </span>
                      </td>
                      <td className="tabular">{s.connections}</td>
                      <td>
                        <span className={s.plaintext ? 'badge badge-amber' : 'badge badge-green'}>
                          {s.plaintext ? (
                            <><IconAlert size={13} /> Plaintext</>
                          ) : (
                            <><IconLock size={13} /> TLS</>
                          )}
                        </span>
                      </td>
                      <td className="tabular">
                        {st ? `${formatBytes(st.day)} today · ${formatBytes(st.total)} total` : '0 B'}
                      </td>
                      <td>
                        <div className="btn-row">
                          <button
                            type="button"
                            className="btn btn-sm"
                            aria-label={`Edit server ${label}`}
                            onClick={() => openEditor(idx, { ...s })}
                          >
                            Edit
                          </button>
                          <button
                            type="button"
                            className="btn btn-sm btn-danger"
                            aria-label={`Remove server ${label}`}
                            onClick={() => setRemoveIdx(idx)}
                          >
                            <IconTrash /> Remove
                          </button>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </div>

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
                  : 'Stored encrypted-at-rest permissions (0600) in config.toml and scrubbed from logs.'}
              </span>
            </div>
          </div>

          <div className="grid-2">
            <div className="field">
              <label htmlFor="srv-conn">Connections (1–100)</label>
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
                  type="checkbox"
                  checked={draft.backup}
                  onChange={(e) => setDraft({ ...draft, backup: e.target.checked })}
                />
                <span>Backup / Fill server</span>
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
                    <IconCheck />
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

          <div className="btn-row" style={{ justifyContent: 'space-between' }}>
            <button type="button" className="btn" disabled={testing || saving} onClick={() => runTest(draft)}>
              {testing ? 'Testing...' : 'Test Connection'}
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
