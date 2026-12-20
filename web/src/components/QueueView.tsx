import React, { useEffect, useRef, useState } from 'react';
import {
  apiFetch,
  CategoryView,
  DiskResponse,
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
  IconCheck,
  IconDisk,
  IconFolder,
  IconGauge,
  IconGlobe,
  IconInfo,
  IconLock,
  IconPause,
  IconPlay,
  IconTrash,
  IconUpload,
} from '../icons';
import { BrandIcon } from './Brand';
import { ConfirmDialog, ErrorSummary, FormFieldError, Modal } from './Modal';
import { QueueInspector } from './QueueInspector';
import { explainJob } from '../explain';
import { Sparkline } from './Sparkline';

interface Props {
  queue: QueueResponse | null;
  speedHistory: number[];
  categories: CategoryView[];
  disk: DiskResponse | null;
  liveUpdates: boolean;
  lastUpdated: string;
  addSignal: number;
  onToggleLive: () => void;
  onOpenDisk: () => void;
  onRefresh: () => void;
  onNotify: (msg: string, isError?: boolean) => void;
}

function stateKind(state: string): 'downloading' | 'postproc' | 'held' | 'waiting' {
  switch (state) {
    case 'downloading':
    case 'checking':
      return 'downloading';
    case 'verifying':
    case 'repairing':
    case 'extracting':
    case 'publishing':
      return 'postproc';
    case 'held':
    case 'discarding':
      return 'held';
    default:
      return 'waiting';
  }
}

function stateBadge(state: string) {
  switch (stateKind(state)) {
    case 'downloading':
      return 'badge badge-sky';
    case 'postproc':
      return 'badge badge-violet';
    case 'held':
      return 'badge badge-amber';
    default:
      return 'badge badge-muted';
  }
}

function splitSpeed(bps: number): { num: string; unit: string } {
  const formatted = formatSpeed(bps);
  const idx = formatted.indexOf(' ');
  if (idx < 0) return { num: formatted, unit: '' };
  return { num: formatted.slice(0, idx), unit: formatted.slice(idx + 1) };
}

function shortVolume(path?: string): string {
  if (!path) return 'download root';
  const parts = path.split('/').filter(Boolean);
  if (parts[0] === 'mnt' && parts[1]) return parts[1];
  if (parts[0] === 'media' && parts[2]) return parts[2];
  if (parts[0] === 'media' && parts[1]) return parts[1];
  if (parts.length >= 2) return `/${parts[0]}/${parts[1]}`;
  return path;
}

