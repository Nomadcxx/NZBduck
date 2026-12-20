import React, { useMemo, useState } from 'react';
import {
  apiFetch,
  CategoryView,
  formatBytes,
  formatDuration,
  formatSpeed,
  formatTimestamp,
  HistoryDetail,
  HistoryItem,
  StageEntry,
} from '../api';
import {
  IconAlert,
  IconCheck,
  IconRefresh,
  IconSearch,
  IconTrash,
  IconZap,
} from '../icons';
import { ConfirmDialog, Modal } from './Modal';

interface Props {
  items: HistoryItem[];
  categories: CategoryView[];
  onRefresh: () => void;
  onNotify: (msg: string, isError?: boolean) => void;
}

interface CapBadge {
  label: string;
  cls: string;
}

function deriveCapabilities(item: HistoryItem, libraryCats: Set<string>): CapBadge[] {
  const logs = item.stage_log || [];
  const caps: CapBadge[] = [];
  const hasRam = logs.some((e) => /\bram=true\b/i.test(e.message));
  const hasParSkip = logs.some((e) => /skipped\s+\d+\s+unused\s+parity/i.test(e.message));
  const hasDeob = logs.some((e) => /obfuscated/i.test(e.message));
  const hasLib =
    (item.state === 'claimed' && libraryCats.has(item.category)) ||
    logs.some((e) => /library/i.test(e.message));

  if (hasRam) caps.push({ label: 'RAM staged', cls: 'badge badge-violet' });
  if (hasParSkip) caps.push({ label: 'PAR2 skipped', cls: 'badge badge-green' });
  if (hasLib) caps.push({ label: 'Library handoff', cls: 'badge badge-sky' });
  if (hasDeob) caps.push({ label: 'Deobfuscated', cls: 'badge badge-amber' });
  return caps;
}

interface PipelineNode {
  label: string;
  tone: 'ok' | 'pp' | 'warn' | 'fail' | 'idle';
  note: string;
}

function buildPipeline(job: HistoryItem, stages: StageEntry[]): PipelineNode[] {
  const findLast = (names: string[]) => {
    for (let i = stages.length - 1; i >= 0; i--) {
      if (names.includes(stages[i].stage.toLowerCase())) return stages[i];
    }
    return undefined;
  };

  const dl = findLast(['download']);
  const verify = findLast(['verify']);
  const extract = findLast(['extract']);
  const publish = findLast(['publish']);
  const fail = findLast(['failed', 'discard', 'postprocess']);

  const nodes: PipelineNode[] = [];
  const pre = findLast(['precheck']);
  if (pre) {
    nodes.push({
      label: 'Precheck',
      tone: /skipped/i.test(pre.message) ? 'warn' : 'ok',
      note: pre.message,
    });
  }

  nodes.push({
    label: 'Download',
    tone: dl ? 'ok' : job.state === 'failed' ? 'fail' : 'idle',
    note: dl
      ? dl.message
      : job.download_seconds > 0
        ? `Finished in ${formatDuration(job.download_seconds)}`
        : 'Pending / skipped',
  });

  nodes.push({
    label: 'Verify',
    tone: verify ? 'pp' : job.state === 'failed' && !publish ? 'warn' : 'idle',
    note: verify ? verify.message : 'No PAR2 repair needed',
  });

  nodes.push({
    label: 'Extract',
    tone: extract ? 'pp' : 'idle',
    note: extract ? extract.message : 'Direct / unarchived',
  });

  nodes.push({
    label: 'Publish',
    tone: publish ? 'ok' : job.state === 'failed' ? 'fail' : 'idle',
    note: publish ? publish.message : fail ? fail.message : 'Not published',
  });

  nodes.push({
    label: 'Handoff',
    tone:
      job.state === 'claimed'
        ? 'ok'
        : job.state === 'completed'
          ? 'warn'
          : job.state === 'failed'
            ? 'fail'
            : 'idle',
    note:
      job.state === 'claimed'
        ? 'Claimed / moved to library'
        : job.state === 'completed'
          ? 'Awaiting importer claim'
          : job.reason || 'Failed',
  });

  return nodes;
}

