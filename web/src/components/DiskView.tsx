import React, { useMemo, useState } from 'react';
import {
  apiFetch,
  CategoryView,
  DiskReport,
  DiskResponse,
  FilesystemInfo,
  formatBytes,
  formatDuration,
  SystemWarning,
} from '../api';
import { IconAlert, IconCheck, IconCopy, IconExternal } from '../icons';
import { ConfirmDialog } from './Modal';

interface Props {
  disk: DiskResponse | null;
  categories: CategoryView[];
  onRefresh: () => void;
  onNotify: (msg: string, isError?: boolean) => void;
}

function deriveMountLabel(paths: string[]): string {
  const clean = paths.filter(Boolean);
  if (clean.length === 0) return 'Filesystem';

  for (const p of clean) {
    const parts = p.split('/').filter(Boolean);
    if (parts[0] === 'mnt' && parts[1]) return parts[1];
    if (parts[0] === 'Volumes' && parts[1]) return parts[1];
    if (parts[0] === 'media' && parts[2]) return parts[2];
    if (parts[0] === 'media' && parts[1]) return parts[1];
    if (parts[0] === 'run' && parts[1] === 'media' && parts[3]) return parts[3];
  }

  const split = clean.map((p) => p.split('/').filter(Boolean));
  const common: string[] = [];
  for (let i = 0; i < Math.min(2, split[0].length); i++) {
    const seg = split[0][i];
    if (split.every((s) => s[i] === seg)) common.push(seg);
    else break;
  }
  if (common.length > 0) return `/${common.join('/')}`;
  const first = split[0];
  return first.length >= 2 ? `/${first[0]}/${first[1]}` : `/${first[0] || ''}`;
}

interface DescribedFS {
  dev: string;
  fs: FilesystemInfo;
  title: string;
  roles: string;
}

function describeFilesystems(rep: DiskReport): DescribedFS[] {
  const entries = Object.entries(rep.filesystems || {});
  if (entries.length === 0) return [];

  const outputsByDev = new Map<string, typeof rep.outputs>();
  for (const out of rep.outputs || []) {
    const list = outputsByDev.get(out.device) || [];
    list.push(out);
    outputsByDev.set(out.device, list);
  }

  let workDev = '';
  for (const [dev, fs] of entries) {
    if (fs.floor === rep.floor && fs.available === rep.available && fs.reserved === rep.reserved) {
      workDev = dev;
      break;
    }
  }
  if (!workDev) {
    const firstWithFloor = entries.find(([, fs]) => fs.floor > 0);
    workDev = firstWithFloor ? firstWithFloor[0] : entries[0][0];
  }

  return entries.map(([dev, fs]) => {
    const outs = outputsByDev.get(dev) || [];
    const paths: string[] = [];
    const roleParts: string[] = [];

    if (dev === workDev && rep.path) {
      paths.push(rep.path);
      roleParts.push('work');
    }
    for (const o of outs) {
      paths.push(o.path);
      if (o.work_path) {
        paths.push(o.work_path);
        roleParts.push(`${o.category} (work + complete)`);
      } else {
        roleParts.push(o.category);
      }
    }

    const isStateOnly = roleParts.length === 0 && Boolean(fs.state_headroom);
    if (isStateOnly) {
      roleParts.push('state database');
    } else if (fs.state_headroom && !rep.state_on_download_device) {
      roleParts.push('state');
    }

    const title = isStateOnly ? 'State Volume' : deriveMountLabel(paths);
    const roles = roleParts.length > 0 ? roleParts.join(', ') : 'managed volume';
    return { dev, fs, title, roles };
  });
}