export const QueueView: React.FC<Props> = ({
  queue,
  speedHistory,
  categories,
  disk,
  liveUpdates,
  lastUpdated,
  addSignal,
  onToggleLive,
  onOpenDisk,
  onRefresh,
  onNotify,
}) => {
  const [showAdd, setShowAdd] = useState(false);
  const [addMode, setAddMode] = useState<'file' | 'url'>('file');
  const [nzbFile, setNzbFile] = useState<File | null>(null);
  const [nzbUrl, setNzbUrl] = useState('');
  const [addCat, setAddCat] = useState('default');
  const [addPrio, setAddPrio] = useState('0');
  const [addPw, setAddPw] = useState('');
  const [addErrors, setAddErrors] = useState<FormFieldError[]>([]);
  const [busy, setBusy] = useState(false);

  const [dragging, setDragging] = useState(false);
  const dragDepth = useRef(0);
  const prevAddSignal = useRef(addSignal);

  const [inlinePw, setInlinePw] = useState<Record<number, string>>({});
  const [showInlinePw, setShowInlinePw] = useState<Record<number, boolean>>({});
  const [discardTarget, setDiscardTarget] = useState<QueueItem | null>(null);
  const [inspectId, setInspectId] = useState<number | null>(null);
  const [selected, setSelected] = useState<Set<number>>(new Set());
  const [batchDiscard, setBatchDiscard] = useState(false);
  const [batchBusy, setBatchBusy] = useState(false);
  const [discardBusy, setDiscardBusy] = useState(false);
  const addSummaryRef = useRef<HTMLDivElement>(null);
  const [showSpeedPop, setShowSpeedPop] = useState(false);
  const [speedMaxMB, setSpeedMaxMB] = useState('0');
  const [speedPct, setSpeedPct] = useState(100);
  const [speedBusy, setSpeedBusy] = useState(false);
  const speedPopRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!showSpeedPop) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setShowSpeedPop(false);
    };
    const onDown = (e: MouseEvent) => {
      if (speedPopRef.current && !speedPopRef.current.contains(e.target as Node)) {
        setShowSpeedPop(false);
      }
    };
    document.addEventListener('keydown', onKey);
    document.addEventListener('mousedown', onDown);
    return () => {
      document.removeEventListener('keydown', onKey);
      document.removeEventListener('mousedown', onDown);
    };
  }, [showSpeedPop]);

  useEffect(() => {
    if (addSignal > prevAddSignal.current) {
      prevAddSignal.current = addSignal;
      setAddMode('file');
      setAddErrors([]);
      setShowAdd(true);
    }
  }, [addSignal]);

  const items = queue?.items || [];
  const boundCatSet = new Set(categories.filter((c) => c.bound).map((c) => c.name));
  const boundCats = categories.filter((c) => c.bound || c.name === 'default').map((c) => c.name);
  const catOptions = boundCats.length > 0 ? boundCats : ['default'];

  // Selection follows the live queue: finished or discarded jobs drop out.
  const liveIds = new Set((queue?.items || []).map((i) => i.id));
  const chosen = [...selected].filter((id) => liveIds.has(id));
  const toggleSelect = (id: number) =>
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });

  // runBatch applies one request per selected job and reports how many failed.
  const runBatch = async (label: string, request: (id: number) => Promise<unknown>) => {
    setBatchBusy(true);
    let failed = 0;
    for (const id of chosen) {
      try {
        await request(id);
      } catch {
        failed++;
      }
    }
    setBatchBusy(false);
    onNotify(
      failed > 0
        ? `${label}: ${chosen.length - failed} done, ${failed} could not change`
        : `${label}: ${chosen.length} ${chosen.length === 1 ? 'job' : 'jobs'}`,
      failed > 0,
    );
    onRefresh();
  };

  // Window-wide drag-and-drop for .nzb files
  useEffect(() => {
    const hasFiles = (e: DragEvent) =>
      Array.from(e.dataTransfer?.types || []).includes('Files');

    const onDragEnter = (e: DragEvent) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      dragDepth.current += 1;
      setDragging(true);
    };
    const onDragOver = (e: DragEvent) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
    };
    const onDragLeave = (e: DragEvent) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      dragDepth.current = Math.max(0, dragDepth.current - 1);
      if (dragDepth.current === 0) setDragging(false);
    };
    const onDrop = (e: DragEvent) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      dragDepth.current = 0;
      setDragging(false);
      const dropped = e.dataTransfer?.files?.[0];
      if (!dropped) return;
      setAddMode('file');
      setNzbFile(dropped);
      setAddErrors([]);
      setShowAdd(true);
    };

    window.addEventListener('dragenter', onDragEnter);
    window.addEventListener('dragover', onDragOver);
    window.addEventListener('dragleave', onDragLeave);
    window.addEventListener('drop', onDrop);
    return () => {
      window.removeEventListener('dragenter', onDragEnter);
      window.removeEventListener('dragover', onDragOver);
      window.removeEventListener('dragleave', onDragLeave);
      window.removeEventListener('drop', onDrop);
    };
  }, []);

  const openAddModal = (mode: 'file' | 'url') => {
    setAddMode(mode);
    setAddErrors([]);
    setShowAdd(true);
  };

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

  const maxRate = queue?.rate_limit_bytes || 0;
  const ratePct = queue?.rate_limit_percent ?? (maxRate > 0 ? 100 : 0);
  const effectiveRate = queue?.effective_rate_limit_bytes ?? (maxRate > 0 && ratePct > 0 ? Math.round((maxRate * ratePct) / 100) : 0);
  const endAction = queue?.end_of_queue_action || 'none';

  const toggleSpeedPopover = () => {
    if (!showSpeedPop) {
      const mb = maxRate > 0 ? maxRate / (1024 * 1024) : 0;
      setSpeedMaxMB(mb > 0 ? String(Number(mb.toFixed(2))) : '0');
      setSpeedPct(maxRate > 0 ? ratePct : 100);
    }
    setShowSpeedPop((v) => !v);
  };

  const applySpeedLimit = async (payload: { bytes_per_sec?: number; percent?: number }, msg: string) => {
    setSpeedBusy(true);
    try {
      await apiFetch('/api/v1/queue/speedlimit', {
        method: 'POST',
        body: JSON.stringify(payload),
      });
      onNotify(msg);
      setShowSpeedPop(false);
      onRefresh();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed to update speed limit', true);
    } finally {
      setSpeedBusy(false);
    }
  };

  const submitSpeedPopover = (e: React.FormEvent) => {
    e.preventDefault();
    const mb = parseFloat(speedMaxMB);
    if (!Number.isFinite(mb) || mb < 0) {
      onNotify('Enter 0 (unlimited) or a positive MiB/s limit.', true);
      return;
    }
    const bps = Math.round(mb * 1024 * 1024);
    if (bps <= 0) {
      applySpeedLimit({ bytes_per_sec: 0, percent: 0 }, 'Speed limit removed (unlimited)');
      return;
    }
    const pct = Math.max(0, Math.min(100, Math.round(speedPct)));
    const eff = pct > 0 ? Math.round((bps * pct) / 100) : 0;
    applySpeedLimit(
      { bytes_per_sec: bps, percent: pct },
      eff > 0 ? `Speed cap set to ${formatSpeed(eff)} (${pct}%)` : 'Speed limit temporarily uncapped (0%)',
    );
  };

  const updateEndAction = async (nextAction: 'none' | 'pause_queue' | 'notify') => {
    const labels = {
      none: 'End-of-queue action cleared',
      pause_queue: 'Queue will pause when empty',
      notify: 'Will send a one-shot notification when queue empties',
    };
    await action(
      () =>
        apiFetch('/api/v1/queue/end-action', {
          method: 'PUT',
          body: JSON.stringify({ action: nextAction }),
        }),
      labels[nextAction],
    );
  };
  const speed = queue?.speed_bytes_per_sec || 0;
  const speedParts = splitSpeed(speed);
  const totalRemaining = items.reduce((acc, it) => acc + Math.max(0, it.remaining_bytes || 0), 0);
  const totalEta = speed > 0 && totalRemaining > 0 ? Math.round(totalRemaining / speed) : 0;
  const warnCount = (disk?.warnings || []).length;
  const boundCount = categories.filter((c) => c.bound).length;

  const lowSpace = Boolean(disk?.low_space_paused);
  // Jobs that download before each waiting job, in dispatch order.
  const aheadOf = new Map<number, number>();
  {
    let ahead = 0;
    for (const it of items) {
      if (it.state === 'waiting') aheadOf.set(it.id, ahead);
      if (['waiting', 'checking', 'downloading'].includes(it.state)) ahead++;
    }
  }

  const downloadingItem =
    items.find((i) => i.id === queue?.active_job && stateKind(i.state) === 'downloading') ||
    items.find((i) => stateKind(i.state) === 'downloading');
  const postProcItem =
    items.find((i) => i.id === queue?.post_job && stateKind(i.state) === 'postproc') ||
    items.find((i) => stateKind(i.state) === 'postproc');

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 20 }}>
      {dragging && (
        <div className="drop-overlay" role="status" aria-live="polite">
          <div className="drop-overlay-box">
            <BrandIcon size={56} />
            <h2 className="empty-hero-title">Drop .nzb file to add to queue</h2>
            <p className="empty-hero-desc">
              Release anywhere to open the Add NZB dialog pre-loaded with your file.
            </p>
          </div>
        </div>
      )}

      {/* Calm M3 Page Header — Single Authoritative Control Strip */}
      <div className="page-header">
        <div>
          <h1 className="page-title">Download Queue</h1>
          <p className="page-desc tabular">
            {liveUpdates ? 'Live telemetry' : 'Polling paused'}
            {disk ? ` · ${formatBytes(disk.report.available)} free on ${shortVolume(disk.report.path)}` : ''}
            {lastUpdated ? ` · ${lastUpdated}` : ''}
          </p>
        </div>

        <div className="btn-row">
          {warnCount > 0 && (
            <button
              type="button"
              className="btn btn-sm btn-warn"
              onClick={onOpenDisk}
            >
              <IconAlert size={14} />
              <span>{warnCount} Disk {warnCount === 1 ? 'Notice' : 'Notices'}</span>
            </button>
          )}

          <button
            type="button"
            className="btn btn-sm btn-ghost"
            aria-pressed={!liveUpdates}
            title={lastUpdated ? `Last updated ${lastUpdated}` : 'Toggle live polling'}
            onClick={onToggleLive}
          >
            <span className={`live-dot ${liveUpdates ? '' : 'paused'}`} aria-hidden="true" />
            <span>{liveUpdates ? 'Live' : 'Paused'}</span>
          </button>

          {/* M3 Segmented Queue Control */}
          <div className="m3-seg" role="group" aria-label="Queue playback controls">
            <button
              type="button"
              className={`m3-seg-btn ${!queue?.paused ? 'active' : ''}`}
              aria-pressed={!queue?.paused}
              onClick={() => action(() => apiFetch('/api/v1/queue/resume', { method: 'POST' }), 'Queue resumed')}
            >
              Running
            </button>
            <button
              type="button"
              className={`m3-seg-btn ${queue?.paused && !queue?.pause_until ? 'active' : ''}`}
              aria-pressed={Boolean(queue?.paused && !queue?.pause_until)}
              onClick={() => action(() => apiFetch('/api/v1/queue/pause', { method: 'POST', body: '{}' }), 'Queue paused')}
            >
              Pause All
            </button>
            <button
              type="button"
              className={`m3-seg-btn ${Boolean(queue?.paused && queue?.pause_until) ? 'active' : ''}`}
              aria-pressed={Boolean(queue?.paused && queue?.pause_until)}
              onClick={() =>
                action(
                  () => apiFetch('/api/v1/queue/pause', { method: 'POST', body: JSON.stringify({ minutes: 30 }) }),
                  'Queue paused for 30 minutes',
                )
              }
            >
              30m
            </button>
            <button
              type="button"
              className={`m3-seg-btn ${queue?.paused_pp ? 'active' : ''}`}
              aria-pressed={Boolean(queue?.paused_pp)}
              onClick={() =>
                action(
                  () =>
                    apiFetch(queue?.paused_pp ? '/api/v1/queue/resume-pp' : '/api/v1/queue/pause-pp', {
                      method: 'POST',
                    }),
                  queue?.paused_pp ? 'Post-processing resumed' : 'Post-processing paused',
                )
              }
            >
              {queue?.paused_pp ? 'PP Paused' : 'Pause PP'}
            </button>
          </div>
        </div>
      </div>

      {/* M3 Tonal Telemetry Hero — Zero Borders, Frameless Sparkline */}
      <section className="m3-hero" aria-label="Live throughput telemetry">
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8, minWidth: 0 }}>
          <div className="section-kicker">
            {queue?.paused
              ? `Queue paused${queue.pause_until ? ` until ${formatTimestamp(queue.pause_until)}` : ''}`
              : 'Active Throughput'}
          </div>
          <div className="m3-speed-display tabular">
            <span>{speedParts.num}</span>
            <span className="m3-speed-unit">{speedParts.unit}</span>
          </div>
          <div className="field-help tabular" style={{ color: 'var(--text-secondary)', fontSize: 13 }}>
            {items.length} {items.length === 1 ? 'job' : 'jobs'} · {formatBytes(totalRemaining)} remaining
            {totalEta > 0 ? ` · ETA ${formatDuration(totalEta)}` : ''}
          </div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', marginTop: 2 }}>
            <div className="speed-popover-wrap" ref={speedPopRef}>
              <button
                type="button"
                className={`speed-pill-btn tabular ${effectiveRate > 0 ? 'active' : ''}`}
                aria-expanded={showSpeedPop}
                aria-haspopup="dialog"
                aria-label="Configure download speed limit"
                onClick={toggleSpeedPopover}
              >
                <IconGauge size={14} />
                <span>
                  {effectiveRate > 0
                    ? `Cap: ${formatSpeed(effectiveRate)}${ratePct > 0 && ratePct < 100 ? ` (${ratePct}%)` : ''}`
                    : 'Cap: Unlimited'}
                </span>
              </button>

              {showSpeedPop && (
                <form
                  className="speed-popover"
                  role="dialog"
                  aria-label="Speed limit controls"
                  onSubmit={submitSpeedPopover}
                >
                  <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                    <strong style={{ fontSize: 13.5 }}>Live Bandwidth Cap</strong>
                    <span className="field-help tabular" style={{ fontSize: 11.5 }}>
                      Applies immediately
                    </span>
                  </div>

                  {maxRate > 0 && (
                    <div className="notif-chip-row" aria-label="Quick percentage presets">
                      {[0, 25, 50, 75, 100].map((pct) => (
                        <button
                          key={pct}
                          type="button"
                          disabled={speedBusy}
                          className={`notif-chip tabular ${ratePct === pct ? 'active' : ''}`}
                          onClick={() =>
                            applySpeedLimit(
                              { percent: pct },
                              pct === 0
                                ? 'Speed cap uncapped (0%)'
                                : `Speed scaled to ${pct}% (${formatSpeed(Math.round((maxRate * pct) / 100))})`,
                            )
                          }
                        >
                          {pct === 0 ? 'Unlimited' : `${pct}%`}
                        </button>
                      ))}
                    </div>
                  )}

                  <div className="field">
                    <label htmlFor="quick-speed-max">Max line speed (MiB/s, 0 = unlimited)</label>
                    <input
                      id="quick-speed-max"
                      type="number"
                      min={0}
                      step="0.5"
                      className="mono"
                      value={speedMaxMB}
                      onChange={(e) => setSpeedMaxMB(e.target.value)}
                    />
                  </div>

                  <div className="field">
                    <div style={{ display: 'flex', justifyContent: 'space-between', fontSize: 12 }}>
                      <label htmlFor="quick-speed-pct">Throttle percentage</label>
                      <span className="mono tabular" style={{ fontWeight: 700 }}>
                        {speedPct}%
                        {(parseFloat(speedMaxMB) || 0) > 0 && speedPct > 0
                          ? ` · ${formatSpeed(Math.round((parseFloat(speedMaxMB) || 0) * 1024 * 1024 * speedPct / 100))}`
                          : ' · Unlimited'}
                      </span>
                    </div>
                    <input
                      id="quick-speed-pct"
                      type="range"
                      className="speed-slider"
                      min={0}
                      max={100}
                      step={5}
                      disabled={(parseFloat(speedMaxMB) || 0) <= 0}
                      value={speedPct}
                      onChange={(e) => setSpeedPct(parseInt(e.target.value, 10) || 0)}
                    />
                  </div>

                  <div className="btn-row" style={{ justifyContent: 'space-between' }}>
                    <button
                      type="button"
                      className="btn btn-xs"
                      disabled={speedBusy}
                      onClick={() => applySpeedLimit({ bytes_per_sec: 0, percent: 0 }, 'Speed limit removed (unlimited)')}
                    >
                      Remove Cap
                    </button>
                    <div className="btn-row">
                      <button type="button" className="btn btn-xs" onClick={() => setShowSpeedPop(false)}>
                        Close
                      </button>
                      <button type="submit" className="btn btn-xs btn-primary" disabled={speedBusy}>
                        {speedBusy ? 'Saving...' : 'Apply'}
                      </button>
                    </div>
                  </div>
                </form>
              )}
            </div>

            <select
              id="queue-end-action"
              className="queue-end-select"
              aria-label="Action when queue empties"
              value={endAction}
              onChange={(e) => updateEndAction(e.target.value as 'none' | 'pause_queue' | 'notify')}
            >
              <option value="none">On queue empty: Do nothing</option>
              <option value="pause_queue">On queue empty: Pause queue</option>
              <option value="notify">On queue empty: Notify once</option>
            </select>
          </div>
          {(downloadingItem || postProcItem || queue?.paused_pp) && (
            <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginTop: 4 }}>
              {downloadingItem && (
                <span className="badge badge-sky tabular">
                  Downloading · #{downloadingItem.id} ({downloadingItem.percentage}%)
                </span>
              )}
              {postProcItem && (
                <span className="badge badge-violet">
                  {postProcItem.sab_status} · #{postProcItem.id}
                </span>
              )}
              {queue?.paused_pp && <span className="badge badge-amber">Post-Processing Paused</span>}
            </div>
          )}
        </div>

        <Sparkline
          samples={speedHistory}
          rateLimitBytes={effectiveRate}
        />
      </section>

      {/* Unified M3 Queue List Surface OR Charismatic DankDuck Ready State */}
      {items.length === 0 ? (
        <section className="empty-hero" aria-label="Empty queue status">
          <BrandIcon size={60} />
          <div style={{ display: 'flex', flexDirection: 'column', gap: 6, alignItems: 'center' }}>
            <h2 className="empty-hero-title">Queue is clear — ready for full-speed transfers</h2>
            <p className="empty-hero-desc">
              Drop an <span className="mono">.nzb</span> file onto this window, fetch one from a URL, or let Sonarr, Radarr, and Prowlarr send releases automatically.
            </p>
          </div>
          <div className="btn-row" style={{ justifyContent: 'center' }}>
            <button type="button" className="btn btn-primary" onClick={() => openAddModal('file')}>
              <IconUpload size={15} /> Add NZB File
            </button>
            <button type="button" className="btn" onClick={() => openAddModal('url')}>
              <IconGlobe size={15} /> Fetch NZB URL
            </button>
          </div>
          <div className="btn-row" style={{ justifyContent: 'center', marginTop: 4 }}>
            <span className="badge badge-green">
              <IconCheck size={13} /> SAB API Ready
            </span>
            <span className="badge badge-muted tabular">
              <IconFolder size={13} /> {boundCount} Bound {boundCount === 1 ? 'Root' : 'Roots'}
            </span>
            {disk && (
              <span className="badge badge-sky tabular">
                <IconDisk size={13} /> {formatBytes(disk.report.available)} Free
              </span>
            )}
          </div>
        </section>
      ) : (
        <section className="list-surface" aria-label="Active and queued jobs">
          <div className="list-surface-head">
            <label className="checkbox-row" style={{ fontSize: 13, fontWeight: 700, color: 'var(--text-secondary)' }}>
              <input
                type="checkbox"
                aria-label="Select all jobs"
                checked={items.length > 0 && chosen.length === items.length}
                onChange={(e) => setSelected(e.target.checked ? new Set(items.map((i) => i.id)) : new Set())}
              />
              <span>Active &amp; Queued Jobs</span>
            </label>
            <div className="btn-row">
              <span className="field-help hide-mobile">Drop .nzb anywhere to enqueue</span>
              <button type="button" className="btn btn-xs btn-ghost" onClick={() => openAddModal('url')}>
                <IconGlobe size={13} /> Fetch URL
              </button>
            </div>
          </div>

          {chosen.length > 0 && (
            <div className="batch-bar" role="toolbar" aria-label="Actions for selected jobs">
              <strong className="tabular">{chosen.length} selected</strong>
              <button
                type="button"
                className="btn btn-xs"
                disabled={batchBusy}
                onClick={() => runBatch('Paused', (id) => apiFetch(`/api/v1/queue/${id}/pause`, { method: 'POST' }))}
              >
                <IconPause size={13} /> Pause
              </button>
              <button
                type="button"
                className="btn btn-xs"
                disabled={batchBusy}
                onClick={() => runBatch('Resumed', (id) => apiFetch(`/api/v1/queue/${id}/resume`, { method: 'POST' }))}
              >
                <IconPlay size={13} /> Resume
              </button>
              <select
                className="select-chip"
                aria-label="Set priority for selected jobs"
                value=""
                disabled={batchBusy}
                onChange={(e) => {
                  const priority = parseInt(e.target.value, 10);
                  runBatch('Priority changed', (id) =>
                    apiFetch(`/api/v1/queue/${id}/priority`, { method: 'POST', body: JSON.stringify({ priority }) }),
                  );
                }}
              >
                <option value="" disabled>Priority…</option>
                <option value="1">High</option>
                <option value="0">Normal</option>
                <option value="-1">Low</option>
              </select>
              <select
                className="select-chip"
                aria-label="Set category for selected jobs"
                value=""
                disabled={batchBusy}
                onChange={(e) => {
                  const category = e.target.value;
                  runBatch(`Moved to ${category}`, (id) =>
                    apiFetch(`/api/v1/queue/${id}/category`, { method: 'POST', body: JSON.stringify({ category }) }),
                  );
                }}
              >
                <option value="" disabled>Category…</option>
                {catOptions.map((c) => (
                  <option key={c} value={c}>{c}</option>
                ))}
              </select>
              <button type="button" className="btn btn-xs danger" disabled={batchBusy} onClick={() => setBatchDiscard(true)}>
                <IconTrash size={13} /> Discard
              </button>
              <button type="button" className="btn btn-xs btn-ghost" onClick={() => setSelected(new Set())}>
                Clear
              </button>
            </div>
          )}

          <div role="list">
            {items.map((item, idx) => {
              const kind = stateKind(item.state);
              const pct = Math.max(0, Math.min(100, item.percentage));

              return (
                <article key={item.id} role="listitem" className="list-row">
                  <div className="queue-row-top">
                    <input
                      type="checkbox"
                      className="row-select"
                      aria-label={`Select ${item.name}`}
                      checked={selected.has(item.id)}
                      onChange={() => toggleSelect(item.id)}
                    />
                    <div style={{ minWidth: 0, flex: 1 }}>
                      <div className="queue-row-title">{item.name}</div>
                      <div className="queue-row-sub mono tabular">
                        #{item.id} · {item.files} files · {formatBytes(item.done_bytes)} / {formatBytes(item.bytes)}
                        {item.reserved > 0 ? ` · reserved ${formatBytes(item.reserved)}` : ''}
                        {item.eta_seconds > 0 ? ` · ETA ${formatDuration(item.eta_seconds)}` : ''}
                        {item.attempt > 1 ? ` · att ${item.attempt}` : ''}
                      </div>
                    </div>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexShrink: 0 }}>
                      {item.request && <span className="badge badge-muted">pending: {item.request}</span>}
                      <span className={`${stateBadge(item.state)} tabular`}>
                        {item.sab_status} · {pct}%
                      </span>
                    </div>
                  </div>

                  {/* M3 Expressive Progress Indicator (rounded track + gap + stop dot) */}
                  <div
                    className="m3-progress"
                    role="progressbar"
                    aria-valuenow={pct}
                    aria-valuemin={0}
                    aria-valuemax={100}
                    aria-label={`${item.name} progress ${pct}%`}
                  >
                    {pct > 0 && (
                      <div className={`m3-prog-fill state-${kind}`} style={{ width: `${pct}%` }} />
                    )}
                    {pct < 100 && <div className="m3-prog-track" />}
                  </div>

                  <div className="queue-row-why">
                    <span>{explainJob(item, queue, lowSpace, { ahead: aheadOf.get(item.id) })}</span>
                    {item.reason && !item.password_until && (
                      <span className="queue-row-reason">
                        <IconAlert size={14} />
                        <span>{item.reason}</span>
                      </span>
                    )}
                  </div>
                  {item.cleanup && (
                    <div className="field-help" style={{ color: 'var(--status-danger-fg)', display: 'flex', alignItems: 'center', gap: 6 }}>
                      <IconAlert size={14} />
                      <span>{item.cleanup}</span>
                    </div>
                  )}

                  {/* M3 Tonal Encrypted Archive Unlock Sub-Card */}
                  {item.password_until && (
                    <div className="unlock-panel">
                      <div style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 13, fontWeight: 600 }}>
                        <IconLock size={15} />
                        <span>
                          {item.reason || 'Encrypted archive — password required'} (expires {formatTimestamp(item.password_until)})
                        </span>
                      </div>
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
                          Unlock
                        </button>
                      </form>
                    </div>
                  )}

                  {/* Calm Borderless M3 Action Row */}
                  <div className="queue-row-foot">
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                      <select
                        className="select-chip"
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

                      <select
                        className="select-chip"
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
                    </div>

                    <div style={{ display: 'flex', alignItems: 'center', gap: 2 }}>
                      <button
                        type="button"
                        className="btn btn-icon"
                        disabled={idx === 0}
                        aria-label={`Move ${item.name} up`}
                        title="Move up"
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
                        title="Move down"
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

                      {item.password_until ? null : item.state === 'held' ? (
                        <>
                          <button
                            type="button"
                            className="btn btn-icon"
                            aria-label={`Resume ${item.name}`}
                            title="Resume"
                            onClick={() =>
                              action(
                                () => apiFetch(`/api/v1/queue/${item.id}/resume`, { method: 'POST' }),
                                `Resumed job #${item.id}`,
                              )
                            }
                          >
                            <IconPlay />
                          </button>
                          {item.reason?.includes('repeat-failure cap') && (
                            <button
                              type="button"
                              className="btn btn-xs btn-primary"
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
                          className="btn btn-icon"
                          aria-label={`Pause ${item.name}`}
                          title="Pause"
                          onClick={() =>
                            action(
                              () => apiFetch(`/api/v1/queue/${item.id}/pause`, { method: 'POST' }),
                              `Paused job #${item.id}`,
                            )
                          }
                        >
                          <IconPause />
                        </button>
                      )}

                      <button
                        type="button"
                        className="btn btn-icon"
                        aria-label={`Inspect ${item.name}`}
                        title="Inspect files, steps and options"
                        onClick={() => setInspectId(item.id)}
                      >
                        <IconInfo />
                      </button>
                      <button
                        type="button"
                        className="btn btn-icon danger"
                        aria-label={`Discard ${item.name}`}
                        title="Discard"
                        onClick={() => setDiscardTarget(item)}
                      >
                        <IconTrash />
                      </button>
                    </div>
                  </div>
                </article>
              );
            })}
          </div>
        </section>
      )}

      <Modal
        open={showAdd}
        title="Add NZB to Queue"
        description="Upload an .nzb file or fetch one from an HTTP(S) URL. Archive passwords stay private."
        onClose={() => setShowAdd(false)}
      >
        <form onSubmit={submitAdd} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <ErrorSummary errors={addErrors} summaryRef={addSummaryRef} />
          <div className="m3-seg" role="group" aria-label="NZB source type" style={{ width: 'fit-content' }}>
            <button
              type="button"
              className={`m3-seg-btn ${addMode === 'file' ? 'active' : ''}`}
              aria-pressed={addMode === 'file'}
              onClick={() => { setAddMode('file'); setAddErrors([]); }}
            >
              <IconUpload size={14} /> Upload File
            </button>
            <button
              type="button"
              className={`m3-seg-btn ${addMode === 'url' ? 'active' : ''}`}
              aria-pressed={addMode === 'url'}
              onClick={() => { setAddMode('url'); setAddErrors([]); }}
            >
              <IconGlobe size={14} /> Fetch URL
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
              {nzbFile && (
                <span className="field-help mono">
                  Selected: {nzbFile.name} ({formatBytes(nzbFile.size)})
                </span>
              )}
              {addErr('nzb-file-input') && (
                <p id="nzb-file-err" className="field-error">{addErr('nzb-file-input')}</p>
              )}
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
              {addErr('nzb-url-input') && (
                <p id="nzb-url-err" className="field-error">{addErr('nzb-url-input')}</p>
              )}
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

          <div className="btn-row modal-footer-actions">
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
      <ConfirmDialog
        open={batchDiscard}
        title="Discard Selected Jobs"
        description={`Discard ${chosen.length} selected ${chosen.length === 1 ? 'job' : 'jobs'}? Partial downloads are removed safely and their audit records stay.`}
        confirmLabel="Discard Jobs"
        danger
        busy={batchBusy}
        onConfirm={async () => {
          await runBatch('Discarded', (id) => apiFetch(`/api/v1/queue/${id}`, { method: 'DELETE' }));
          setBatchDiscard(false);
          setSelected(new Set());
        }}
        onCancel={() => setBatchDiscard(false)}
      />
      <QueueInspector
        item={(queue?.items || []).find((i) => i.id === inspectId) || null}
        queue={queue}
        lowSpace={lowSpace}
        onClose={() => setInspectId(null)}
        onNotify={onNotify}
        onRefresh={onRefresh}
      />
    </div>
  );
};