export const HistoryView: React.FC<Props> = ({ items, categories, onRefresh, onNotify }) => {
  const [stateFilter, setStateFilter] = useState<'' | 'completed' | 'claimed' | 'failed'>('');
  const [search, setSearch] = useState('');
  const [detail, setDetail] = useState<HistoryDetail | null>(null);
  const [retryTarget, setRetryTarget] = useState<HistoryItem | null>(null);
  const [selected, setSelected] = useState<Set<number>>(new Set());
  const [batchHide, setBatchHide] = useState(false);
  const [batchBusy, setBatchBusy] = useState(false);
  const [retryPw, setRetryPw] = useState('');
  const [claimTarget, setClaimTarget] = useState<HistoryItem | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<HistoryItem | null>(null);
  const [deleteFiles, setDeleteFiles] = useState(false);
  const [busy, setBusy] = useState(false);

  const libraryCats = useMemo(
    () => new Set(categories.filter((c) => Boolean(c.policy.library)).map((c) => c.name)),
    [categories],
  );

  const counts = useMemo(() => {
    let completed = 0;
    let claimed = 0;
    let failed = 0;
    let totalBytes = 0;
    for (const it of items) {
      if (it.state === 'completed') completed += 1;
      else if (it.state === 'claimed') claimed += 1;
      else if (it.state === 'failed') failed += 1;
      if (it.state !== 'failed') totalBytes += it.bytes || 0;
    }
    return { all: items.length, completed, claimed, failed, totalBytes };
  }, [items]);

  const filtered = useMemo(
    () =>
      items.filter((it) => {
        if (stateFilter && it.state !== stateFilter) return false;
        if (search.trim()) {
          const q = search.toLowerCase();
          return (
            it.name.toLowerCase().includes(q) ||
            it.category.toLowerCase().includes(q) ||
            (it.reason || '').toLowerCase().includes(q) ||
            (it.storage || '').toLowerCase().includes(q)
          );
        }
        return true;
      }),
    [items, stateFilter, search],
  );

  const openDetail = async (id: number) => {
    try {
      const d = await apiFetch<HistoryDetail>(`/api/v1/history/${id}`);
      setDetail(d);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed loading details', true);
    }
  };

  const runAction = async (fn: () => Promise<unknown>, msg: string) => {
    setBusy(true);
    try {
      await fn();
      onNotify(msg);
      onRefresh();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Action failed', true);
    } finally {
      setBusy(false);
    }
  };

  // Selection follows the filtered list, so hidden rows never act.
  const shownIds = new Set(filtered.map((i) => i.id));
  const chosen = [...selected].filter((id) => shownIds.has(id));
  const retryable = chosen.filter((id) => filtered.find((i) => i.id === id)?.can_retry);

  const runBatch = async (label: string, ids: number[], request: (id: number) => Promise<unknown>) => {
    setBatchBusy(true);
    let failed = 0;
    for (const id of ids) {
      try {
        await request(id);
      } catch {
        failed++;
      }
    }
    setBatchBusy(false);
    setSelected(new Set());
    onNotify(failed > 0 ? `${label}: ${ids.length - failed} done, ${failed} failed` : `${label}: ${ids.length}`, failed > 0);
    onRefresh();
  };

  const badgeClass = (st: string) => {
    if (st === 'completed') return 'badge badge-green';
    if (st === 'claimed') return 'badge badge-sky';
    return 'badge badge-rose';
  };

  const filterTabs: Array<{ id: '' | 'completed' | 'claimed' | 'failed'; label: string; count: number }> = [
    { id: '', label: 'All', count: counts.all },
    { id: 'completed', label: 'Completed', count: counts.completed },
    { id: 'claimed', label: 'Claimed', count: counts.claimed },
    { id: 'failed', label: 'Failed', count: counts.failed },
  ];

  const latestStages = detail?.attempts?.[0]?.stage_log || detail?.job.stage_log || [];
  const pipelineNodes = detail ? buildPipeline(detail.job, latestStages) : [];

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 20 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">History</h1>
          <p className="page-desc">
            Completed, claimed, and failed jobs with full stage pipelines and disposal audits.
          </p>
        </div>
      </div>

      {/* M3 Tonal Summary Strip */}
      <div className="grid-3">
        <div className="stat-card-surface">
          <div className="stat-label">Completed &amp; Claimed</div>
          <div className="stat-value tabular" style={{ color: 'var(--status-completed)' }}>
            {counts.completed + counts.claimed}
          </div>
          <div className="field-help tabular">
            {counts.completed} unclaimed · {counts.claimed} claimed
          </div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Total Transferred</div>
          <div className="stat-value tabular">{formatBytes(counts.totalBytes)}</div>
          <div className="field-help tabular">Across {counts.all} recorded jobs</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Failed Jobs</div>
          <div
            className="stat-value tabular"
            style={{ color: counts.failed > 0 ? 'var(--status-danger)' : 'var(--text-primary)' }}
          >
            {counts.failed}
          </div>
          <div className="field-help">Retained for retry &amp; audit</div>
        </div>
      </div>

      {/* M3 Segmented Filter Bar + Pill Search */}
      <div className="controls-bar">
        <div className="m3-seg" role="group" aria-label="Filter history by state">
          {filterTabs.map((ft) => (
            <button
              key={ft.id || 'all'}
              type="button"
              className={`m3-seg-btn ${stateFilter === ft.id ? 'active' : ''}`}
              aria-pressed={stateFilter === ft.id}
              onClick={() => setStateFilter(ft.id)}
            >
              <span>{ft.label}</span>
              <span className="m3-seg-count tabular">{ft.count}</span>
            </button>
          ))}
        </div>

        <div className="search-box">
          <IconSearch size={15} />
          <label htmlFor="hist-search" className="sr-only">Search history</label>
          <input
            id="hist-search"
            type="search"
            placeholder="Search release, category, reason..."
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </div>
      </div>

      {/* Unified M3 History List Container */}
      {filtered.length === 0 ? (
        <div className="card empty-state">
          <div>No matching history entries.</div>
          {(search || stateFilter) && (
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => {
                setSearch('');
                setStateFilter('');
              }}
            >
              Clear Filters
            </button>
          )}
        </div>
      ) : (
        <section className="list-surface" aria-label="History entries">
          <div className="list-surface-head">
            <label className="checkbox-row" style={{ fontSize: 13, fontWeight: 700, color: 'var(--text-secondary)' }}>
              <input
                type="checkbox"
                aria-label="Select all shown history entries"
                checked={filtered.length > 0 && chosen.length === filtered.length}
                onChange={(e) => setSelected(e.target.checked ? new Set(filtered.map((i) => i.id)) : new Set())}
              />
              <span>{filtered.length} {filtered.length === 1 ? 'entry' : 'entries'}</span>
            </label>
          </div>
          {chosen.length > 0 && (
            <div className="batch-bar" role="toolbar" aria-label="Actions for selected history entries">
              <strong className="tabular">{chosen.length} selected</strong>
              <button
                type="button"
                className="btn btn-xs"
                disabled={batchBusy || retryable.length === 0}
                title={retryable.length === 0 ? 'None of the selected jobs can be retried' : undefined}
                onClick={() =>
                  runBatch('Re-queued', retryable, (id) =>
                    apiFetch(`/api/v1/history/${id}/retry`, { method: 'POST', body: JSON.stringify({ password: '' }) }),
                  )
                }
              >
                <IconRefresh size={13} /> Retry {retryable.length > 0 && retryable.length < chosen.length ? `(${retryable.length})` : ''}
              </button>
              <button type="button" className="btn btn-xs" disabled={batchBusy} onClick={() => setBatchHide(true)}>
                Hide rows
              </button>
              <button type="button" className="btn btn-xs btn-ghost" onClick={() => setSelected(new Set())}>
                Clear
              </button>
            </div>
          )}
          <div role="list">
          {filtered.map((item) => {
            const avgSpeed =
              item.download_seconds > 0 && item.bytes > 0
                ? Math.round(item.bytes / item.download_seconds)
                : 0;
            const caps = deriveCapabilities(item, libraryCats);
            const glyphClass =
              item.state === 'completed'
                ? 'completed'
                : item.state === 'claimed'
                  ? 'claimed'
                  : 'failed';

            return (
              <article key={item.id} role="listitem" className="history-row">
                <div className="history-row-main">
                  <input
                    type="checkbox"
                    className="row-select"
                    aria-label={`Select ${item.name}`}
                    checked={selected.has(item.id)}
                    onChange={() =>
                      setSelected((prev) => {
                        const next = new Set(prev);
                        if (next.has(item.id)) next.delete(item.id);
                        else next.add(item.id);
                        return next;
                      })
                    }
                  />
                  <div className={`state-glyph ${glyphClass}`} aria-hidden="true">
                    {item.state === 'failed' ? <IconAlert size={17} /> : <IconCheck size={17} />}
                  </div>
                  <div style={{ minWidth: 0, flex: 1 }}>
                    <div className="queue-row-title">{item.name}</div>

                    <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap', marginTop: 7 }}>
                      <span className={badgeClass(item.state)}>{item.state}</span>
                      <span className="badge badge-muted">{item.category}</span>
                      {caps.map((cap) => (
                        <span key={cap.label} className={cap.cls}>
                          <IconZap size={12} /> {cap.label}
                        </span>
                      ))}
                    </div>

                    {item.storage && (
                      <div className="field-help mono" style={{ marginTop: 6 }}>
                        {item.storage}
                      </div>
                    )}
                    {item.reason && (
                      <div
                        className="field-help"
                        style={{
                          marginTop: 4,
                          color: item.state === 'failed' ? 'var(--status-danger-fg)' : 'var(--text-secondary)',
                        }}
                      >
                        {item.reason}
                      </div>
                    )}
                    {item.cleanup && (
                      <div className="field-help" style={{ marginTop: 4, color: 'var(--status-warning-fg)', display: 'flex', alignItems: 'center', gap: 5 }}>
                        <IconAlert size={13} /> {item.cleanup}
                      </div>
                    )}
                  </div>
                </div>

                <div className="history-row-right">
                  <div className="mono tabular" style={{ fontSize: 12.5, color: 'var(--text-secondary)', display: 'flex', gap: 10, flexWrap: 'wrap' }}>
                    <strong style={{ color: 'var(--text-primary)' }}>{formatBytes(item.bytes)}</strong>
                    {avgSpeed > 0 && <span>{formatSpeed(avgSpeed)} avg</span>}
                    <span>
                      DL {formatDuration(item.download_seconds)} · PP {formatDuration(item.postproc_seconds)}
                    </span>
                  </div>
                  <div className="field-help tabular">
                    {formatTimestamp(item.completed_at)}
                    {item.disposed_bytes > 0 ? ` · disposed ${formatBytes(item.disposed_bytes)}` : ''}
                  </div>
                  <div className="btn-row">
                    <button
                      type="button"
                      className="btn btn-sm"
                      aria-label={`Inspect details for ${item.name}`}
                      onClick={() => openDetail(item.id)}
                    >
                      Details
                    </button>
                    {item.can_retry && (
                      <button
                        type="button"
                        className="btn btn-sm btn-primary"
                        aria-label={`Retry ${item.name}`}
                        onClick={() => {
                          setRetryTarget(item);
                          setRetryPw('');
                        }}
                      >
                        <IconRefresh size={13} /> Retry
                      </button>
                    )}
                    {item.can_claim && (
                      <button
                        type="button"
                        className="btn btn-sm"
                        aria-label={`Claim output for ${item.name}`}
                        onClick={() => setClaimTarget(item)}
                      >
                        <IconCheck size={13} /> Claim
                      </button>
                    )}
                    <button
                      type="button"
                      className="btn btn-icon danger"
                      aria-label={`Delete history entry for ${item.name}`}
                      title="Delete"
                      onClick={() => {
                        setDeleteTarget(item);
                        setDeleteFiles(false);
                      }}
                    >
                      <IconTrash size={15} />
                    </button>
                  </div>
                </div>
              </article>
            );
          })}
          </div>
        </section>
      )}

      {/* M3 Side-Sheet Job Inspector Drawer */}
      <Modal
        open={Boolean(detail)}
        variant="drawer"
        title={detail ? `Job #${detail.job.id}: ${detail.job.name}` : 'Job Details'}
        description={
          detail
            ? `Category ${detail.job.category} · Completed ${formatTimestamp(detail.job.completed_at)}`
            : undefined
        }
        onClose={() => setDetail(null)}
        maxWidth={680}
      >
        {detail && (
          <>
            <div className="grid-4">
              <div className="stat-card">
                <div className="stat-label">State</div>
                <div style={{ marginTop: 6 }}>
                  <span className={badgeClass(detail.job.state)}>{detail.job.state}</span>
                </div>
              </div>
              <div className="stat-card">
                <div className="stat-label">Total Size</div>
                <div className="stat-value tabular" style={{ fontSize: 17 }}>
                  {formatBytes(detail.job.bytes)}
                </div>
              </div>
              <div className="stat-card">
                <div className="stat-label">Timing</div>
                <div className="stat-value tabular" style={{ fontSize: 16 }}>
                  {formatDuration(detail.job.download_seconds)} / {formatDuration(detail.job.postproc_seconds)}
                </div>
                <div className="field-help">DL / PP</div>
              </div>
              <div className="stat-card">
                <div className="stat-label">Disposed</div>
                <div className="stat-value tabular" style={{ fontSize: 17 }}>
                  {formatBytes(detail.job.disposed_bytes)}
                </div>
              </div>
            </div>

            {detail.job.storage && (
              <div className="stat-card">
                <div className="stat-label">Published Path</div>
                <div className="mono" style={{ marginTop: 4 }}>{detail.job.storage}</div>
              </div>
            )}

            {detail.job.reason && (
              <div className={`alert ${detail.job.state === 'failed' ? 'alert-error' : 'alert-warn'}`}>
                <IconAlert />
                <span><strong>Reason:</strong> {detail.job.reason}</span>
              </div>
            )}

            <div>
              <div className="section-kicker" style={{ marginBottom: 8 }}>Stage Pipeline</div>
              <div className="pipeline-track">
                {pipelineNodes.map((node) => (
                  <div key={node.label} className={`pipeline-step ${node.tone}`}>
                    <div className="pipeline-step-name">{node.label}</div>
                    <div className="pipeline-step-note">{node.note}</div>
                  </div>
                ))}
              </div>
            </div>

            <div>
              <div className="section-kicker" style={{ marginBottom: 8 }}>Attempts &amp; Stage Log</div>
              {(detail.attempts || []).map((att) => (
                <div key={att.id} className="stat-card" style={{ marginBottom: 8 }}>
                  <div style={{ display: 'flex', justifyContent: 'space-between', flexWrap: 'wrap', gap: 8 }}>
                    <strong>Attempt #{att.id} ({att.outcome || 'active'})</strong>
                    <span className="field-help tabular">
                      {formatTimestamp(att.started_at)}
                      {att.ended_at ? ` → ${formatTimestamp(att.ended_at)}` : ''}
                    </span>
                  </div>
                  {att.cleanup_error && (
                    <div className="field-error" style={{ marginTop: 4 }}>
                      Cleanup error: {att.cleanup_error}
                    </div>
                  )}
                  {(att.stage_log || []).length > 0 && (
                    <ul style={{ margin: '8px 0 0', paddingLeft: 18, display: 'flex', flexDirection: 'column', gap: 4 }}>
                      {(att.stage_log || []).map((st, idx) => (
                        <li key={idx} className="field-help" style={{ color: 'var(--text-primary)' }}>
                          <strong className="mono">{st.stage}</strong>: {st.message}{' '}
                          <span style={{ color: 'var(--text-muted)' }}>({formatTimestamp(st.time)})</span>
                        </li>
                      ))}
                    </ul>
                  )}
                </div>
              ))}
            </div>

            <div>
              <div className="section-kicker" style={{ marginBottom: 8 }}>Disposal Audit Trail</div>
              {(detail.disposals || []).length === 0 ? (
                <p className="field-help">No file disposals recorded for this job.</p>
              ) : (
                <div className="table-wrap">
                  <table>
                    <thead>
                      <tr>
                        <th>Path</th>
                        <th>Bytes</th>
                        <th>Reason</th>
                        <th>Time</th>
                      </tr>
                    </thead>
                    <tbody>
                      {(detail.disposals || []).map((dp, i) => (
                        <tr key={i}>
                          <td className="mono">{dp.path}</td>
                          <td className="tabular">{formatBytes(dp.bytes)}</td>
                          <td>{dp.reason}</td>
                          <td className="tabular">{formatTimestamp(dp.at)}</td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>

            <div className="btn-row modal-footer-actions" style={{ borderTop: '1px solid var(--md-outline-var)', paddingTop: 14 }}>
              {detail.job.can_retry && (
                <button
                  type="button"
                  className="btn btn-primary"
                  onClick={() => {
                    const target = detail.job;
                    setDetail(null);
                    setRetryTarget(target);
                    setRetryPw('');
                  }}
                >
                  <IconRefresh size={14} /> Retry Job
                </button>
              )}
              {detail.job.can_claim && (
                <button
                  type="button"
                  className="btn"
                  onClick={() => {
                    const target = detail.job;
                    setDetail(null);
                    setClaimTarget(target);
                  }}
                >
                  <IconCheck size={14} /> Claim Output
                </button>
              )}
              <button
                type="button"
                className="btn btn-danger"
                onClick={() => {
                  const target = detail.job;
                  setDetail(null);
                  setDeleteTarget(target);
                  setDeleteFiles(false);
                }}
              >
                <IconTrash size={14} /> Delete
              </button>
            </div>
          </>
        )}
      </Modal>

      <Modal
        open={Boolean(retryTarget)}
        title={retryTarget ? `Retry Job #${retryTarget.id}` : 'Retry Job'}
        description={retryTarget ? `Start a new attempt in a fresh workspace for "${retryTarget.name}".` : undefined}
        onClose={() => setRetryTarget(null)}
        maxWidth={500}
      >
        {retryTarget && (
          <form
            style={{ display: 'flex', flexDirection: 'column', gap: 14 }}
            onSubmit={async (e) => {
              e.preventDefault();
              await runAction(
                () =>
                  apiFetch(`/api/v1/history/${retryTarget.id}/retry`, {
                    method: 'POST',
                    body: JSON.stringify({ password: retryPw }),
                  }),
                `Re-queued job #${retryTarget.id}`,
              );
              setRetryTarget(null);
            }}
          >
            <div className="field">
              <label htmlFor="retry-pw">Override archive password (optional)</label>
              <input id="retry-pw" type="password" value={retryPw} onChange={(e) => setRetryPw(e.target.value)} />
              <span className="field-help">Leave blank to reuse any password already stored in NZB metadata.</span>
            </div>
            <div className="btn-row modal-footer-actions">
              <button type="button" className="btn" onClick={() => setRetryTarget(null)}>Cancel</button>
              <button type="submit" className="btn btn-primary" disabled={busy}>
                {busy ? 'Starting...' : 'Start Retry'}
              </button>
            </div>
          </form>
        )}
      </Modal>

      <ConfirmDialog
        open={Boolean(claimTarget)}
        title="Claim Published Output"
        description={
          claimTarget
            ? `Mark "${claimTarget.name}" (job #${claimTarget.id}) as claimed by your importer? This authorizes identity-verified deletion of its published directory (${claimTarget.storage || 'completion root'}).`
            : ''
        }
        confirmLabel="Claim & Clean Files"
        danger
        busy={busy}
        onConfirm={async () => {
          if (!claimTarget) return;
          await runAction(
            () => apiFetch(`/api/v1/history/${claimTarget.id}/claim`, { method: 'POST' }),
            `Claimed job #${claimTarget.id}; output scheduled for removal`,
          );
          setClaimTarget(null);
        }}
        onCancel={() => setClaimTarget(null)}
      />

      <Modal
        open={Boolean(deleteTarget)}
        title={deleteTarget ? `Delete History Entry #${deleteTarget.id}` : 'Delete History Entry'}
        description={
          deleteTarget
            ? `Choose how to handle "${deleteTarget.name}". Failure counts for the repeat-failure cap and pending cleanup duties are always preserved.`
            : undefined
        }
        onClose={() => setDeleteTarget(null)}
        maxWidth={540}
      >
        {deleteTarget && (
          <div className="choice-grid">
            <label className={`choice-card ${!deleteFiles ? 'selected' : ''}`}>
              <input
                type="radio"
                name="hist-delete-mode"
                checked={!deleteFiles}
                onChange={() => setDeleteFiles(false)}
              />
              <div className="choice-card-body">
                <div className="choice-card-title">Hide history row only (del_files=0)</div>
                <div className="field-help">
                  {deleteTarget.can_claim
                    ? 'Published output stays intact on disk and continues appearing in the Disk Report as unclaimed.'
                    : 'Removes the row from visible history while preserving disposal audit records.'}
                </div>
              </div>
            </label>

            {deleteTarget.can_claim && (
              <label className={`choice-card danger ${deleteFiles ? 'selected' : ''}`}>
                <input
                  type="radio"
                  name="hist-delete-mode"
                  checked={deleteFiles}
                  onChange={() => setDeleteFiles(true)}
                />
                <div className="choice-card-body">
                  <div className="choice-card-title">
                    Hide history row AND permanently delete published files (del_files=1)
                  </div>
                  <div className="field-help">
                    Authorizes identity-verified disposal of <span className="mono">{deleteTarget.storage}</span>.
                  </div>
                </div>
              </label>
            )}

            <div className="btn-row modal-footer-actions">
              <button type="button" className="btn" disabled={busy} onClick={() => setDeleteTarget(null)}>
                Cancel
              </button>
              <button
                type="button"
                className={`btn ${deleteFiles ? 'btn-danger-solid' : 'btn-primary'}`}
                disabled={busy}
                onClick={async () => {
                  const target = deleteTarget;
                  const df = deleteFiles && target.can_claim;
                  await runAction(
                    () => apiFetch(`/api/v1/history/${target.id}?del_files=${df ? '1' : '0'}`, { method: 'DELETE' }),
                    df ? `Deleted files and hid history #${target.id}` : `Hid history #${target.id}`,
                  );
                  setDeleteTarget(null);
                }}
              >
                {busy ? 'Working...' : deleteFiles ? 'Delete Files & Hide Row' : 'Hide History Row'}
              </button>
            </div>
          </div>
        )}
      </Modal>
      <ConfirmDialog
        open={batchHide}
        title="Hide Selected History"
        description={`Hide ${chosen.length} history ${chosen.length === 1 ? 'row' : 'rows'}? Published files stay where they are; use a row's delete action to remove files.`}
        confirmLabel="Hide Rows"
        busy={batchBusy}
        onConfirm={async () => {
          await runBatch('Hidden', chosen, (id) => apiFetch(`/api/v1/history/${id}?del_files=0`, { method: 'DELETE' }));
          setBatchHide(false);
        }}
        onCancel={() => setBatchHide(false)}
      />
    </div>
  );
};
