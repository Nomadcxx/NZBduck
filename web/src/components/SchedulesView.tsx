import React, { useEffect, useRef, useState } from 'react';
import {
  apiFetch,
  formatTimestamp,
  ScheduleAction,
  ScheduleDay,
  SchedulesResponse,
  ScheduleView,
} from '../api';
import {
  IconAlert,
  IconCheck,
  IconClock,
  IconPlay,
  IconPlus,
  IconSliders,
  IconTrash,
} from '../icons';
import { ConfirmDialog, ErrorSummary, FormFieldError, Modal } from './Modal';

interface Props {
  onNotify: (msg: string, isError?: boolean) => void;
  onApplied: () => void;
}

interface EditSchedule {
  id: string;
  name: string;
  enabled: boolean;
  days: ScheduleDay[];
  time: string;
  action: ScheduleAction;
  value: string;
}

const ACTION_META: Record<ScheduleAction, { label: string; badge: string; desc: string }> = {
  speedlimit: {
    label: 'Speed Limit',
    badge: 'badge-sky',
    desc: 'Set percentage (0-100%) or absolute speed (e.g. 25M, 500K)',
  },
  pause_all: {
    label: 'Pause Queue',
    badge: 'badge-amber',
    desc: 'Pause all downloads (indefinitely or for N minutes)',
  },
  resume_all: {
    label: 'Resume Queue',
    badge: 'badge-green',
    desc: 'Resume downloading queued jobs',
  },
  pause_pp: {
    label: 'Pause Post-Processing',
    badge: 'badge-violet',
    desc: 'Pause PAR2 repair, unpacking, and publication',
  },
  resume_pp: {
    label: 'Resume Post-Processing',
    badge: 'badge-green',
    desc: 'Resume post-processing queued downloads',
  },
  enable_server: {
    label: 'Enable Server',
    badge: 'badge-green',
    desc: 'Enable a configured NNTP server provider',
  },
  disable_server: {
    label: 'Disable Server',
    badge: 'badge-amber',
    desc: 'Disable a configured NNTP server provider',
  },
};

const ACTION_ORDER: ScheduleAction[] = [
  'speedlimit',
  'pause_all',
  'resume_all',
  'pause_pp',
  'resume_pp',
  'enable_server',
  'disable_server',
];

const WEEKDAYS: Array<{ id: ScheduleDay; label: string; jsDay: number }> = [
  { id: 'mon', label: 'Mon', jsDay: 1 },
  { id: 'tue', label: 'Tue', jsDay: 2 },
  { id: 'wed', label: 'Wed', jsDay: 3 },
  { id: 'thu', label: 'Thu', jsDay: 4 },
  { id: 'fri', label: 'Fri', jsDay: 5 },
  { id: 'sat', label: 'Sat', jsDay: 6 },
  { id: 'sun', label: 'Sun', jsDay: 0 },
];

const DAY_LABELS: Record<ScheduleDay, string> = {
  daily: 'Daily',
  mon: 'Mon',
  tue: 'Tue',
  wed: 'Wed',
  thu: 'Thu',
  fri: 'Fri',
  sat: 'Sat',
  sun: 'Sun',
};

const SPEED_PRESETS = [
  { label: 'Unlimited (0%)', val: '0%' },
  { label: '25%', val: '25%' },
  { label: '50%', val: '50%' },
  { label: '75%', val: '75%' },
  { label: '100%', val: '100%' },
  { label: '10M', val: '10M' },
  { label: '25M', val: '25M' },
  { label: '50M', val: '50M' },
];

const emptySchedule = (): EditSchedule => ({
  id: '',
  name: '',
  enabled: true,
  days: ['daily'],
  time: '23:00',
  action: 'speedlimit',
  value: '100%',
});

const toEdit = (s: ScheduleView): EditSchedule => ({
  id: s.id,
  name: s.name,
  enabled: s.enabled,
  days: [...(s.days || ['daily'])],
  time: s.time || '00:00',
  action: s.action,
  value: s.value || '',
});