export const DiskView: React.FC<Props> = ({ disk, categories, onRefresh, onNotify }) => {
  const [copiedPath, setCopiedPath] = useState<string>('');
  const [leftovers, setLeftovers] = useState<SystemWarning | null>(null);
  const [busyKey, setBusyKey] = useState('');

  const act = async (key: string, fn: () => Promise<unknown>, ok: string) => {
    setBusyKey(key);
    try {
      await fn();
      onNotify(ok);
      onRefresh();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Request failed', true);
    } finally {
      setBusyKey('');
    }
  };

  const catMap = useMemo(() => {
    const map = new Map<string, CategoryView>();
    for (const c of categories) map.set(c.name, c);
    return map;
  }, [categories]);

  const copyPath = async (p: string) => {
    try {
      await navigator.clipboard?.writeText(p);
      setCopiedPath(p);
      window.setTimeout(() => setCopiedPath((cur) => (cur === p ? '' : cur)), 2000);
      onNotify('Copied path to clipboard');
    } catch {
      onNotify('Could not access clipboard', true);
    }
  };

  if (!disk) {
    return <div className="card empty-state" role="status">Loading disk report...</div>;
  }

  const rep = disk.report;
  const warnings = disk.warnings || [];
  const described = describeFilesystems(rep);

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 20 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Disk Report</h1>
          <p className="page-desc">
            Space leases, safety floors, and tracked roots grouped by physical volume.
          </p>
        </div>
        <a className="btn btn-sm" href="/metrics" target="_blank" rel="noreferrer">
          <IconExternal size={14} /> Prometheus /metrics
        </a>
      </div>

      {warnings.length > 0 ? (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          {warnings.map((w) => (
            <div key={w.key} className={`alert ${w.level === 'ERROR' ? 'alert-error' : 'alert-warn'}`} role="alert">
              <IconAlert />
              <div className="warning-body">
                <strong>{w.title || (w.level === 'ERROR' ? 'Problem' : 'Warning')}</strong>
                <span>{w.message}</span>
                <div className="btn-row">
                  {w.code === 'unclaimed_threshold' && w.job ? (
                    <button type="button" className="btn btn-xs" disabled={busyKey !== ''} onClick={() => setLeftovers(w)}>
                      Delete leftovers
                    </button>
                  ) : null}
                  <button
                    type="button"
                    className="btn btn-xs btn-ghost"
                    disabled={busyKey !== ''}
                    aria-label={`Dismiss: ${w.title || w.message}`}
                    onClick={() =>
                      act(w.key, () => apiFetch(`/api/v1/warnings/${w.key}/dismiss`, { method: 'POST' }), 'Dismissed. It shows again if the problem changes or comes back.')
                    }
                  >
                    Dismiss
                  </button>
                </div>
              </div>
            </div>
          ))}
        </div>
      ) : (
        <div className="alert alert-ok" role="status">
          <IconCheck />
          <span>All bound volumes, tools, cleanups, and roots are healthy.</span>
        </div>
      )}

      {/* M3 Physical Volume Cards — Concept 1 3-column layout */}
      {described.length > 0 && (
        <div className="grid-3">
          {described.map(({ dev, fs, title, roles }) => {
            const total = Math.max(1, fs.available + fs.allocated);
            const floorTotal = fs.floor + (fs.state_headroom || 0);
            const allocPct = Math.min(100, (fs.allocated / total) * 100);
            const resPct = Math.min(100 - allocPct, (fs.reserved / total) * 100);
            const floorPct = Math.min(100 - allocPct - resPct, (floorTotal / total) * 100);
            const freePct = Math.max(0, 100 - allocPct - resPct - floorPct);
            const admittable = Math.max(0, fs.available - fs.reserved - floorTotal);
            const ariaSummary = `${title} (${roles}): Allocated ${formatBytes(fs.allocated)} (${allocPct.toFixed(1)}%), Reserved ${formatBytes(fs.reserved)} (${resPct.toFixed(1)}%), Floor ${formatBytes(floorTotal)} (${floorPct.toFixed(1)}%), Admittable ${formatBytes(admittable)} (${freePct.toFixed(1)}%).`;

            return (
              <section key={dev} className="fs-tile">
                <div className="fs-tile-head">
                  <div style={{ minWidth: 0 }}>
                    <div className="fs-title">{title}</div>
                    <div className="fs-roles">{roles}</div>
                  </div>
                  <div style={{ textAlign: 'right', flexShrink: 0 }} className="mono tabular">
                    <div style={{ fontSize: 20, fontWeight: 700, color: 'var(--status-completed)', lineHeight: 1.1 }}>
                      {formatBytes(admittable)}
                    </div>
                    <div style={{ fontSize: 11, color: 'var(--text-muted)', marginTop: 2 }}>
                      of {formatBytes(fs.available)}
                    </div>
                  </div>
                </div>

                <div className="disk-bar" role="img" aria-label={ariaSummary}>
                  {allocPct > 0 && (
                    <div
                      className="disk-seg-alloc"
                      style={{ width: `${allocPct}%` }}
                      title={`Allocated: ${formatBytes(fs.allocated)} (${allocPct.toFixed(1)}%)`}
                    />
                  )}
                  {resPct > 0 && (
                    <div
                      className="disk-seg-res"
                      style={{ width: `${resPct}%` }}
                      title={`Reserved: ${formatBytes(fs.reserved)} (${resPct.toFixed(1)}%)`}
                    />
                  )}
                  {floorPct > 0 && (
                    <div
                      className="disk-seg-floor"
                      style={{ width: `${floorPct}%` }}
                      title={`Floor${fs.state_headroom ? ' + State' : ''}: ${formatBytes(floorTotal)} (${floorPct.toFixed(1)}%)`}
                    />
                  )}
                  {freePct > 0 && (
                    <div
                      className="disk-seg-free"
                      style={{ width: `${freePct}%` }}
                      title={`Admittable: ${formatBytes(admittable)} (${freePct.toFixed(1)}%)`}
                    />
                  )}
                </div>

                <div className="disk-legend mono tabular">
                  <span className="disk-legend-item">
                    <span className="disk-swatch disk-seg-alloc" aria-hidden="true" />
                    <span>Alloc {formatBytes(fs.allocated)}</span>
                  </span>
                  <span className="disk-legend-item">
                    <span className="disk-swatch disk-seg-res" aria-hidden="true" />
                    <span>Resv {formatBytes(fs.reserved)}</span>
                  </span>
                  <span className="disk-legend-item">
                    <span className="disk-swatch disk-seg-floor" aria-hidden="true" />
                    <span>Floor {formatBytes(floorTotal)}</span>
                  </span>
                  <span className="disk-legend-item">
                    <span className="disk-swatch disk-seg-free" aria-hidden="true" />
                    <span>dev {dev}</span>
                  </span>
                </div>
              </section>
            );
          })}
        </div>
      )}

      {/* Summary Metrics Strip */}
      <div className="grid-4">
        <div className="stat-card-surface">
          <div className="stat-label">Download Root Free</div>
          <div className="stat-value tabular">{formatBytes(rep.available)}</div>
          <div className="field-help tabular">Safety floor {formatBytes(rep.floor)}</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Allocated / Reserved</div>
          <div className="stat-value tabular">{formatBytes(rep.allocated)}</div>
          <div className="field-help tabular">Future reserved {formatBytes(rep.reserved)}</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">State Disk</div>
          <div className="stat-value tabular">{formatBytes(rep.state_available)}</div>
          <div className="field-help tabular">
            SQLite headroom {formatBytes(rep.state_headroom)}
            {rep.state_on_download_device ? ' · shared' : ' · separate'}
          </div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Cleanups / Unresolved</div>
          <div className="stat-value tabular">
            {rep.pending_cleanup || 0} / {rep.unresolved || 0}
          </div>
          <div className="field-help tabular">Unknown entries: {(rep.unknown || []).length}</div>
        </div>
      </div>

      {/* Unified M3 Workspaces List Surface */}
      <section className="list-surface">
        <div className="list-surface-head">
          <div>
            <h2 className="card-title" style={{ fontSize: 14.5 }}>Active Workspaces</h2>
            <p className="card-subtitle mono">{rep.path || 'Unbound'}</p>
          </div>
        </div>

        {(rep.items || []).length === 0 ? (
          <div className="list-row">
            <span className="field-help">No active workspaces, partial downloads, or pending disposals in the download root.</span>
          </div>
        ) : (
          (rep.items || []).map((it) => (
            <div key={`${it.job}-${it.attempt}`} className="list-row">
              <div className="queue-row-top">
                <div>
                  <div className="queue-row-title mono">#{it.job} · attempt {it.attempt}</div>
                  <div className="queue-row-sub">
                    {it.reason || 'active'} · age {formatDuration(it.age_seconds)}
                  </div>
                  {it.cleanup && (
                    <div className="field-error" style={{ marginTop: 4 }}>Cleanup: {it.cleanup}</div>
                  )}
                </div>
                <div style={{ display: 'flex', alignItems: 'center', gap: 12, flexWrap: 'wrap' }}>
                  <span className={it.state === 'held' ? 'badge badge-amber' : 'badge badge-sky'}>
                    {it.state}
                  </span>
                  <span className="mono tabular" style={{ fontSize: 13 }}>
                    {formatBytes(it.allocated)} alloc · {formatBytes(it.reserved || 0)} resv
                  </span>
                </div>
              </div>
            </div>
          ))
        )}

        {(rep.unknown || []).length > 0 && (
          <div className="list-row">
            <div className="alert alert-warn" role="alert">
              <IconAlert />
              <div style={{ flex: 1, minWidth: 0 }}>
                <strong>Unknown paths in download root (left untouched)</strong>
                <div className="unknown-path-list">
                  {(rep.unknown || []).map((p) => {
                    const fullPath = rep.path && !p.startsWith('/') ? `${rep.path}/${p}` : p;
                    return (
                      <div key={p} className="unknown-path-row">
                        <span className="mono">{fullPath}</span>
                        <button
                          type="button"
                          className="btn btn-xs"
                          aria-label={`Copy path ${fullPath}`}
                          onClick={() => copyPath(fullPath)}
                        >
                          {copiedPath === fullPath ? <><IconCheck size={12} /> Copied</> : <><IconCopy size={12} /> Copy</>}
                        </button>
                      </div>
                    );
                  })}
                </div>
              </div>
            </div>
          </div>
        )}
      </section>

      {/* Unified M3 Category Roots List Surface */}
      <section className="list-surface">
        <div className="list-surface-head">
          <div>
            <h2 className="card-title" style={{ fontSize: 14.5 }}>Category Roots</h2>
            <p className="card-subtitle">Bound output, staging, and per-category work paths.</p>
          </div>
        </div>

        {(rep.outputs || []).length === 0 ? (
          <div className="list-row">
            <span className="field-help">No category completion roots bound yet.</span>
          </div>
        ) : (
          (rep.outputs || []).map((out) => {
            const catInfo = catMap.get(out.category);
            const stagePath = catInfo?.stage_path;
            const workPath = out.work_path || catInfo?.work_path;

            return (
              <div key={out.category} className="list-row">
                <div className="queue-row-top">
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 5, minWidth: 0 }}>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                      <strong style={{ fontSize: 15 }}>{out.category}</strong>
                      <span className="badge badge-muted mono">{deriveMountLabel([out.path])}</span>
                      {workPath && <span className="badge badge-violet">Per-category Work</span>}
                      {!workPath && stagePath && <span className="badge badge-sky">Cross-drive Stage</span>}
                    </div>
                    <div className="routing-paths">
                      <div className="routing-path-row">
                        <span className="routing-path-label">Output</span>
                        <span>{out.path}</span>
                      </div>
                      {stagePath && (
                        <div className="routing-path-row">
                          <span className="routing-path-label">Staging</span>
                          <span>{stagePath}</span>
                        </div>
                      )}
                      {workPath && (
                        <div className="routing-path-row">
                          <span className="routing-path-label">Work</span>
                          <span>{workPath}</span>
                        </div>
                      )}
                    </div>
                  </div>
                  <div className="field-help mono tabular">
                    Avail {formatBytes(out.available)} · Alloc {formatBytes(out.allocated)} · Resv {formatBytes(out.reserved)}
                  </div>
                </div>

                {out.warning && (
                  <div className="alert alert-error" role="alert">
                    <IconAlert />
                    <span><strong>Error:</strong> {out.warning}</span>
                  </div>
                )}

                {(out.items || []).length > 0 && (
                  <div className="table-wrap">
                    <table>
                      <thead>
                        <tr>
                          <th scope="col">Job</th>
                          <th scope="col">State</th>
                          <th scope="col">Allocated</th>
                          <th scope="col">Age</th>
                          <th scope="col">Reason / Status</th>
                        </tr>
                      </thead>
                      <tbody>
                        {(out.items || []).map((it) => {
                          const isWarn = Boolean(it.reason?.startsWith('warning:'));
                          return (
                            <tr key={`${out.category}-${it.job}-${it.attempt}`}>
                              <td className="tabular mono">#{it.job}</td>
                              <td>
                                <span className={isWarn ? 'badge badge-amber' : 'badge badge-green'}>
                                  {isWarn ? <IconAlert size={12} /> : <IconCheck size={12} />}
                                  {isWarn ? `${it.state} (warning)` : it.state}
                                </span>
                              </td>
                              <td className="tabular">{formatBytes(it.allocated)}</td>
                              <td className="tabular">{formatDuration(it.age_seconds)}</td>
                              <td>
                                <div>{it.reason || 'completed'}</div>
                                {it.cleanup && (
                                  <div className="field-error" style={{ marginTop: 2 }}>
                                    Cleanup: {it.cleanup}
                                  </div>
                                )}
                              </td>
                            </tr>
                          );
                        })}
                      </tbody>
                    </table>
                  </div>
                )}

                {(out.unknown || []).length > 0 && (
                  <div className="alert alert-warn" role="alert">
                    <IconAlert />
                    <div style={{ flex: 1, minWidth: 0 }}>
                      <strong>Unknown paths in {out.category} root (left untouched)</strong>
                      <div className="unknown-path-list">
                        {(out.unknown || []).map((p) => (
                          <div key={p} className="unknown-path-row">
                            <span className="mono">{p}</span>
                            <button
                              type="button"
                              className="btn btn-xs"
                              aria-label={`Copy path ${p}`}
                              onClick={() => copyPath(p)}
                            >
                              {copiedPath === p ? <><IconCheck size={12} /> Copied</> : <><IconCopy size={12} /> Copy</>}
                            </button>
                          </div>
                        ))}
                      </div>
                    </div>
                  </div>
                )}
              </div>
            );
          })
        )}
      </section>

      <ConfirmDialog
        open={leftovers !== null}
        title={`Delete leftovers of job #${leftovers?.job ?? ''}?`}
        description="This marks the job as picked up and deletes the files NZBduck left in the category folder. Anything your importer already moved or copied elsewhere stays where it is."
        confirmLabel="Delete leftovers"
        busy={busyKey !== ''}
        onCancel={() => setLeftovers(null)}
        onConfirm={() => {
          const w = leftovers;
          if (!w) return;
          act(w.key, () => apiFetch(`/api/v1/history/${w.job}/claim`, { method: 'POST' }), `Deleting leftovers of job #${w.job}`).then(() =>
            setLeftovers(null),
          );
        }}
      />
    </div>
  );
};
