import React from 'react';
import { DiskResponse, formatBytes, formatDuration } from '../api';
import { IconAlert, IconCheck } from '../icons';

interface Props {
  disk: DiskResponse | null;
}

export const DiskView: React.FC<Props> = ({ disk }) => {
  if (!disk) {
    return <div className="card empty-state" role="status">Loading disk report...</div>;
  }
  const rep = disk.report;
  const warnings = disk.warnings || [];
  const devices = Object.entries(rep.filesystems || {});

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Disk Report</h1>
          <p className="page-desc">
            Every retained byte under NZBduck roots, its owner, age, reason, and filesystem budget.
          </p>
        </div>
        <a className="btn btn-sm" href="/metrics" target="_blank" rel="noreferrer">
          Prometheus /metrics
        </a>
      </div>

      {warnings.length === 0 ? (
        <div className="alert alert-ok" role="status">
          <IconCheck />
          <span>No active disk, tool, cleanup, or queue warnings.</span>
        </div>
      ) : (
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
          {warnings.map((w, i) => (
            <div key={i} className={`alert ${w.level === 'ERROR' ? 'alert-error' : 'alert-warn'}`} role="alert">
              <IconAlert />
              <div>
                <strong>[{w.level}: {w.code}]</strong> {w.message}
              </div>
            </div>
          ))}
        </div>
      )}

      <div className="grid-3">
        <div className="stat-card">
          <div className="stat-label">Download Root Available</div>
          <div className="stat-value tabular">{formatBytes(rep.available)}</div>
          <div className="field-help tabular">Safety floor {formatBytes(rep.floor)}</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">Active Allocated / Reserved</div>
          <div className="stat-value tabular">{formatBytes(rep.allocated)}</div>
          <div className="field-help tabular">Future reserved {formatBytes(rep.reserved)}</div>
        </div>
        <div className="stat-card">
          <div className="stat-label">State Disk Available</div>
          <div className="stat-value tabular">{formatBytes(rep.state_available)}</div>
          <div className="field-help tabular">
            SQLite headroom {formatBytes(rep.state_headroom)}
            {rep.state_on_download_device ? ' (shared device)' : ' (separate device)'}
          </div>
        </div>
        <div className="stat-card">
          <div className="stat-label">Pending Cleanups / Unresolved</div>
          <div className="stat-value tabular">
            {rep.pending_cleanup || 0} / {rep.unresolved || 0}
          </div>
          <div className="field-help tabular">Unknown root entries: {(rep.unknown || []).length}</div>
        </div>
      </div>

      {devices.length > 0 && (
        <div className="card">
          <div className="card-header">
            <h2 className="card-title">Managed Filesystems</h2>
          </div>
          <div className="grid-2">
            {devices.map(([dev, fs]) => {
              const total = Math.max(1, fs.available + fs.allocated);
              const floorTotal = fs.floor + (fs.state_headroom || 0);
              const allocPct = Math.min(100, (fs.allocated / total) * 100);
              const resPct = Math.min(100 - allocPct, (fs.reserved / total) * 100);
              const floorPct = Math.min(100 - allocPct - resPct, (floorTotal / total) * 100);
              const freePct = Math.max(0, 100 - allocPct - resPct - floorPct);
              const admittable = Math.max(0, fs.available - fs.reserved - floorTotal);
              const ariaSummary = `Device ${dev}: Allocated ${formatBytes(fs.allocated)} (${allocPct.toFixed(1)}%), Reserved ${formatBytes(fs.reserved)} (${resPct.toFixed(1)}%), Safety floor ${formatBytes(floorTotal)} (${floorPct.toFixed(1)}%), Admittable free ${formatBytes(admittable)} (${freePct.toFixed(1)}%).`;
              return (
                <div key={dev} className="stat-card">
                  <div style={{ display: 'flex', justifyContent: 'space-between', gap: 8, flexWrap: 'wrap' }}>
                    <strong>Device <span className="mono">{dev}</span></strong>
                    <span className="tabular">{formatBytes(fs.available)} available</span>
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
                        title={`Future reserved: ${formatBytes(fs.reserved)} (${resPct.toFixed(1)}%)`}
                      />
                    )}
                    {floorPct > 0 && (
                      <div
                        className="disk-seg-floor"
                        style={{ width: `${floorPct}%` }}
                        title={`Safety floor${fs.state_headroom ? ' + state headroom' : ''}: ${formatBytes(floorTotal)} (${floorPct.toFixed(1)}%)`}
                      />
                    )}
                    {freePct > 0 && (
                      <div
                        className="disk-seg-free"
                        style={{ width: `${freePct}%` }}
                        title={`Admittable headroom: ${formatBytes(admittable)} (${freePct.toFixed(1)}%)`}
                      />
                    )}
                  </div>
                  <div className="disk-legend tabular" aria-label={`Device ${dev} legend`}>
                    <span className="disk-legend-item">
                      <span className="disk-swatch disk-seg-alloc" aria-hidden="true" />
                      <span>Allocated: {formatBytes(fs.allocated)} ({allocPct.toFixed(0)}%)</span>
                    </span>
                    <span className="disk-legend-item">
                      <span className="disk-swatch disk-seg-res" aria-hidden="true" />
                      <span>Reserved: {formatBytes(fs.reserved)} ({resPct.toFixed(0)}%)</span>
                    </span>
                    <span className="disk-legend-item">
                      <span className="disk-swatch disk-seg-floor" aria-hidden="true" />
                      <span>
                        Floor{fs.state_headroom ? ' + State' : ''}: {formatBytes(floorTotal)} ({floorPct.toFixed(0)}%)
                      </span>
                    </span>
                    <span className="disk-legend-item">
                      <span className="disk-swatch disk-seg-free" aria-hidden="true" />
                      <span>Admittable: {formatBytes(admittable)} ({freePct.toFixed(0)}%)</span>
                    </span>
                  </div>
                </div>
              );
            })}
          </div>
        </div>
      )}

      <div className="card">
        <div className="card-header">
          <h2 className="card-title">
            Download Root Workspaces ({rep.path ? <span className="mono">{rep.path}</span> : 'Unbound'})
          </h2>
        </div>
        {(rep.items || []).length === 0 ? (
          <p className="field-help">No active workspaces, partial downloads, or pending disposals in the download root.</p>
        ) : (
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th scope="col">Job / Attempt</th>
                  <th scope="col">State</th>
                  <th scope="col">Allocated</th>
                  <th scope="col">Reserved</th>
                  <th scope="col">Age</th>
                  <th scope="col">Reason / Cleanup</th>
                </tr>
              </thead>
              <tbody>
                {(rep.items || []).map((it) => (
                  <tr key={`${it.job}-${it.attempt}`}>
                    <td className="tabular">#{it.job} / attempt {it.attempt}</td>
                    <td><span className="badge badge-muted">{it.state}</span></td>
                    <td className="tabular">{formatBytes(it.allocated)}</td>
                    <td className="tabular">{formatBytes(it.reserved || 0)}</td>
                    <td className="tabular">{formatDuration(it.age_seconds)}</td>
                    <td>
                      <div>{it.reason || 'active'}</div>
                      {it.cleanup && (
                        <div className="field-error" style={{ marginTop: 2 }}>
                          Cleanup: {it.cleanup}
                        </div>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        {(rep.unknown || []).length > 0 && (
          <div className="alert alert-warn" role="alert" style={{ marginTop: 12 }}>
            <IconAlert />
            <div>
              <strong>Warning — Unknown paths in download root (left untouched):</strong>
              <ul style={{ margin: '4px 0 0', paddingLeft: 18 }}>
                {(rep.unknown || []).map((p) => (
                  <li key={p} className="mono">{p}</li>
                ))}
              </ul>
            </div>
          </div>
        )}
      </div>

      <div className="card">
        <div className="card-header">
          <h2 className="card-title">Category Completion Roots</h2>
        </div>
        {(rep.outputs || []).length === 0 ? (
          <p className="field-help">No category completion roots bound yet.</p>
        ) : (
          <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            {(rep.outputs || []).map((out) => (
              <div key={out.category} className="stat-card">
                <div style={{ display: 'flex', justifyContent: 'space-between', flexWrap: 'wrap', gap: 8 }}>
                  <div>
                    <strong>{out.category}</strong> · <span className="mono">{out.path}</span>
                  </div>
                  <div className="field-help tabular">
                    Available {formatBytes(out.available)} · Allocated {formatBytes(out.allocated)} · Reserved {formatBytes(out.reserved)}
                  </div>
                </div>
                {out.warning && (
                  <div className="alert alert-error" role="alert" style={{ marginTop: 8 }}>
                    <IconAlert />
                    <span><strong>Error:</strong> {out.warning}</span>
                  </div>
                )}
                {(out.items || []).length > 0 ? (
                  <div className="table-wrap" style={{ marginTop: 8 }}>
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
                              <td className="tabular">#{it.job}</td>
                              <td>
                                <span className={isWarn ? 'badge badge-amber' : 'badge badge-green'}>
                                  {isWarn ? <IconAlert size={13} /> : <IconCheck size={13} />}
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
                ) : (
                  <div className="field-help" style={{ marginTop: 6 }}>No unclaimed completed items.</div>
                )}
                {(out.unknown || []).length > 0 && (
                  <div className="alert alert-warn" role="alert" style={{ marginTop: 8 }}>
                    <IconAlert />
                    <div>
                      <strong>Warning — Unknown paths (left untouched):</strong>{' '}
                      <span className="mono">{(out.unknown || []).join(', ')}</span>
                    </div>
                  </div>
                )}
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  );
};