function formatActionDetail(s: ScheduleView): string {
  const meta = ACTION_META[s.action];
  const base = meta ? meta.label : s.action;
  if (s.action === 'speedlimit') {
    if (s.value === '0' || s.value === '0%') return `${base} → Unlimited`;
    return `${base} → ${s.value}`;
  }
  if ((s.action === 'enable_server' || s.action === 'disable_server') && s.value) {
    return `${base} → ${s.value}`;
  }
  if (s.action === 'pause_all' && s.value) {
    return `${base} (${s.value}m)`;
  }
  return base;
}

function nextRunSummary(schedules: ScheduleView[]): string {
  const enabled = schedules.filter((s) => s.enabled);
  if (enabled.length === 0) return 'None scheduled';
  const now = new Date();
  let bestDiff = Infinity;
  let bestLabel = '';

  for (const s of enabled) {
    const [hStr, mStr] = (s.time || '').split(':');
    const hh = Number(hStr);
    const mm = Number(mStr);
    if (!Number.isInteger(hh) || !Number.isInteger(mm)) continue;

    for (let offset = 0; offset < 8; offset++) {
      const cand = new Date(now);
      cand.setDate(now.getDate() + offset);
      cand.setHours(hh, mm, 0, 0);
      if (cand.getTime() <= now.getTime()) continue;
      const dayToken = WEEKDAYS.find((w) => w.jsDay === cand.getDay())?.id;
      const matches = s.days.includes('daily') || (dayToken ? s.days.includes(dayToken) : false);
      if (!matches) continue;
      const diff = cand.getTime() - now.getTime();
      if (diff < bestDiff) {
        bestDiff = diff;
        const dayStr =
          offset === 0 ? 'Today' : offset === 1 ? 'Tomorrow' : DAY_LABELS[dayToken || 'mon'];
        bestLabel = `${dayStr} ${s.time}`;
      }
      break;
    }
  }
  return bestLabel || 'None scheduled';
}

function validateDraft(d: EditSchedule): { errs: Record<string, string>; list: FormFieldError[] } {
  const errs: Record<string, string> = {};
  const list: FormFieldError[] = [];
  const add = (fieldId: string, message: string) => {
    errs[fieldId] = message;
    list.push({ fieldId, message });
  };
  if (!d.name.trim()) {
    add('sched-name', 'Enter a name for this schedule.');
  }
  if (!/^([01]\d|2[0-3]):[0-5]\d$/.test(d.time.trim())) {
    add('sched-time', 'Enter a valid 24-hour time (HH:MM).');
  }
  if (d.days.length === 0) {
    add('sched-days', 'Select Daily or at least one weekday.');
  }
  if (d.action === 'speedlimit' && !d.value.trim()) {
    add('sched-value', 'Enter a speed percentage (0-100%) or rate (for example, 25M or 500K).');
  }
  if ((d.action === 'enable_server' || d.action === 'disable_server') && !d.value.trim()) {
    add('sched-value', 'Select or enter the target Usenet server name.');
  }
  if (d.action === 'pause_all' && d.value.trim() !== '') {
    const mins = Number(d.value.trim());
    if (!Number.isInteger(mins) || mins < 0 || mins > 10080) {
      add('sched-value', 'Pause duration must be blank (indefinite) or 0-10080 minutes.');
    }
  }
  return { errs, list };
}

