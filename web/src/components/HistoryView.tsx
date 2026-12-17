import React, { useState } from 'react';
import {
  apiFetch,
  formatBytes,
  formatDuration,
  formatTimestamp,
  HistoryDetail,
  HistoryItem,
} from '../api';
import { IconAlert, IconCheck, IconRefresh, IconTrash } from '../icons';
import { ConfirmDialog, Modal } from './Modal';

interface Props {
  items: HistoryItem[];
  onRefresh: () => void;
  onNotify: (msg: string, isError?: boolean) => void;
}

export const HistoryView: React.FC<Props> = ({ items, onRefresh, onNotify }) => {
  const [stateFilter, setStateFilter] = useState('');
  const [search, setSearch] = useState('');
  const [detail, setDetail] = useState<HistoryDetail | null>(null);
  const [retryTarget, setRetryTarget] = useState<HistoryItem | null>(null);
  const [retryPw, setRetryPw] = useState('');
  const [claimTarget, setClaimTarget] = useState<HistoryItem | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<HistoryItem | null>(null);
  const [deleteFiles, setDeleteFiles] = useState(false);
  const [busy, setBusy] = useState(false);

  const filtered = items.filter((it) => {
    if (stateFilter && it.state !== stateFilter) return false;
    if (search.trim()) {
      const q = search.toLowerCase();
      return (
        it.name.toLowerCase().includes(q) ||
        it.category.toLowerCase().includes(q) ||
        (it.reason || '').toLowerCase().includes(q)
      );
    }
    return true;
  });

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

  const badgeClass = (st: string) => {
    if (st === 'completed') return 'badge badge-green';
    if (st === 'claimed') return 'badge badge-sky';
    return 'badge badge-rose';
  };

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">History</h1>
          <p className="page-desc">
            Completed, claimed, and failed jobs with full stage outcomes and disposal audit records.
          </p>
        </div>
        <div className="btn-row">
          <label htmlFor="hist-search" className="sr-only">Search history</label>
          <input
            id="hist-search"
            type="text"
            placeholder="Search name, category, reason..."
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
          <label htmlFor="hist-state" className="sr-only">Filter by state</label>
          <select id="hist-state" value={stateFilter} onChange={(e) => setStateFilter(e.target.value)}>
            <option value="">All states</option>
            <option value="completed">Completed (Unclaimed)</option>
            <option value="claimed">Claimed</option>
            <option value="failed">Failed</option>
          </select>
        </div>
      </div>

      <div className="card">
        {filtered.length === 0 ? (
          <div className="empty-state">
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
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Job</th>
                  <th>Category</th>
                  <th>Status</th>
                  <th>Size / Disposed</th>
                  <th>Time</th>
                  <th>Actions</th>
                </tr>
              </thead>
              <tbody>
                {filtered.map((item) => (
                  <tr key={item.id}>
                    <td style={{ minWidth: 250 }}>
                      <div style={{ fontWeight: 600, overflowWrap: 'anywhere' }}>{item.name}</div>
                      {item.storage && (
                        <div className="field-help mono">{item.storage}</div>
                      )}
                      {item.reason && (
                        <div className="field-help" style={{ color: item.state === 'failed' ? 'var(--status-danger-fg)' : 'var(--text-secondary)' }}>
                          {item.reason}
                        </div>
                      )}
                      {item.cleanup && (
                        <div className="field-help" style={{ color: 'var(--status-warning-fg)' }}>
                          <IconAlert size={13} /> {item.cleanup}
                        </div>
                      )}
                    </td>
                    <td><span className="badge badge-muted">{item.category}</span></td>
                    <td><span className={badgeClass(item.state)}>{item.state}</span></td>
                    <td className="tabular">
                      <div>{formatBytes(item.bytes)}</div>
                      {item.disposed_bytes > 0 && (
                        <div className="field-help">disposed {formatBytes(item.disposed_bytes)}</div>
                      )}
                    </td>
                    <td className="tabular">
                      <div>{formatTimestamp(item.completed_at)}</div>
                      <div className="field-help">
                        DL {formatDuration(item.download_seconds)} · PP {formatDuration(item.postproc_seconds)}
                      </div>
                    </td>
                    <td>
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
                            <IconRefresh /> Retry
                          </button>
                        )}
                        {item.can_claim && (
                          <button
                            type="button"
                            className="btn btn-sm"
                            aria-label={`Claim output for ${item.name}`}
                            onClick={() => setClaimTarget(item)}
                          >
                            <IconCheck /> Claim
                          </button>
                        )}
                        <button
                          type="button"
                          className="btn btn-sm btn-danger"
                          aria-label={`Delete history entry for ${item.name}`}
                          onClick={() => {
                            setDeleteTarget(item);
                            setDeleteFiles(false);
                          }}
                        >
                          <IconTrash /> Delete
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
        open={Boolean(detail)}
        title={detail ? `Job #${detail.job.id}: ${detail.job.name}` : 'Job Details'}
        onClose={() => setDetail(null)}
        maxWidth={780}
      >
        {detail && (
          <>
            <div className="grid-3">
              <div className="stat-card">
                <div className="stat-label">State</div>
                <div className="stat-value" style={{ fontSize: 16 }}>{detail.job.state}</div>
              </div>
              <div className="stat-card">
                <div className="stat-label">Total Size</div>
                <div className="stat-value tabular" style={{ fontSize: 16 }}>{formatBytes(detail.job.bytes)}</div>
              </div>
              <div className="stat-card">
                <div className="stat-label">Bytes Disposed</div>
                <div className="stat-value tabular" style={{ fontSize: 16 }}>{formatBytes(detail.job.disposed_bytes)}</div>
              </div>
            </div>
            {detail.job.reason && (
              <div className="alert alert-warn">
                <IconAlert />
                <span><strong>Reason:</strong> {detail.job.reason}</span>
              </div>
            )}
            <div>
              <h3 className="card-title" style={{ marginBottom: 8 }}>Attempts &amp; Stage Outcomes</h3>
              {(detail.attempts || []).map((att) => (
                <div key={att.id} className="stat-card" style={{ marginBottom: 8 }}>
                  <div style={{ display: 'flex', justifyContent: 'space-between', flexWrap: 'wrap', gap: 8 }}>
                    <strong>Attempt #{att.id} ({att.outcome || 'active'})</strong>
                    <span className="field-help tabular">
                      Started {formatTimestamp(att.started_at)}
                      {att.ended_at ? ` · Ended ${formatTimestamp(att.ended_at)}` : ''}
                    </span>
                  </div>
                  {att.cleanup_error && (
                    <div className="field-help" style={{ color: 'var(--status-danger-fg)', marginTop: 4 }}>
                      Cleanup error: {att.cleanup_error}
                    </div>
                  )}
                  {(att.stage_log || []).length > 0 && (
                    <ul style={{ margin: '8px 0 0', paddingLeft: 18 }}>
                      {(att.stage_log || []).map((st, idx) => (
                        <li key={idx} className="field-help" style={{ color: 'var(--text-primary)' }}>
                          <strong>{st.stage}:</strong> {st.message}{' '}
                          <span style={{ color: 'var(--text-muted)' }}>({formatTimestamp(st.time)})</span>
                        </li>
                      ))}
                    </ul>
                  )}
                </div>
              ))}
            </div>
            <div>
              <h3 className="card-title" style={{ marginBottom: 8 }}>Disposal Audit Log</h3>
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
            <div className="btn-row" style={{ justifyContent: 'flex-end' }}>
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
          <div style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
            <label className={`choice-card ${!deleteFiles ? 'selected' : ''}`}>
              <input
                type="radio"
                name="hist-delete-mode"
                checked={!deleteFiles}
                onChange={() => setDeleteFiles(false)}
              />
              <div>
                <strong>Hide history row only (del_files=0)</strong>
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
                <div>
                  <strong>Hide history row AND permanently delete published files (del_files=1)</strong>
                  <div className="field-help">
                    Authorizes identity-verified disposal of <span className="mono">{deleteTarget.storage}</span>.
                  </div>
                </div>
              </label>
            )}

            <div className="btn-row" style={{ justifyContent: 'flex-end', marginTop: 4 }}>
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
    </div>
  );
};
