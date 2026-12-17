import React, { useRef, useState } from 'react';
import {
  apiFetch,
  CategoryView,
  formatBytes,
  formatDuration,
  formatSpeed,
  formatTimestamp,
  QueueItem,
  QueueResponse,
} from '../api';
import {
  IconAlert,
  IconArrowDown,
  IconArrowUp,
  IconLock,
  IconPause,
  IconPlay,
  IconPlus,
  IconTrash,
} from '../icons';
import { ConfirmDialog, ErrorSummary, FormFieldError, Modal } from './Modal';

interface Props {
  queue: QueueResponse | null;
  categories: CategoryView[];
  onRefresh: () => void;
  onNotify: (msg: string, isError?: boolean) => void;
}

function stateBadge(state: string) {
  switch (state) {
    case 'downloading':
    case 'checking':
      return 'badge badge-sky';
    case 'verifying':
    case 'repairing':
    case 'extracting':
    case 'publishing':
      return 'badge badge-violet';
    case 'held':
    case 'discarding':
      return 'badge badge-amber';
    default:
      return 'badge badge-muted';
  }
}

export const QueueView: React.FC<Props> = ({ queue, categories, onRefresh, onNotify }) => {
  const [showAdd, setShowAdd] = useState(false);
  const [addMode, setAddMode] = useState<'file' | 'url'>('file');
  const [nzbFile, setNzbFile] = useState<File | null>(null);
  const [nzbUrl, setNzbUrl] = useState('');
  const [addCat, setAddCat] = useState('default');
  const [addPrio, setAddPrio] = useState('0');
  const [addPw, setAddPw] = useState('');
  const [addErrors, setAddErrors] = useState<FormFieldError[]>([]);
  const [busy, setBusy] = useState(false);

  // Inline password supply state keyed by job ID (plus show/hide toggle)
  const [inlinePw, setInlinePw] = useState<Record<number, string>>({});
  const [showInlinePw, setShowInlinePw] = useState<Record<number, boolean>>({});
  const [discardTarget, setDiscardTarget] = useState<QueueItem | null>(null);
  const [discardBusy, setDiscardBusy] = useState(false);
  const addSummaryRef = useRef<HTMLDivElement>(null);

  const items = queue?.items || [];
  const boundCatSet = new Set(categories.filter((c) => c.bound).map((c) => c.name));
  const boundCats = categories.filter((c) => c.bound || c.name === 'default').map((c) => c.name);
  const catOptions = boundCats.length > 0 ? boundCats : ['default'];

  const action = async (fn: () => Promise<unknown>, okMsg: string) => {
    try {
      await fn();
      onNotify(okMsg);
      onRefresh();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Action failed', true);
    }
  };

  const canChangeCategory = (item: QueueItem) => {
    if (item.state === 'waiting' || item.state === 'held') return true;
    if (item.state === 'verifying' && !boundCatSet.has(item.category)) return true;
    return false;
  };

  const submitAdd = async (e: React.FormEvent) => {
    e.preventDefault();
    const errs: FormFieldError[] = [];
    if (addMode === 'file' && !nzbFile) {
      errs.push({ fieldId: 'nzb-file-input', message: 'Choose an .nzb file to upload.' });
    }
    if (addMode === 'url') {
      const trimmed = nzbUrl.trim();
      if (!trimmed || (!trimmed.startsWith('http://') && !trimmed.startsWith('https://'))) {
        errs.push({ fieldId: 'nzb-url-input', message: 'Enter a valid http:// or https:// NZB URL.' });
      }
    }
    if (errs.length > 0) {
      setAddErrors(errs);
      window.requestAnimationFrame(() => addSummaryRef.current?.focus());
      return;
    }
    setAddErrors([]);
    setBusy(true);
    try {
      if (addMode === 'file' && nzbFile) {
        const fd = new FormData();
        fd.append('file', nzbFile);
        fd.append('category', addCat);
        fd.append('priority', addPrio);
        if (addPw) fd.append('password', addPw);
        await apiFetch('/api/v1/queue/add', { method: 'POST', body: fd });
      } else {
        await apiFetch('/api/v1/queue/addurl', {
          method: 'POST',
          body: JSON.stringify({
            url: nzbUrl.trim(),
            category: addCat,
            priority: parseInt(addPrio, 10),
            password: addPw,
          }),
        });
      }
      setShowAdd(false);
      setNzbFile(null);
      setNzbUrl('');
      setAddPw('');
      setAddErrors([]);
      onNotify('NZB added to queue');
      onRefresh();
    } catch (err) {
      setAddErrors([{ fieldId: '', message: err instanceof Error ? err.message : 'Failed to add NZB' }]);
      window.requestAnimationFrame(() => addSummaryRef.current?.focus());
    } finally {
      setBusy(false);
    }
  };

  const submitInlinePassword = async (e: React.FormEvent, item: QueueItem) => {
    e.preventDefault();
    const pw = (inlinePw[item.id] || '').trim();
    if (!pw) {
      onNotify('Enter the archive password first.', true);
      return;
    }
    await action(
      () =>
        apiFetch(`/api/v1/queue/${item.id}/password`, {
          method: 'POST',
          body: JSON.stringify({ password: pw }),
        }),
      `Password supplied for job #${item.id}`,
    );
    setInlinePw((prev) => {
      const next = { ...prev };
      delete next[item.id];
      return next;
    });
  };

  const confirmDiscard = async () => {
    if (!discardTarget) return;
    setDiscardBusy(true);
    try {
      await apiFetch(`/api/v1/queue/${discardTarget.id}`, { method: 'DELETE' });
      onNotify(`Discarded job #${discardTarget.id}`);
      setDiscardTarget(null);
      onRefresh();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Discard failed', true);
    } finally {
      setDiscardBusy(false);
    }
  };

  const addErr = (id: string) => addErrors.find((e) => e.fieldId === id)?.message;

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Download Queue</h1>
          <p className="page-desc">
            {queue?.paused
              ? `Queue globally paused${queue.pause_until ? ` until ${formatTimestamp(queue.pause_until)}` : ''}`
              : 'Worker active'} · Speed{' '}
            <span className="tabular">{formatSpeed(queue?.speed_bytes_per_sec || 0)}</span>
            {queue && queue.rate_limit_bytes > 0 ? ` (limit ${formatSpeed(queue.rate_limit_bytes)})` : ''}
            {queue?.paused_pp ? ' · Post-processing paused' : ''}
          </p>
        </div>
        <div className="btn-row">
          {queue?.paused ? (
            <button
              type="button"
              className="btn"
              onClick={() => action(() => apiFetch('/api/v1/queue/resume', { method: 'POST' }), 'Queue resumed')}
            >
              <IconPlay /> Resume All
            </button>
          ) : (
            <>
              <button
                type="button"
                className="btn"
                onClick={() => action(() => apiFetch('/api/v1/queue/pause', { method: 'POST', body: '{}' }), 'Queue paused')}
              >
                <IconPause /> Pause All
              </button>
              <button
                type="button"
                className="btn btn-sm"
                onClick={() =>
                  action(
                    () => apiFetch('/api/v1/queue/pause', { method: 'POST', body: JSON.stringify({ minutes: 30 }) }),
                    'Queue paused for 30 minutes',
                  )
                }
              >
                Pause 30m
              </button>
            </>
          )}
          <button
            type="button"
            className="btn btn-sm"
            aria-pressed={Boolean(queue?.paused_pp)}
            onClick={() =>
              action(
                () => apiFetch(queue?.paused_pp ? '/api/v1/queue/resume-pp' : '/api/v1/queue/pause-pp', { method: 'POST' }),
                queue?.paused_pp ? 'Post-processing resumed' : 'Post-processing paused',
              )
            }
          >
            {queue?.paused_pp ? 'Resume PP' : 'Pause PP'}
          </button>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => {
              setAddErrors([]);
              setShowAdd(true);
            }}
          >
            <IconPlus /> Add NZB
          </button>
        </div>
      </div>

      <div className="card">
        {items.length === 0 ? (
          <div className="empty-state">
            <div>Queue is empty. Upload an NZB, fetch one by URL, or connect Sonarr, Radarr, or Prowlarr.</div>
            <button
              type="button"
              className="btn btn-primary"
              onClick={() => {
                setAddErrors([]);
                setShowAdd(true);
              }}
            >
              <IconPlus /> Add NZB
            </button>
          </div>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Order</th>
                  <th>Job</th>
                  <th>State</th>
                  <th>Progress</th>
                  <th>Category</th>
                  <th>Priority</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {items.map((item, idx) => (
                  <tr key={item.id}>
                    <td>
                      <div style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
                        <span className="tabular" style={{ minWidth: 20 }}>{idx + 1}</span>
                        <button
                          type="button"
                          className="btn btn-icon"
                          disabled={idx === 0}
                          aria-label={`Move ${item.name} up`}
                          onClick={() =>
                            action(
                              () =>
                                apiFetch('/api/v1/queue/reorder', {
                                  method: 'POST',
                                  body: JSON.stringify({ id: item.id, position: idx - 1 }),
                                }),
                              `Moved job #${item.id} up`,
                            )
                          }
                        >
                          <IconArrowUp />
                        </button>
                        <button
                          type="button"
                          className="btn btn-icon"
                          disabled={idx === items.length - 1}
                          aria-label={`Move ${item.name} down`}
                          onClick={() =>
                            action(
                              () =>
                                apiFetch('/api/v1/queue/reorder', {
                                  method: 'POST',
                                  body: JSON.stringify({ id: item.id, position: idx + 1 }),
                                }),
                              `Moved job #${item.id} down`,
                            )
                          }
                        >
                          <IconArrowDown />
                        </button>
                      </div>
                    </td>
                    <td style={{ minWidth: 250 }}>
                      <div style={{ fontWeight: 600, overflowWrap: 'anywhere' }}>{item.name}</div>
                      <div className="field-help tabular">
                        #{item.id} · {item.files} files · {formatBytes(item.bytes)}
                        {item.reserved > 0 ? ` · reserved ${formatBytes(item.reserved)}` : ''}
                      </div>
                      {item.reason && (
                        <div className="field-help" style={{ color: 'var(--status-warning-fg)', marginTop: 3 }}>
                          {item.reason}
                        </div>
                      )}
                      {item.cleanup && (
                        <div className="field-help" style={{ color: 'var(--status-danger-fg)', marginTop: 3 }}>
                          <IconAlert size={13} /> {item.cleanup}
                        </div>
                      )}
                      {item.password_until && (
                        <form className="inline-pw-form" onSubmit={(e) => submitInlinePassword(e, item)}>
                          <label htmlFor={`inline-pw-${item.id}`} className="sr-only">
                            Archive password for {item.name}
                          </label>
                          <input
                            id={`inline-pw-${item.id}`}
                            type={showInlinePw[item.id] ? 'text' : 'password'}
                            placeholder="Archive password..."
                            className="inline-pw-input"
                            value={inlinePw[item.id] || ''}
                            onChange={(e) => setInlinePw((p) => ({ ...p, [item.id]: e.target.value }))}
                          />
                          <button
                            type="button"
                            className="btn btn-sm"
                            aria-pressed={Boolean(showInlinePw[item.id])}
                            aria-label={`${showInlinePw[item.id] ? 'Hide' : 'Show'} archive password for ${item.name}`}
                            onClick={() => setShowInlinePw((p) => ({ ...p, [item.id]: !p[item.id] }))}
                          >
                            {showInlinePw[item.id] ? 'Hide' : 'Show'}
                          </button>
                          <button type="submit" className="btn btn-sm btn-primary">
                            <IconLock size={14} /> Unlock
                          </button>
                          <span className="field-help">
                            Expires {formatTimestamp(item.password_until)}
                          </span>
                        </form>
                      )}
                    </td>
                    <td>
                      <span className={stateBadge(item.state)}>{item.sab_status}</span>
                      {item.request && (
                        <div className="field-help">pending: {item.request}</div>
                      )}
                    </td>
                    <td style={{ minWidth: 165 }}>
                      <div
                        className="progress-track"
                        role="progressbar"
                        aria-valuenow={item.percentage}
                        aria-valuemin={0}
                        aria-valuemax={100}
                        aria-label={`${item.name} progress ${item.percentage}%`}
                      >
                        <div className="progress-fill" style={{ width: `${item.percentage}%` }} />
                      </div>
                      <div className="field-help tabular" style={{ marginTop: 4 }}>
                        {item.percentage}% · {formatBytes(item.remaining_bytes)} left
                        {item.eta_seconds > 0 ? ` · ETA ${formatDuration(item.eta_seconds)}` : ''}
                      </div>
                    </td>
                    <td>
                      <select
                        aria-label={`Category for ${item.name}`}
                        value={item.category}
                        disabled={!canChangeCategory(item)}
                        title={
                          canChangeCategory(item)
                            ? 'Change category'
                            : 'Pause job before changing category while active'
                        }
                        onChange={(e) =>
                          action(
                            () =>
                              apiFetch(`/api/v1/queue/${item.id}/category`, {
                                method: 'POST',
                                body: JSON.stringify({ category: e.target.value }),
                              }),
                            `Updated category for job #${item.id}`,
                          )
                        }
                      >
                        {Array.from(new Set([item.category, ...catOptions])).map((c) => (
                          <option key={c} value={c}>{c}</option>
                        ))}
                      </select>
                    </td>
                    <td>
                      <select
                        aria-label={`Priority for ${item.name}`}
                        value={String(item.priority)}
                        onChange={(e) =>
                          action(
                            () =>
                              apiFetch(`/api/v1/queue/${item.id}/priority`, {
                                method: 'POST',
                                body: JSON.stringify({ priority: parseInt(e.target.value, 10) }),
                              }),
                            `Updated priority for job #${item.id}`,
                          )
                        }
                      >
                        <option value="-1">Low</option>
                        <option value="0">Normal</option>
                        <option value="1">High</option>
                      </select>
                    </td>
                    <td>
                      <div className="btn-row">
                        {item.password_until ? null : item.state === 'held' ? (
                          <>
                            <button
                              type="button"
                              className="btn btn-sm"
                              aria-label={`Resume ${item.name}`}
                              onClick={() =>
                                action(
                                  () => apiFetch(`/api/v1/queue/${item.id}/resume`, { method: 'POST' }),
                                  `Resumed job #${item.id}`,
                                )
                              }
                            >
                              <IconPlay /> Resume
                            </button>
                            {item.reason?.includes('repeat-failure cap') && (
                              <button
                                type="button"
                                className="btn btn-sm btn-primary"
                                aria-label={`Force one attempt for ${item.name}`}
                                onClick={() =>
                                  action(
                                    () => apiFetch(`/api/v1/queue/${item.id}/force`, { method: 'POST' }),
                                    `Forced one attempt for job #${item.id}`,
                                  )
                                }
                              >
                                Force Once
                              </button>
                            )}
                          </>
                        ) : (
                          <button
                            type="button"
                            className="btn btn-sm"
                            aria-label={`Pause ${item.name}`}
                            onClick={() =>
                              action(
                                () => apiFetch(`/api/v1/queue/${item.id}/pause`, { method: 'POST' }),
                                `Paused job #${item.id}`,
                              )
                            }
                          >
                            <IconPause /> Pause
                          </button>
                        )}
                        <button
                          type="button"
                          className="btn btn-sm btn-danger"
                          aria-label={`Discard ${item.name}`}
                          onClick={() => setDiscardTarget(item)}
                        >
                          <IconTrash /> Discard
                        </button>
                      </div>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <Modal
        open={showAdd}
        title="Add NZB to Queue"
        description="Upload an .nzb file or fetch one from an HTTP(S) URL. Passwords stay private."
        onClose={() => setShowAdd(false)}
      >
        <form onSubmit={submitAdd} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <ErrorSummary errors={addErrors} summaryRef={addSummaryRef} />
          <div className="btn-row" role="group" aria-label="NZB source type">
            <button
              type="button"
              className={`btn btn-sm ${addMode === 'file' ? 'btn-primary' : ''}`}
              aria-pressed={addMode === 'file'}
              onClick={() => { setAddMode('file'); setAddErrors([]); }}
            >
              Upload NZB File
            </button>
            <button
              type="button"
              className={`btn btn-sm ${addMode === 'url' ? 'btn-primary' : ''}`}
              aria-pressed={addMode === 'url'}
              onClick={() => { setAddMode('url'); setAddErrors([]); }}
            >
              Fetch NZB URL
            </button>
          </div>
          {addMode === 'file' ? (
            <div className="field">
              <label htmlFor="nzb-file-input">NZB file (.nzb, max 32 MiB) *</label>
              <input
                id="nzb-file-input"
                type="file"
                accept=".nzb,application/x-nzb,text/xml"
                aria-invalid={Boolean(addErr('nzb-file-input'))}
                aria-describedby={addErr('nzb-file-input') ? 'nzb-file-err' : undefined}
                onChange={(e) => setNzbFile(e.target.files?.[0] || null)}
              />
              {addErr('nzb-file-input') && <p id="nzb-file-err" className="field-error">{addErr('nzb-file-input')}</p>}
            </div>
          ) : (
            <div className="field">
              <label htmlFor="nzb-url-input">HTTP(S) NZB URL *</label>
              <input
                id="nzb-url-input"
                type="url"
                placeholder="https://indexer.example/download/123.nzb"
                aria-invalid={Boolean(addErr('nzb-url-input'))}
                aria-describedby={addErr('nzb-url-input') ? 'nzb-url-err nzb-url-help' : 'nzb-url-help'}
                value={nzbUrl}
                onChange={(e) => setNzbUrl(e.target.value)}
              />
              {addErr('nzb-url-input') && <p id="nzb-url-err" className="field-error">{addErr('nzb-url-input')}</p>}
              <span id="nzb-url-help" className="field-help">
                Private/LAN URLs require an explicit allowlist entry in General Settings.
              </span>
            </div>
          )}
          <div className="grid-2">
            <div className="field">
              <label htmlFor="add-cat">Category</label>
              <select id="add-cat" value={addCat} onChange={(e) => setAddCat(e.target.value)}>
                {catOptions.map((c) => (
                  <option key={c} value={c}>{c}</option>
                ))}
              </select>
            </div>
            <div className="field">
              <label htmlFor="add-prio">Priority</label>
              <select id="add-prio" value={addPrio} onChange={(e) => setAddPrio(e.target.value)}>
                <option value="-1">Low</option>
                <option value="0">Normal</option>
                <option value="1">High</option>
              </select>
            </div>
          </div>
          <div className="field">
            <label htmlFor="add-pw">Archive password (optional, kept private)</label>
            <input id="add-pw" type="password" value={addPw} onChange={(e) => setAddPw(e.target.value)} />
          </div>
          <div className="btn-row" style={{ justifyContent: 'flex-end' }}>
            <button type="button" className="btn" onClick={() => setShowAdd(false)}>Cancel</button>
            <button type="submit" className="btn btn-primary" disabled={busy}>
              {busy ? 'Adding...' : 'Add to Queue'}
            </button>
          </div>
        </form>
      </Modal>

      <ConfirmDialog
        open={Boolean(discardTarget)}
        title="Discard Queued Job"
        description={
          discardTarget
            ? `Discard "${discardTarget.name}" (job #${discardTarget.id})? Any downloaded partial workspace files will be safely removed via identity-verified quarantine; its disposal audit record stays intact.`
            : ''
        }
        confirmLabel="Discard Job"
        danger
        busy={discardBusy}
        onConfirm={confirmDiscard}
        onCancel={() => setDiscardTarget(null)}
      />
    </div>
  );
};