export const SchedulesView: React.FC<Props> = ({ onNotify, onApplied }) => {
  const [schedules, setSchedules] = useState<ScheduleView[]>([]);
  const [serverNames, setServerNames] = useState<string[]>([]);
  const [editingIdx, setEditingIdx] = useState<number | null>(null);
  const [draft, setDraft] = useState<EditSchedule>(emptySchedule());
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [errorList, setErrorList] = useState<FormFieldError[]>([]);
  const [saving, setSaving] = useState(false);
  const [runningId, setRunningId] = useState<string | null>(null);
  const [runFeedback, setRunFeedback] = useState<Record<string, { ok: boolean; msg: string }>>({});
  const [removeIdx, setRemoveIdx] = useState<number | null>(null);
  const errorSummaryRef = useRef<HTMLDivElement | null>(null);

  const load = async () => {
    try {
      const res = await apiFetch<SchedulesResponse>('/api/v1/schedules');
      setSchedules(res.schedules || []);
      setServerNames(res.server_names || []);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed to load schedules', true);
    }
  };

  useEffect(() => {
    load();
  }, []);

  const openEditor = (idx: number, initial: EditSchedule) => {
    setDraft(initial);
    setFieldErrors({});
    setErrorList([]);
    setEditingIdx(idx);
  };

  const persistAll = async (next: EditSchedule[], msg: string, closeModal = true) => {
    setSaving(true);
    try {
      const res = await apiFetch<SchedulesResponse>('/api/v1/schedules', {
        method: 'PUT',
        body: JSON.stringify({
          schedules: next.map((s) => ({
            id: s.id.trim(),
            name: s.name.trim(),
            enabled: s.enabled,
            days: s.days,
            time: s.time.trim(),
            action: s.action,
            value:
              s.action === 'resume_all' || s.action === 'pause_pp' || s.action === 'resume_pp'
                ? ''
                : s.value.trim(),
          })),
        }),
      });
      setSchedules(res.schedules || []);
      setServerNames(res.server_names || []);
      onNotify(msg);
      if (closeModal) setEditingIdx(null);
      setRemoveIdx(null);
    } catch (err) {
      const em = err instanceof Error ? err.message : 'Failed to save schedules';
      if (closeModal && editingIdx !== null) {
        setErrorList([{ fieldId: '', message: em }]);
        requestAnimationFrame(() => errorSummaryRef.current?.focus());
      }
      onNotify(em, true);
    } finally {
      setSaving(false);
    }
  };

  const submitForm = (e: React.FormEvent) => {
    e.preventDefault();
    if (editingIdx === null) return;
    const { errs, list } = validateDraft(draft);
    setFieldErrors(errs);
    setErrorList(list);
    if (list.length > 0) {
      requestAnimationFrame(() => errorSummaryRef.current?.focus());
      return;
    }
    const next = schedules.map(toEdit);
    if (editingIdx === -1) next.push(draft);
    else next[editingIdx] = draft;
    persistAll(
      next,
      editingIdx === -1 ? `Added schedule "${draft.name.trim()}"` : `Updated schedule "${draft.name.trim()}"`,
      true,
    );
  };

  const toggleEnabled = (idx: number) => {
    const next = schedules.map(toEdit);
    next[idx] = { ...next[idx], enabled: !next[idx].enabled };
    const s = next[idx];
    persistAll(next, `${s.name} ${s.enabled ? 'enabled' : 'disabled'}`, false);
  };

  const runNow = async (s: ScheduleView) => {
    setRunningId(s.id);
    try {
      const res = await apiFetch<{ ok: boolean; result?: string; error?: string }>(
        `/api/v1/schedules/${encodeURIComponent(s.id)}/run`,
        { method: 'POST' },
      );
      if (res.ok) {
        const msg = res.result || 'Executed successfully';
        setRunFeedback((prev) => ({ ...prev, [s.id]: { ok: true, msg } }));
        onNotify(`${s.name}: ${msg}`);
        onApplied();
      } else {
        const msg = res.error || 'Execution failed';
        setRunFeedback((prev) => ({ ...prev, [s.id]: { ok: false, msg } }));
        onNotify(`${s.name}: ${msg}`, true);
      }
      await load();
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Run failed';
      setRunFeedback((prev) => ({ ...prev, [s.id]: { ok: false, msg } }));
      onNotify(msg, true);
    } finally {
      setRunningId(null);
    }
  };

  const toggleDay = (day: ScheduleDay) => {
    setDraft((prev) => {
      if (day === 'daily') {
        return { ...prev, days: ['daily'] };
      }
      const withoutDaily = prev.days.filter((d) => d !== 'daily');
      const exists = withoutDaily.includes(day);
      const next = exists ? withoutDaily.filter((d) => d !== day) : [...withoutDaily, day];
      if (next.length === 7) return { ...prev, days: ['daily'] };
      return { ...prev, days: next };
    });
  };

  const changeAction = (action: ScheduleAction) => {
    let defaultVal = '';
    if (action === 'speedlimit') defaultVal = '50%';
    else if (action === 'enable_server' || action === 'disable_server') defaultVal = serverNames[0] || '';
    setDraft((prev) => ({ ...prev, action, value: defaultVal }));
    setFieldErrors((prev) => {
      const next = { ...prev };
      delete next['sched-value'];
      return next;
    });
  };

  const activeCount = schedules.filter((s) => s.enabled).length;
  const totalRuns = schedules.reduce((acc, s) => acc + (s.stats?.run_count || 0), 0);
  const errorCount = schedules.filter((s) => Boolean(s.stats?.last_error)).length;
  const toRemove = removeIdx !== null ? schedules[removeIdx] : null;

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 20 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Schedules</h1>
          <p className="page-desc">
            Automate bandwidth caps, queue/post-processing pauses, and Usenet server toggles on recurring local-time rules.
          </p>
        </div>
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => openEditor(-1, emptySchedule())}
        >
          <IconPlus size={15} /> Add Schedule
        </button>
      </div>

      <div className="grid-4">
        <div className="stat-card-surface">
          <div className="stat-label">Active Rules</div>
          <div className="stat-value tabular">{activeCount} / {schedules.length}</div>
          <div className="field-help">Evaluated every local minute</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Next Scheduled</div>
          <div className="stat-value tabular" style={{ fontSize: 19 }}>
            {nextRunSummary(schedules)}
          </div>
          <div className="field-help">Local server clock</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Executions</div>
          <div className="stat-value tabular">{totalRuns}</div>
          <div className="field-help">Since daemon startup</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Rule Errors</div>
          <div className="stat-value tabular">{errorCount}</div>
          <div className="field-help">DST &amp; double-fire guarded</div>
        </div>
      </div>

      {schedules.length === 0 ? (
        <div className="card empty-state">
          <IconClock size={32} />
          <div>
            No recurring schedules configured yet. Add rules for daytime bandwidth throttling, overnight full-speed windows, or maintenance pauses.
          </div>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => openEditor(-1, emptySchedule())}
          >
            <IconPlus size={15} /> Add First Schedule
          </button>
        </div>
      ) : (
        <div className="grid-2">
          {schedules.map((s, idx) => {
            const meta = ACTION_META[s.action] || { label: s.action, badge: 'badge-muted', desc: '' };
            const fb = runFeedback[s.id];

            return (
              <article
                key={s.id}
                className="card"
                style={{
                  display: 'flex',
                  flexDirection: 'column',
                  gap: 14,
                  opacity: s.enabled ? 1 : 0.72,
                }}
              >
                <div className="card-header" style={{ marginBottom: 0 }}>
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6, minWidth: 0 }}>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                      <span className={`live-dot ${s.enabled ? '' : 'paused'}`} aria-hidden="true" />
                      <span className="sched-time-pill mono tabular">{s.time}</span>
                      <h2 className="card-title">{s.name}</h2>
                      {!s.enabled && <span className="badge badge-muted">Disabled</span>}
                    </div>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                      <span className={`badge ${meta.badge}`}>{formatActionDetail(s)}</span>
                    </div>
                  </div>

                  <div style={{ display: 'flex', gap: 4, flexWrap: 'wrap', flexShrink: 0 }}>
                    <button
                      type="button"
                      className="btn btn-sm"
                      disabled={runningId === s.id}
                      aria-label={`Run schedule ${s.name} now`}
                      onClick={() => runNow(s)}
                    >
                      <IconPlay size={12} /> {runningId === s.id ? 'Running...' : 'Run Now'}
                    </button>
                    <button
                      type="button"
                      className="btn btn-sm"
                      aria-label={`Edit schedule ${s.name}`}
                      onClick={() => openEditor(idx, toEdit(s))}
                    >
                      <IconSliders size={13} /> Edit
                    </button>
                    <button
                      type="button"
                      className="btn btn-icon danger"
                      aria-label={`Delete schedule ${s.name}`}
                      title="Delete schedule"
                      onClick={() => setRemoveIdx(idx)}
                    >
                      <IconTrash size={15} />
                    </button>
                  </div>
                </div>

                <div className="notif-chip-row" aria-label="Active days">
                  {s.days.map((d) => (
                    <span key={d} className="badge badge-muted">
                      {DAY_LABELS[d] || d}
                    </span>
                  ))}
                </div>

                {fb && (
                  <div
                    className={`alert ${fb.ok ? 'alert-ok' : 'alert-error'}`}
                    role={fb.ok ? 'status' : 'alert'}
                    style={{ padding: '8px 12px', fontSize: 12.5 }}
                  >
                    {fb.ok ? <IconCheck size={14} /> : <IconAlert size={14} />}
                    <span>{fb.msg}</span>
                  </div>
                )}

                {s.stats?.last_error && (
                  <div className="alert alert-warn" role="status" style={{ padding: '8px 12px', fontSize: 12 }}>
                    <IconAlert size={14} />
                    <span>Last error: {s.stats.last_error}</span>
                  </div>
                )}

                <div className="notif-card-meta">
                  <div className="tabular mono" style={{ color: 'var(--text-secondary)' }}>
                    {s.stats?.run_count || 0} runs
                    {s.stats?.last_run_at
                      ? ` · Last ${formatTimestamp(s.stats.last_run_at)}`
                      : ' · Not triggered yet'}
                  </div>
                  <button
                    type="button"
                    className="btn btn-xs"
                    disabled={saving}
                    aria-pressed={s.enabled}
                    onClick={() => toggleEnabled(idx)}
                  >
                    {s.enabled ? 'Disable' : 'Enable'}
                  </button>
                </div>
              </article>
            );
          })}
        </div>
      )}

      <Modal
        open={editingIdx !== null}
        title={editingIdx === -1 ? 'Add Schedule Rule' : 'Edit Schedule Rule'}
        description="Rules evaluate against local server time once per minute and apply live without restarting."
        onClose={() => setEditingIdx(null)}
        maxWidth={640}
      >
        <form onSubmit={submitForm} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <ErrorSummary errors={errorList} summaryRef={errorSummaryRef} />

          <div className="grid-2">
            <div className="field">
              <label htmlFor="sched-name">Schedule name *</label>
              <input
                id="sched-name"
                type="text"
                required
                placeholder="Daytime Bandwidth Cap"
                value={draft.name}
                aria-invalid={Boolean(fieldErrors['sched-name']) || undefined}
                aria-describedby={fieldErrors['sched-name'] ? 'sched-name-err' : undefined}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              />
              {fieldErrors['sched-name'] && (
                <p id="sched-name-err" className="field-error">{fieldErrors['sched-name']}</p>
              )}
            </div>
            <div className="field">
              <label htmlFor="sched-time">Local time (24h HH:MM) *</label>
              <input
                id="sched-time"
                type="time"
                required
                className="mono"
                value={draft.time}
                aria-invalid={Boolean(fieldErrors['sched-time']) || undefined}
                aria-describedby={fieldErrors['sched-time'] ? 'sched-time-err' : undefined}
                onChange={(e) => setDraft({ ...draft, time: e.target.value })}
              />
              {fieldErrors['sched-time'] && (
                <p id="sched-time-err" className="field-error">{fieldErrors['sched-time']}</p>
              )}
            </div>
          </div>

          <fieldset className="field-group" id="sched-days">
            <legend>Days of Week *</legend>
            <div className="notif-chip-row">
              <button
                type="button"
                className={`notif-chip ${draft.days.includes('daily') ? 'active' : ''}`}
                aria-pressed={draft.days.includes('daily')}
                onClick={() => toggleDay('daily')}
              >
                Daily
              </button>
              {WEEKDAYS.map((w) => {
                const active = !draft.days.includes('daily') && draft.days.includes(w.id);
                return (
                  <button
                    key={w.id}
                    type="button"
                    className={`notif-chip ${active ? 'active' : ''}`}
                    aria-pressed={active}
                    onClick={() => toggleDay(w.id)}
                  >
                    {w.label}
                  </button>
                );
              })}
            </div>
            {fieldErrors['sched-days'] && (
              <p className="field-error">{fieldErrors['sched-days']}</p>
            )}
          </fieldset>

          <div className="grid-2">
            <div className="field">
              <label htmlFor="sched-action">Action</label>
              <select
                id="sched-action"
                value={draft.action}
                onChange={(e) => changeAction(e.target.value as ScheduleAction)}
              >
                {ACTION_ORDER.map((a) => (
                  <option key={a} value={a}>
                    {ACTION_META[a].label}
                  </option>
                ))}
              </select>
              <span className="field-help">{ACTION_META[draft.action].desc}</span>
            </div>

            {draft.action === 'speedlimit' && (
              <div className="field">
                <label htmlFor="sched-value">Speed Limit Value *</label>
                <input
                  id="sched-value"
                  type="text"
                  className="mono"
                  placeholder="50% or 25M or 0%"
                  value={draft.value}
                  aria-invalid={Boolean(fieldErrors['sched-value']) || undefined}
                  aria-describedby={fieldErrors['sched-value'] ? 'sched-value-err' : 'sched-value-help'}
                  onChange={(e) => setDraft({ ...draft, value: e.target.value })}
                />
                {fieldErrors['sched-value'] ? (
                  <p id="sched-value-err" className="field-error">{fieldErrors['sched-value']}</p>
                ) : (
                  <span id="sched-value-help" className="field-help">
                    Use 0–100% (scales your max limit) or absolute rates like 25M, 500K.
                  </span>
                )}
              </div>
            )}

            {(draft.action === 'enable_server' || draft.action === 'disable_server') && (
              <div className="field">
                <label htmlFor="sched-value">Target Usenet Server *</label>
                {serverNames.length > 0 ? (
                  <select
                    id="sched-value"
                    value={draft.value}
                    aria-invalid={Boolean(fieldErrors['sched-value']) || undefined}
                    onChange={(e) => setDraft({ ...draft, value: e.target.value })}
                  >
                    <option value="">Select server...</option>
                    {serverNames.map((n) => (
                      <option key={n} value={n}>
                        {n}
                      </option>
                    ))}
                  </select>
                ) : (
                  <input
                    id="sched-value"
                    type="text"
                    placeholder="server-1"
                    value={draft.value}
                    aria-invalid={Boolean(fieldErrors['sched-value']) || undefined}
                    onChange={(e) => setDraft({ ...draft, value: e.target.value })}
                  />
                )}
                {fieldErrors['sched-value'] && (
                  <p className="field-error">{fieldErrors['sched-value']}</p>
                )}
              </div>
            )}

            {draft.action === 'pause_all' && (
              <div className="field">
                <label htmlFor="sched-value">Duration in minutes (optional)</label>
                <input
                  id="sched-value"
                  type="number"
                  min={0}
                  max={10080}
                  placeholder="Blank = indefinite"
                  value={draft.value}
                  aria-invalid={Boolean(fieldErrors['sched-value']) || undefined}
                  onChange={(e) => setDraft({ ...draft, value: e.target.value })}
                />
                {fieldErrors['sched-value'] && (
                  <p className="field-error">{fieldErrors['sched-value']}</p>
                )}
              </div>
            )}
          </div>

          {draft.action === 'speedlimit' && (
            <div className="notif-chip-row" aria-label="Speed limit presets">
              {SPEED_PRESETS.map((p) => (
                <button
                  key={p.val}
                  type="button"
                  className={`notif-chip ${draft.value.trim().toUpperCase() === p.val.toUpperCase() ? 'active' : ''}`}
                  onClick={() => setDraft({ ...draft, value: p.val })}
                >
                  {p.label}
                </button>
              ))}
            </div>
          )}

          <label className="checkbox-row">
            <input
              type="checkbox"
              checked={draft.enabled}
              onChange={(e) => setDraft({ ...draft, enabled: e.target.checked })}
            />
            <span>Schedule enabled</span>
          </label>

          <div className="btn-row" style={{ justifyContent: 'flex-end', paddingTop: 4 }}>
            <button type="button" className="btn" disabled={saving} onClick={() => setEditingIdx(null)}>
              Cancel
            </button>
            <button type="submit" className="btn btn-primary" disabled={saving}>
              {saving ? 'Saving...' : 'Save Schedule'}
            </button>
          </div>
        </form>
      </Modal>

      <ConfirmDialog
        open={removeIdx !== null && toRemove !== null}
        title="Delete Schedule?"
        description={
          toRemove
            ? `Delete "${toRemove.name}" (${toRemove.time} · ${formatActionDetail(toRemove)})?`
            : ''
        }
        confirmLabel="Delete Schedule"
        danger
        busy={saving}
        onCancel={() => setRemoveIdx(null)}
        onConfirm={() => {
          if (removeIdx === null) return;
          const remaining = schedules.filter((_, i) => i !== removeIdx).map(toEdit);
          persistAll(remaining, `Deleted schedule "${toRemove?.name}"`, false);
        }}
      />
    </div>
  );
};
