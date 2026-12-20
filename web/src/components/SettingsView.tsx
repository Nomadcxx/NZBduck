import React, { useEffect, useMemo, useRef, useState } from 'react';
import {
  apiDownload,
  apiFetch,
  DuplicateMode,
  formatTimestamp,
  LogEntry,
  ImportPreview,
  setCSRFToken,
  SettingsView as SettingsData,
} from '../api';
import {
  IconAlert,
  IconCheck,
  IconCopy,
  IconDisk,
  IconDownload,
  IconEye,
  IconEyeOff,
  IconFolder,
  IconGlobe,
  IconInfo,
  IconKey,
  IconLock,
  IconPause,
  IconPlay,
  IconRefresh,
  IconSearch,
  IconShield,
  IconTerminal,
} from '../icons';
import { ConfirmDialog, ErrorSummary, FormFieldError } from './Modal';
import { TestAll } from './ServersView';

const dupOptions = (
  <>
    <option value="off">Download it anyway (off)</option>
    <option value="pause">Add it paused</option>
    <option value="fail">Add it straight to history as failed</option>
    <option value="ignore">Refuse it</option>
  </>
);

interface NotifyProps {
  onNotify: (msg: string, isError?: boolean) => void;
}

export const GeneralSettingsView: React.FC<NotifyProps & { onSettingsSaved?: () => void }> = ({
  onNotify,
  onSettingsSaved,
}) => {
  const [data, setData] = useState<SettingsData | null>(null);
  const [initialListen, setInitialListen] = useState('');
  const [restartPending, setRestartPending] = useState(false);
  const [floorGiB, setFloorGiB] = useState('1');
  const [rateMBs, setRateMBs] = useState('0');
  const [allowPriv, setAllowPriv] = useState('');
  const [unwanted, setUnwanted] = useState('');
  // Saved archive passwords are write-only; null leaves the stored list alone.
  const [newPasswords, setNewPasswords] = useState<string | null>(null);
  const [initRootPath, setInitRootPath] = useState('');
  const [initRootErr, setInitRootErr] = useState('');
  const [curPw, setCurPw] = useState('');
  const [newPw, setNewPw] = useState('');
  const [showCurPw, setShowCurPw] = useState(false);
  const [showNewPw, setShowNewPw] = useState(false);
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [errorList, setErrorList] = useState<FormFieldError[]>([]);
  const [saving, setSaving] = useState(false);
  const errorSummaryRef = useRef<HTMLDivElement | null>(null);

  const load = async () => {
    try {
      const s = await apiFetch<SettingsData>('/api/v1/settings');
      setData(s);
      setInitialListen(s.listen);
      setFloorGiB((s.floor_bytes / (1024 * 1024 * 1024)).toFixed(2));
      setRateMBs((s.rate_limit_bytes / (1024 * 1024)).toFixed(2));
      setAllowPriv((s.allow_private_urls || []).join('\n'));
      setUnwanted((s.unwanted_extensions || []).join(', '));
      setNewPasswords(null);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed to load settings', true);
    }
  };

  useEffect(() => {
    load();
  }, []);

  const validate = (): { errs: Record<string, string>; list: FormFieldError[] } => {
    const errs: Record<string, string> = {};
    const list: FormFieldError[] = [];
    const add = (fieldId: string, message: string) => {
      errs[fieldId] = message;
      list.push({ fieldId, message });
    };
    if (!data) return { errs, list };

    const floorNum = parseFloat(floorGiB);
    if (!Number.isFinite(floorNum) || floorNum < 0.01) {
      add('set-floor', 'Safety floor must be at least 0.01 GiB.');
    }
    const rateNum = parseFloat(rateMBs);
    if (!Number.isFinite(rateNum) || rateNum < 0) {
      add('set-rate', 'Global speed limit must be 0 (unlimited) or a positive MiB/s value.');
    }
    const badListen = data.listen.split(',').some((entry) => {
      const addr = entry.trim();
      const colon = addr.lastIndexOf(':');
      const port = colon >= 0 ? Number(addr.slice(colon + 1)) : NaN;
      return !addr || colon < 0 || !Number.isInteger(port) || port < 1 || port > 65535;
    });
    if (badListen) {
      add('set-listen', 'Each HTTP listen address must include a valid port (for example, 127.0.0.1:8080).');
    }
    if (data.failure_cap < 0 || data.failure_cap > 100) {
      add('set-cap', 'Repeat-failure cap must be between 0 and 100.');
    }
    if (data.failure_window_hours < 1 || data.failure_window_hours > 720) {
      add('set-win', 'Failure cap window must be between 1 and 720 hours.');
    }
    if (data.nzb_retention_days < 0 || data.nzb_retention_days > 3650) {
      add('set-nzbret', 'NZB blob retention must be between 0 and 3650 days.');
    }
    if (data.duplicate_window_days < 0 || data.duplicate_window_days > 3650) {
      add('set-dupwin', 'Duplicate window must be between 0 and 3650 days.');
    }
    if (unwantedList().some((ext) => !/^[A-Za-z0-9]{1,16}$/.test(ext))) {
      add('set-unwanted', 'List extensions as letters or digits, separated by commas (for example: exe, lnk, scr).');
    }
    if (data.history_retention_days < 0 || data.history_retention_days > 36500) {
      add('set-histdays', 'History retention must be between 0 and 36500 days.');
    }
    if (data.history_retention_count < 0 || data.history_retention_count > 100000) {
      add('set-histcount', 'History count must be between 0 and 100000.');
    }
    if (newPw) {
      if (!curPw) {
        add('set-curpw', 'Enter your current password to set a new password.');
      }
      if (newPw.length < 8) {
        add('set-newpw', 'New password must be at least 8 characters long.');
      }
    }
    return { errs, list };
  };

  const unwantedList = () =>
    unwanted
      .split(/[\s,]+/)
      .map((v) => v.trim().replace(/^\./, ''))
      .filter(Boolean);

  const save = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!data) return;
    const { errs, list } = validate();
    setFieldErrors(errs);
    setErrorList(list);
    if (list.length > 0) {
      requestAnimationFrame(() => errorSummaryRef.current?.focus());
      return;
    }

    setSaving(true);
    try {
      const res = await apiFetch<{ status: boolean; restart_required: boolean; csrf_token?: string }>(
        '/api/v1/settings',
        {
          method: 'PUT',
          body: JSON.stringify({
            listen: data.listen.trim(),
            floor_bytes: Math.max(1048576, Math.round((parseFloat(floorGiB) || 1) * 1024 * 1024 * 1024)),
            precheck: data.precheck,
            rate_limit_bytes: Math.max(0, Math.round((parseFloat(rateMBs) || 0) * 1024 * 1024)),
            failure_cap: data.failure_cap,
            failure_window_hours: data.failure_window_hours,
            nzb_retention_days: data.nzb_retention_days,
            watch_dir: data.watch_dir.trim(),
            watch_category: data.watch_category.trim(),
            watch_interval_seconds: data.watch_interval_seconds,
            allow_private_urls: allowPriv
              .split(/[\n,]/)
              .map((v) => v.trim())
              .filter(Boolean),
            current_password: curPw,
            new_password: newPw,
            duplicate_mode: data.duplicate_mode,
            smart_duplicate_mode: data.smart_duplicate_mode,
            duplicate_window_days: data.duplicate_window_days,
            unwanted_extensions: unwantedList(),
            unwanted_mode: data.unwanted_mode,
            ignore_samples: data.ignore_samples,
            history_retention_days: data.history_retention_days,
            history_retention_count: data.history_retention_count,
            ...(newPasswords !== null
              ? {
                  passwords: newPasswords
                    .split('\n')
                    .map((v) => v.trim())
                    .filter(Boolean),
                }
              : {}),
          }),
        },
      );
      if (res.csrf_token) {
        setCSRFToken(res.csrf_token);
      }
      setCurPw('');
      setNewPw('');
      setFieldErrors({});
      setErrorList([]);
      if (res.restart_required) {
        setRestartPending(true);
      }
      onNotify(
        res.restart_required
          ? 'Settings saved. Restart NZBduck to apply the new HTTP listen address.'
          : 'Settings saved and reloaded live.',
      );
      onSettingsSaved?.();
      await load();
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to save settings';
      setErrorList([{ fieldId: '', message: msg }]);
      requestAnimationFrame(() => errorSummaryRef.current?.focus());
      onNotify(msg, true);
    } finally {
      setSaving(false);
    }
  };

  const bindDownload = async (e: React.FormEvent) => {
    e.preventDefault();
    const clean = initRootPath.trim();
    if (!clean || !clean.startsWith('/')) {
      setInitRootErr('Enter an absolute path to an existing empty directory (starting with /).');
      return;
    }
    setInitRootErr('');
    try {
      await apiFetch('/api/v1/settings/init-root', {
        method: 'POST',
        body: JSON.stringify({ path: clean }),
      });
      onNotify('Download root bound and locked');
      setInitRootPath('');
      await load();
      onSettingsSaved?.();
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to bind download root';
      setInitRootErr(msg);
      onNotify(msg, true);
    }
  };

  if (!data) return <div className="card empty-state" role="status">Loading settings...</div>;

  const listenDirty = data.listen.trim() !== initialListen;

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">General Settings</h1>
          <p className="page-desc">
            Options in <span className="mono">config.toml</span> live-reload immediately on save, except the HTTP listen address.
          </p>
        </div>
      </div>

      {(listenDirty || restartPending) && (
        <div className="alert alert-warn" role="alert">
          <IconAlert />
          <span>
            <strong>Restart required for HTTP listen address:</strong>{' '}
            {restartPending && !listenDirty
              ? 'Your updated HTTP listen address is saved in config.toml. Restart NZBduck to bind the new address.'
              : 'All other changes apply immediately, but changing the HTTP listen address requires restarting NZBduck after saving.'}
          </span>
        </div>
      )}

      {!data.download_root && (
        <form className="card" onSubmit={bindDownload} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
          <div className="alert alert-warn" role="alert">
            <IconAlert />
            <span>No download root is bound yet. Bind an empty private (0700) directory to start downloading.</span>
          </div>
          <div className="field">
            <label htmlFor="set-init-root">Download root path *</label>
            <div className="input-group">
              <input
                id="set-init-root"
                type="text"
                required
                className="mono"
                placeholder="/var/lib/nzbduck/work"
                value={initRootPath}
                aria-invalid={Boolean(initRootErr) || undefined}
                aria-describedby={initRootErr ? 'set-init-root-err' : undefined}
                onChange={(e) => setInitRootPath(e.target.value)}
              />
              <button type="submit" className="btn btn-primary">Bind Download Root</button>
            </div>
            {initRootErr && <p id="set-init-root-err" className="field-error">{initRootErr}</p>}
          </div>
        </form>
      )}

      <form onSubmit={save} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
        <ErrorSummary errors={errorList} summaryRef={errorSummaryRef} />

        <div className="grid-2">
          {/* Section 1: Disk Safety & RAM Staging */}
          <section className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <div className="card-header" style={{ marginBottom: 0 }}>
              <div>
                <h2 className="card-title"><IconDisk size={16} /> Disk Safety &amp; Performance</h2>
                <p className="card-subtitle">Bound paths, space reservations, and transfer controls.</p>
              </div>
            </div>

            <div className="field">
              <label htmlFor="set-statedir">State directory (read-only)</label>
              <input id="set-statedir" type="text" readOnly className="mono" value={data.state_dir} />
            </div>

            <div className="field">
              <label htmlFor="set-dlroot">Download root (bound, read-only)</label>
              <input id="set-dlroot" type="text" readOnly className="mono" value={data.download_root || 'Not bound'} />
            </div>

            <div className="grid-2">
              <div className="field">
                <label htmlFor="set-floor">Safety floor (GiB)</label>
                <input
                  id="set-floor"
                  type="number"
                  step="0.25"
                  min="0.01"
                  value={floorGiB}
                  aria-invalid={Boolean(fieldErrors['set-floor']) || undefined}
                  aria-describedby={fieldErrors['set-floor'] ? 'set-floor-err' : 'set-floor-help'}
                  onChange={(e) => setFloorGiB(e.target.value)}
                />
                {fieldErrors['set-floor'] ? (
                  <p id="set-floor-err" className="field-error">{fieldErrors['set-floor']}</p>
                ) : (
                  <span id="set-floor-help" className="field-help">Pauses new leases before crossing floor.</span>
                )}
              </div>

              <div className="field">
                <label htmlFor="set-rate">Speed limit (MiB/s, 0 = max)</label>
                <input
                  id="set-rate"
                  type="number"
                  step="0.5"
                  min="0"
                  value={rateMBs}
                  aria-invalid={Boolean(fieldErrors['set-rate']) || undefined}
                  aria-describedby={fieldErrors['set-rate'] ? 'set-rate-err' : undefined}
                  onChange={(e) => setRateMBs(e.target.value)}
                />
                {fieldErrors['set-rate'] && <p id="set-rate-err" className="field-error">{fieldErrors['set-rate']}</p>}
              </div>
            </div>

            <label className="checkbox-row">
              <input
                type="checkbox"
                checked={data.precheck}
                onChange={(e) => setData({ ...data, precheck: e.target.checked })}
              />
              <span>Enable pipelined STAT article pre-check before downloading</span>
            </label>

            <div className="alert alert-info">
              <IconInfo size={15} />
              <span>
                <strong>RAM Staging:</strong> Archived downloads that fit in memory automatically stage temporary volumes in private <span className="mono">/dev/shm</span> tmpfs (<span className="mono">ram_cache_bytes</span> in <span className="mono">config.toml</span>) to minimize SSD write amplification.
              </span>
            </div>
          </section>

          {/* Section 2: Network & URL Allowlist */}
          <section className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <div className="card-header" style={{ marginBottom: 0 }}>
              <div>
                <h2 className="card-title"><IconGlobe size={16} /> Network &amp; Listener</h2>
                <p className="card-subtitle">HTTP bindings and SSRF protection for URL fetches.</p>
              </div>
            </div>

            <div className="field">
              <label htmlFor="set-listen">HTTP listen address (restart required)</label>
              <input
                id="set-listen"
                type="text"
                className="mono"
                value={data.listen}
                aria-invalid={Boolean(fieldErrors['set-listen']) || undefined}
                aria-describedby={fieldErrors['set-listen'] ? 'set-listen-err' : 'set-listen-help'}
                onChange={(e) => setData({ ...data, listen: e.target.value })}
              />
              {fieldErrors['set-listen'] ? (
                <p id="set-listen-err" className="field-error">{fieldErrors['set-listen']}</p>
              ) : (
                <span id="set-listen-help" className="field-help">
                  Default loopback <span className="mono">127.0.0.1:8080</span>. Comma-separate multiple addresses (e.g. <span className="mono">127.0.0.1:8080,172.17.0.1:8080</span> for local containers).
                </span>
              )}
            </div>

            <div className="field">
              <label htmlFor="set-allowpriv">Allowed private URL destinations for addurl</label>
              <textarea
                id="set-allowpriv"
                className="mono"
                placeholder={'127.0.0.1\n192.168.1.0/24\nprowlarr.local'}
                value={allowPriv}
                aria-describedby="set-allowpriv-help"
                onChange={(e) => setAllowPriv(e.target.value)}
              />
              <span id="set-allowpriv-help" className="field-help">
                One IP, CIDR, or host per line. Private, loopback, and link-local destinations are blocked by default to prevent SSRF.
              </span>
            </div>
          </section>

          {/* Section 3: Automation & Watch Folder */}
          <section className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <div className="card-header" style={{ marginBottom: 0 }}>
              <div>
                <h2 className="card-title"><IconFolder size={16} /> Automation &amp; Watch Folder</h2>
                <p className="card-subtitle">Automatic NZB ingestion, retry blobs, and repeat-failure protection.</p>
              </div>
            </div>

            <div className="grid-2">
              <div className="field">
                <label htmlFor="set-watch">Watch folder path (optional)</label>
                <input
                  id="set-watch"
                  type="text"
                  className="mono"
                  placeholder="/srv/nzbduck/watch"
                  value={data.watch_dir}
                  aria-describedby="set-watch-help"
                  onChange={(e) => setData({ ...data, watch_dir: e.target.value })}
                />
                <span id="set-watch-help" className="field-help">
                  Takes <span className="mono">.nzb</span>, <span className="mono">.nzb.gz</span> and a{' '}
                  <span className="mono">.zip</span> holding one NZB, and removes each only after it is queued. Must not overlap
                  bound roots.
                </span>
              </div>
              <div className="grid-2">
                <div className="field">
                  <label htmlFor="set-watchcat">Watch default category</label>
                  <input
                    id="set-watchcat"
                    type="text"
                    placeholder="default"
                    value={data.watch_category}
                    onChange={(e) => setData({ ...data, watch_category: e.target.value })}
                  />
                </div>
                <div className="field">
                  <label htmlFor="set-watchint">Scan every (seconds)</label>
                  <input
                    id="set-watchint"
                    type="number"
                    min={5}
                    max={3600}
                    value={data.watch_interval_seconds}
                    onChange={(e) => setData({ ...data, watch_interval_seconds: parseInt(e.target.value, 10) || 10 })}
                  />
                </div>
              </div>
            </div>
            {data.watch_dir && (
              <div className="field-help" role="status">
                {data.watch_last_scan ? `Last scanned ${formatTimestamp(data.watch_last_scan)}.` : 'Not scanned yet.'}
                {(data.watch_rejected || []).length > 0 && (
                  <ul style={{ margin: '6px 0 0', paddingLeft: 18 }}>
                    {(data.watch_rejected || []).map((r) => (
                      <li key={r.name} style={{ overflowWrap: 'anywhere' }}>
                        <span className="mono">{r.name}</span> was left in place: {r.reason}
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            )}

            <div className="grid-3">
              <div className="field">
                <label htmlFor="set-cap">Repeat-failure cap</label>
                <input
                  id="set-cap"
                  type="number"
                  min={0}
                  max={100}
                  value={data.failure_cap}
                  aria-invalid={Boolean(fieldErrors['set-cap']) || undefined}
                  aria-describedby={fieldErrors['set-cap'] ? 'set-cap-err' : undefined}
                  onChange={(e) => setData({ ...data, failure_cap: parseInt(e.target.value, 10) || 0 })}
                />
                {fieldErrors['set-cap'] && <p id="set-cap-err" className="field-error">{fieldErrors['set-cap']}</p>}
              </div>
              <div className="field">
                <label htmlFor="set-win">Cap window (hours)</label>
                <input
                  id="set-win"
                  type="number"
                  min={1}
                  max={720}
                  value={data.failure_window_hours}
                  aria-invalid={Boolean(fieldErrors['set-win']) || undefined}
                  aria-describedby={fieldErrors['set-win'] ? 'set-win-err' : undefined}
                  onChange={(e) => setData({ ...data, failure_window_hours: parseInt(e.target.value, 10) || 0 })}
                />
                {fieldErrors['set-win'] && <p id="set-win-err" className="field-error">{fieldErrors['set-win']}</p>}
              </div>
              <div className="field">
                <label htmlFor="set-nzbret">NZB retention (days)</label>
                <input
                  id="set-nzbret"
                  type="number"
                  min={0}
                  max={3650}
                  value={data.nzb_retention_days}
                  aria-invalid={Boolean(fieldErrors['set-nzbret']) || undefined}
                  aria-describedby={fieldErrors['set-nzbret'] ? 'set-nzbret-err' : undefined}
                  onChange={(e) => setData({ ...data, nzb_retention_days: parseInt(e.target.value, 10) || 0 })}
                />
                {fieldErrors['set-nzbret'] && <p id="set-nzbret-err" className="field-error">{fieldErrors['set-nzbret']}</p>}
              </div>
            </div>
          </section>

          <section className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <div className="card-header" style={{ marginBottom: 0 }}>
              <div>
                <h2 className="card-title"><IconShield size={16} /> Switches &amp; Rules</h2>
                <p className="card-subtitle">Duplicate downloads, unwanted files, samples, archive passwords and history clean-up.</p>
              </div>
            </div>

            <div className="grid-2">
              <div className="field">
                <label htmlFor="set-dup">When the same NZB is added again</label>
                <select
                  id="set-dup"
                  value={data.duplicate_mode}
                  aria-describedby="set-dup-help"
                  onChange={(e) => setData({ ...data, duplicate_mode: e.target.value as DuplicateMode })}
                >
                  {dupOptions}
                </select>
                <span id="set-dup-help" className="field-help">
                  Matches identical articles in a queued or recent job, such as one release grabbed twice.
                </span>
              </div>
              <div className="field">
                <label htmlFor="set-smartdup">When another release of the same episode or movie arrives</label>
                <select
                  id="set-smartdup"
                  value={data.smart_duplicate_mode}
                  aria-describedby="set-smartdup-help"
                  onChange={(e) => setData({ ...data, smart_duplicate_mode: e.target.value as DuplicateMode })}
                >
                  {dupOptions}
                </select>
                <span id="set-smartdup-help" className="field-help">
                  Matches by title in any quality. Leave off if Sonarr or Radarr upgrade releases, because it stops the upgrade.
                </span>
              </div>
              <div className="field">
                <label htmlFor="set-dupwin">Look back over finished jobs (days, 0 = all)</label>
                <input
                  id="set-dupwin"
                  type="number"
                  min={0}
                  max={3650}
                  value={data.duplicate_window_days}
                  aria-invalid={Boolean(fieldErrors['set-dupwin']) || undefined}
                  aria-describedby={fieldErrors['set-dupwin'] ? 'set-dupwin-err' : undefined}
                  onChange={(e) => setData({ ...data, duplicate_window_days: parseInt(e.target.value, 10) || 0 })}
                />
                {fieldErrors['set-dupwin'] && <p id="set-dupwin-err" className="field-error">{fieldErrors['set-dupwin']}</p>}
              </div>
              <div className="field">
                <label htmlFor="set-unwanted">Unwanted file extensions</label>
                <input
                  id="set-unwanted"
                  type="text"
                  className="mono"
                  placeholder="exe, lnk, scr"
                  value={unwanted}
                  aria-invalid={Boolean(fieldErrors['set-unwanted']) || undefined}
                  aria-describedby={fieldErrors['set-unwanted'] ? 'set-unwanted-err' : 'set-unwanted-help'}
                  onChange={(e) => setUnwanted(e.target.value)}
                />
                <span id="set-unwanted-help" className="field-help">Checked after unpacking, so files inside archives count too.</span>
                {fieldErrors['set-unwanted'] && <p id="set-unwanted-err" className="field-error">{fieldErrors['set-unwanted']}</p>}
              </div>
              <div className="field">
                <label htmlFor="set-unwantedmode">When a release contains one</label>
                <select
                  id="set-unwantedmode"
                  value={data.unwanted_mode}
                  onChange={(e) => setData({ ...data, unwanted_mode: e.target.value as SettingsData['unwanted_mode'] })}
                >
                  <option value="reject">Fail the job (Sonarr/Radarr will try another release)</option>
                  <option value="delete">Delete those files and keep the rest</option>
                </select>
              </div>
              <div className="field">
                <label htmlFor="set-samples">Sample videos</label>
                <select
                  id="set-samples"
                  value={data.ignore_samples}
                  aria-describedby="set-samples-help"
                  onChange={(e) => setData({ ...data, ignore_samples: e.target.value as SettingsData['ignore_samples'] })}
                >
                  <option value="off">Treat as extras (follow the category's keep-extras setting)</option>
                  <option value="delete">Always delete</option>
                </select>
                <span id="set-samples-help" className="field-help">Samples never count as the main file, so they never hold up an import.</span>
              </div>
              <div className="field">
                <label htmlFor="set-pwlist">Saved archive passwords ({data.saved_password_count} saved)</label>
                <textarea
                  id="set-pwlist"
                  className="mono"
                  rows={3}
                  placeholder={newPasswords === null ? 'Saved passwords are never shown. Type a new list to replace them, one per line.' : 'One password per line'}
                  value={newPasswords ?? ''}
                  aria-describedby="set-pwlist-help"
                  onChange={(e) => setNewPasswords(e.target.value)}
                />
                <span id="set-pwlist-help" className="field-help">
                  Tried on encrypted archives before a job waits for a password. Leave untouched to keep the saved list; clear it and save to remove them.
                </span>
              </div>
              <div className="field">
                <label htmlFor="set-histdays">Hide finished history after (days, 0 = keep)</label>
                <input
                  id="set-histdays"
                  type="number"
                  min={0}
                  max={36500}
                  value={data.history_retention_days}
                  aria-invalid={Boolean(fieldErrors['set-histdays']) || undefined}
                  aria-describedby={fieldErrors['set-histdays'] ? 'set-histdays-err' : 'set-hist-help'}
                  onChange={(e) => setData({ ...data, history_retention_days: parseInt(e.target.value, 10) || 0 })}
                />
                {fieldErrors['set-histdays'] && <p id="set-histdays-err" className="field-error">{fieldErrors['set-histdays']}</p>}
              </div>
              <div className="field">
                <label htmlFor="set-histcount">Keep only the newest (rows, 0 = all)</label>
                <input
                  id="set-histcount"
                  type="number"
                  min={0}
                  max={100000}
                  value={data.history_retention_count}
                  aria-invalid={Boolean(fieldErrors['set-histcount']) || undefined}
                  aria-describedby={fieldErrors['set-histcount'] ? 'set-histcount-err' : 'set-hist-help'}
                  onChange={(e) => setData({ ...data, history_retention_count: parseInt(e.target.value, 10) || 0 })}
                />
                <span id="set-hist-help" className="field-help">
                  Only jobs with nothing left on disk are hidden: imported, failed or discarded. Output still waiting for an import stays.
                </span>
                {fieldErrors['set-histcount'] && <p id="set-histcount-err" className="field-error">{fieldErrors['set-histcount']}</p>}
              </div>
            </div>
          </section>

          {/* Section 4: Security & Admin Password */}
          <section className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <div className="card-header" style={{ marginBottom: 0 }}>
              <div>
                <h2 className="card-title"><IconLock size={16} /> Security &amp; Password</h2>
                <p className="card-subtitle">Rotate the Web UI admin password for <strong className="mono">{data.auth_username}</strong>.</p>
              </div>
            </div>

            <div className="field">
              <label htmlFor="set-curpw">Current password</label>
              <div className="input-group">
                <input
                  id="set-curpw"
                  type={showCurPw ? 'text' : 'password'}
                  autoComplete="current-password"
                  value={curPw}
                  aria-invalid={Boolean(fieldErrors['set-curpw']) || undefined}
                  aria-describedby={fieldErrors['set-curpw'] ? 'set-curpw-err' : undefined}
                  onChange={(e) => setCurPw(e.target.value)}
                />
                <button
                  type="button"
                  className="btn btn-sm"
                  aria-pressed={showCurPw}
                  onClick={() => setShowCurPw((v) => !v)}
                >
                  {showCurPw ? 'Hide' : 'Show'}
                </button>
              </div>
              {fieldErrors['set-curpw'] && <p id="set-curpw-err" className="field-error">{fieldErrors['set-curpw']}</p>}
            </div>

            <div className="field">
              <label htmlFor="set-newpw">New password (min 8 characters)</label>
              <div className="input-group">
                <input
                  id="set-newpw"
                  type={showNewPw ? 'text' : 'password'}
                  autoComplete="new-password"
                  value={newPw}
                  aria-invalid={Boolean(fieldErrors['set-newpw']) || undefined}
                  aria-describedby={fieldErrors['set-newpw'] ? 'set-newpw-err' : undefined}
                  onChange={(e) => setNewPw(e.target.value)}
                />
                <button
                  type="button"
                  className="btn btn-sm"
                  aria-pressed={showNewPw}
                  onClick={() => setShowNewPw((v) => !v)}
                >
                  {showNewPw ? 'Hide' : 'Show'}
                </button>
              </div>
              {fieldErrors['set-newpw'] && <p id="set-newpw-err" className="field-error">{fieldErrors['set-newpw']}</p>}
            </div>

            <span className="field-help">
              Changing your password invalidates all other browser sessions immediately while keeping this session signed in.
            </span>
          </section>
        </div>

        {/* Sticky Save Bar */}
        <div className="settings-save-bar">
          <span className="field-help">
            Changes write atomically to <span className="mono">config.toml</span> and live-reload.
          </span>
          <button type="submit" className="btn btn-primary" disabled={saving}>
            <IconCheck size={15} /> {saving ? 'Saving...' : 'Save Settings'}
          </button>
        </div>
      </form>

      <BackupCard onNotify={onNotify} />
    </div>
  );
};

// BackupCard downloads config.toml (without or, after confirming, with its
// secrets) and a diagnostics file that is safe to share.
const BackupCard: React.FC<NotifyProps> = ({ onNotify }) => {
  const [busy, setBusy] = useState('');
  const [confirmSecrets, setConfirmSecrets] = useState(false);
  const run = async (what: string, fn: () => Promise<void>) => {
    setBusy(what);
    try {
      await fn();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Download failed', true);
    } finally {
      setBusy('');
    }
  };
  return (
    <section className="card" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
      <div className="card-header" style={{ marginBottom: 0 }}>
        <div>
          <h2 className="card-title"><IconDownload size={16} /> Backup &amp; Diagnostics</h2>
          <p className="card-subtitle">Save your configuration, or a troubleshooting report to attach to a bug report.</p>
        </div>
      </div>
      <div className="btn-row">
        <button
          type="button"
          className="btn btn-sm"
          disabled={busy !== ''}
          onClick={() => run('config', () => apiDownload('/api/v1/settings/export', 'nzbduck-config.toml'))}
        >
          <IconDownload size={13} /> Export config
        </button>
        <button type="button" className="btn btn-sm" disabled={busy !== ''} onClick={() => setConfirmSecrets(true)}>
          <IconLock size={13} /> Export with secrets
        </button>
        <button
          type="button"
          className="btn btn-sm"
          disabled={busy !== ''}
          onClick={() => run('diag', () => apiDownload('/api/v1/diagnostics', 'nzbduck-diagnostics.json'))}
        >
          <IconTerminal size={13} /> Download diagnostics
        </button>
      </div>
      <span className="field-help">
        The plain export leaves out API keys, passwords and secret URLs. Diagnostics also replace job and feed titles, server
        addresses and usernames with placeholders; they keep folder paths, settings, counts, warnings and recent logs.
      </span>
      <ConfirmDialog
        open={confirmSecrets}
        title="Export config with secrets?"
        description="The file will hold your API keys, server and archive passwords, notification tokens and secret feed and webhook URLs. Keep it somewhere private."
        confirmLabel="Export with secrets"
        busy={busy !== ''}
        onCancel={() => setConfirmSecrets(false)}
        onConfirm={() =>
          run('secrets', () =>
            apiDownload('/api/v1/settings/export', 'nzbduck-config-with-secrets.toml', {
              method: 'POST',
              body: JSON.stringify({ include_secrets: true }),
            }),
          ).then(() => setConfirmSecrets(false))
        }
      />
    </section>
  );
};

export const APIKeysView: React.FC<NotifyProps> = ({ onNotify }) => {
  const [keys, setKeys] = useState<{ api_key: string; nzb_key: string } | null>(null);
  const [reveal, setReveal] = useState(false);
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const [confirmRegen, setConfirmRegen] = useState<'api' | 'nzb' | null>(null);
  const [busy, setBusy] = useState(false);

  const load = async () => {
    try {
      const res = await apiFetch<{ api_key: string; nzb_key: string }>('/api/v1/keys');
      setKeys(res);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed loading API keys', true);
    }
  };

  useEffect(() => {
    load();
  }, []);

  const executeRegen = async () => {
    if (!confirmRegen) return;
    setBusy(true);
    try {
      const res = await apiFetch<{ api_key: string; nzb_key: string }>('/api/v1/keys/regenerate', {
        method: 'POST',
        body: JSON.stringify({ which: confirmRegen }),
      });
      setKeys(res);
      setConfirmRegen(null);
      onNotify(confirmRegen === 'api' ? 'Full API Key regenerated' : 'Add-Only NZB Key regenerated');
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Regeneration failed', true);
    } finally {
      setBusy(false);
    }
  };

  const copyText = async (id: string, val: string, label: string) => {
    try {
      await navigator.clipboard?.writeText(val);
      setCopiedId(id);
      window.setTimeout(() => setCopiedId((cur) => (cur === id ? null : cur)), 2000);
      onNotify(`Copied ${label}`);
    } catch {
      onNotify(`Could not access clipboard for ${label}`, true);
    }
  };

  const sabEndpoint = `${window.location.origin}/api`;
  const sabCompatEndpoint = `${window.location.origin}/sabnzbd/api`;

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">API Keys</h1>
          <p className="page-desc">
            Connect Sonarr, Radarr, Prowlarr, Wizarrd, nzb360, LunaSea, and browser add-ons with scoped SABnzbd-compatible keys.
          </p>
        </div>
        <button
          type="button"
          className="btn btn-sm"
          aria-pressed={reveal}
          onClick={() => setReveal((v) => !v)}
        >
          {reveal ? <><IconEyeOff size={14} /> Hide Keys</> : <><IconEye size={14} /> Show Keys</>}
        </button>
      </div>

      {keys ? (
        <div className="grid-2">
          <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
            <div className="card-header" style={{ marginBottom: 0 }}>
              <div>
                <h2 className="card-title"><IconKey size={16} /> Full API Key</h2>
                <p className="card-subtitle">For Sonarr, Radarr, Prowlarr, Wizarrd, nzb360 &amp; LunaSea</p>
              </div>
              <span className="badge badge-sky">Full Access</span>
            </div>
            <div className="field">
              <label htmlFor="key-api" className="sr-only">Full API Key</label>
              <div className="input-group">
                <input
                  id="key-api"
                  type={reveal ? 'text' : 'password'}
                  readOnly
                  className="mono"
                  value={keys.api_key}
                />
                <button
                  type="button"
                  className="btn btn-primary"
                  onClick={() => copyText('api', keys.api_key, 'Full API Key')}
                >
                  {copiedId === 'api' ? <><IconCheck size={14} /> Copied</> : <><IconCopy size={14} /> Copy</>}
                </button>
              </div>
            </div>
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 10, flexWrap: 'wrap' }}>
              <span className="field-help">Grants full queue, history, category, and status control.</span>
              <button
                type="button"
                className="btn btn-sm btn-danger"
                onClick={() => setConfirmRegen('api')}
              >
                <IconRefresh size={13} /> Regenerate
              </button>
            </div>
          </div>

          <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
            <div className="card-header" style={{ marginBottom: 0 }}>
              <div>
                <h2 className="card-title"><IconShield size={16} /> Add-Only NZB Key</h2>
                <p className="card-subtitle">Restricted to <span className="mono">addfile</span> and <span className="mono">addurl</span> only</p>
              </div>
              <span className="badge badge-green">Scoped</span>
            </div>
            <div className="field">
              <label htmlFor="key-nzb" className="sr-only">Add-Only NZB Key</label>
              <div className="input-group">
                <input
                  id="key-nzb"
                  type={reveal ? 'text' : 'password'}
                  readOnly
                  className="mono"
                  value={keys.nzb_key}
                />
                <button
                  type="button"
                  className="btn"
                  onClick={() => copyText('nzb', keys.nzb_key, 'Add-Only NZB Key')}
                >
                  {copiedId === 'nzb' ? <><IconCheck size={14} /> Copied</> : <><IconCopy size={14} /> Copy</>}
                </button>
              </div>
            </div>
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 10, flexWrap: 'wrap' }}>
              <span className="field-help">Safe for browser add-ons; cannot read history or delete files.</span>
              <button
                type="button"
                className="btn btn-sm btn-danger"
                onClick={() => setConfirmRegen('nzb')}
              >
                <IconRefresh size={13} /> Regenerate
              </button>
            </div>
          </div>
        </div>
      ) : (
        <div className="card empty-state" role="status">Loading API keys...</div>
      )}

      {/* Arr & Mobile Client Endpoint Cheat Sheet */}
      <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
        <div className="card-header" style={{ marginBottom: 0 }}>
          <div>
            <h2 className="card-title"><IconGlobe size={16} /> SABnzbd-Compatible Endpoints</h2>
            <p className="card-subtitle">
              Select <strong>SABnzbd</strong> as the download client in Sonarr, Radarr, Prowlarr, or nzb360 and paste the Full API Key above.
            </p>
          </div>
        </div>

        <div className="grid-2">
          <div className="field">
            <label htmlFor="ep-api">Primary API URL (<span className="mono">/api</span>)</label>
            <div className="input-group">
              <input id="ep-api" type="text" readOnly className="mono" value={sabEndpoint} />
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => copyText('ep-api', sabEndpoint, 'Primary API URL')}
              >
                {copiedId === 'ep-api' ? <><IconCheck size={13} /> Copied</> : <><IconCopy size={13} /> Copy</>}
              </button>
            </div>
          </div>
          <div className="field">
            <label htmlFor="ep-sab">Alias API URL (<span className="mono">/sabnzbd/api</span>)</label>
            <div className="input-group">
              <input id="ep-sab" type="text" readOnly className="mono" value={sabCompatEndpoint} />
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => copyText('ep-sab', sabCompatEndpoint, 'Alias API URL')}
              >
                {copiedId === 'ep-sab' ? <><IconCheck size={13} /> Copied</> : <><IconCopy size={13} /> Copy</>}
              </button>
            </div>
          </div>
        </div>
      </div>

      <ConfirmDialog
        open={confirmRegen !== null}
        title={confirmRegen === 'api' ? 'Regenerate Full API Key?' : 'Regenerate Add-Only NZB Key?'}
        description={
          confirmRegen === 'api'
            ? 'Immediately invalidates the current Full API Key. Update Sonarr, Radarr, Prowlarr, and mobile clients with the new key.'
            : 'Immediately invalidates the current Add-Only NZB Key. Update any browser extensions or scripts using it.'
        }
        confirmLabel="Regenerate Key"
        danger
        busy={busy}
        onCancel={() => setConfirmRegen(null)}
        onConfirm={executeRegen}
      />
    </div>
  );
};

export const LogsView: React.FC<NotifyProps> = ({ onNotify }) => {
  const [entries, setEntries] = useState<LogEntry[]>([]);
  const [filterChip, setFilterChip] = useState<'ALL' | 'ERROR' | 'WARNING' | 'JOBS'>('ALL');
  const [search, setSearch] = useState('');
  const [paused, setPaused] = useState(false);

  const load = async () => {
    try {
      const apiLevel = filterChip === 'ERROR' || filterChip === 'WARNING' ? filterChip : '';
      const q = apiLevel ? `?level=${encodeURIComponent(apiLevel)}&limit=300` : '?limit=300';
      const res = await apiFetch<{ entries: LogEntry[] }>('/api/v1/logs' + q);
      setEntries(res.entries || []);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed loading logs', true);
    }
  };

  useEffect(() => {
    load();
    if (paused) return;
    const id = window.setInterval(() => {
      if (!document.hidden) load();
    }, 4000);
    return () => window.clearInterval(id);
  }, [filterChip, paused]);

  const filtered = useMemo(
    () =>
      entries.filter((e) => {
        if (filterChip === 'JOBS' && !/\b(job|attempt|publish|extract|par2|download|queue|claim)\b/i.test(e.message)) {
          return false;
        }
        if (search.trim() && !e.message.toLowerCase().includes(search.toLowerCase())) {
          return false;
        }
        return true;
      }),
    [entries, filterChip, search],
  );

  const formatLogText = () =>
    filtered.map((e) => `[${formatTimestamp(e.time)}] [${e.level}] ${e.message}`).join('\n');

  const copyLogs = async () => {
    try {
      await navigator.clipboard?.writeText(formatLogText());
      onNotify(`Copied ${filtered.length} log line(s)`);
    } catch {
      onNotify('Could not access clipboard', true);
    }
  };

  const downloadLogs = () => {
    const blob = new Blob([formatLogText() + '\n'], { type: 'text/plain;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = `nzbduck-logs-${new Date().toISOString().slice(0, 19).replace(/[:T]/g, '-')}.log`;
    a.click();
    URL.revokeObjectURL(url);
  };

  const hasFilters = filterChip !== 'ALL' || Boolean(search.trim());

  const chips: Array<{ id: 'ALL' | 'ERROR' | 'WARNING' | 'JOBS'; label: string }> = [
    { id: 'ALL', label: 'All' },
    { id: 'ERROR', label: 'Errors' },
    { id: 'WARNING', label: 'Warnings' },
    { id: 'JOBS', label: 'Jobs' },
  ];

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Logs</h1>
          <p className="page-desc">
            Live daemon &amp; worker stream (API keys, Usenet passwords, and archive passwords scrubbed).
          </p>
        </div>
        <div className="btn-row">
          <button
            type="button"
            className="btn btn-sm"
            aria-pressed={paused}
            onClick={() => setPaused((p) => !p)}
          >
            <span className={`live-dot ${paused ? 'paused' : ''}`} aria-hidden="true" />
            {paused ? <><IconPlay size={13} /> Resume Stream</> : <><IconPause size={13} /> Live Tail</>}
          </button>
          <button type="button" className="btn btn-sm" onClick={load}>
            <IconRefresh size={13} /> Refresh
          </button>
          <button type="button" className="btn btn-sm" disabled={filtered.length === 0} onClick={copyLogs}>
            <IconCopy size={13} /> Copy
          </button>
          <button type="button" className="btn btn-sm" disabled={filtered.length === 0} onClick={downloadLogs}>
            <IconDownload size={13} /> Download
          </button>
        </div>
      </div>

      <div className="controls-bar">
        <div className="m3-seg" role="group" aria-label="Filter log level">
          {chips.map((c) => (
            <button
              key={c.id}
              type="button"
              className={`m3-seg-btn ${filterChip === c.id ? 'active' : ''}`}
              aria-pressed={filterChip === c.id}
              onClick={() => setFilterChip(c.id)}
            >
              {c.label}
            </button>
          ))}
        </div>

        <div className="search-box">
          <IconSearch size={15} />
          <label htmlFor="logs-search" className="sr-only">Filter log messages</label>
          <input
            id="logs-search"
            type="search"
            placeholder="Filter log stream..."
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
        </div>
      </div>

      <div className="log-terminal">
        <div className="log-terminal-bar" role="status">
          <span style={{ display: 'inline-flex', alignItems: 'center', gap: 7 }}>
            <IconTerminal size={13} />
            <span>nzbduckd.log</span>
          </span>
          <span className="tabular">
            {filtered.length} / {entries.length} lines · {paused ? 'paused' : 'live (4s)'}
          </span>
        </div>

        {filtered.length === 0 ? (
          <div className="empty-state" style={{ color: '#909cae' }}>
            <div>{hasFilters ? 'No log entries match the active filters.' : 'No log entries recorded yet.'}</div>
            {hasFilters && (
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => {
                  setSearch('');
                  setFilterChip('ALL');
                }}
              >
                Clear Filters
              </button>
            )}
          </div>
        ) : (
          <div className="log-stream" role="log" aria-label="Daemon log entries">
            {filtered.map((e, i) => (
              <div key={`${e.time}-${i}`} className={`log-line ${e.level}`}>
                <span className="log-time tabular">{formatTimestamp(e.time)}</span>
                <span className={`log-lvl ${e.level}`}>{e.level}</span>
                <span className="log-msg">{e.message}</span>
              </div>
            ))}
          </div>
        )}
      </div>
    </div>
  );
};

export const ImportWizardView: React.FC<NotifyProps & { onApplied: () => void }> = ({ onNotify, onApplied }) => {
  const [source, setSource] = useState('sab');
  const [file, setFile] = useState<File | null>(null);
  const filename = source === 'sab' ? 'sabnzbd.ini' : 'nzbget.conf';
  const [content, setContent] = useState('');
  const [preview, setPreview] = useState<ImportPreview | null>(null);
  const [importServers, setImportServers] = useState(true);
  const [replaceServers, setReplaceServers] = useState(false);
  const [importCategories, setImportCategories] = useState(true);
  const [importNotifications, setImportNotifications] = useState(true);
  const [importMisc, setImportMisc] = useState(true);
  const [importApiKey, setImportApiKey] = useState(false);
  const [importNzbKey, setImportNzbKey] = useState(false);
  const [confirmOverwrite, setConfirmOverwrite] = useState(false);
  const [busy, setBusy] = useState(false);

  const reset = () => {
    setFile(null);
    setContent('');
    setPreview(null);
    setReplaceServers(false);
    setImportApiKey(false);
    setImportNzbKey(false);
    setConfirmOverwrite(false);
  };

  const runPreview = async () => {
    setBusy(true);
    try {
      if (file && file.size > 2 * 1024 * 1024) throw new Error('Select a configuration file under 2 MiB.');
      const raw = file ? await file.text() : content;
      const res = await apiFetch<ImportPreview>(`/api/v1/import/${source}/preview`, {
        method: 'POST',
        body: JSON.stringify({ content: raw }),
      });
      setContent(raw);
      setImportServers(!!res.servers?.length);
      setImportCategories(!!res.categories?.length);
      setImportNotifications(!!res.notifications?.length);
      setImportMisc(source === 'sab' && (res.precheck !== undefined || !!res.rate_limit_bytes));
      setPreview(res);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Could not read settings', true);
    } finally {
      setBusy(false);
    }
  };

  const executeApply = async () => {
    setBusy(true);
    try {
      const res = await apiFetch<{ skipped?: number }>(`/api/v1/import/${source}/apply`, {
        method: 'POST',
        body: JSON.stringify({
          content,
          import_servers: importServers,
          replace_servers: replaceServers,
          import_categories: importCategories,
          import_notifications: importNotifications,
          import_misc: importMisc,
          import_api_key: importApiKey,
          import_nzb_key: importNzbKey,
        }),
      });
      onNotify(
        `Imported settings from ${filename}${res.skipped ? `. Skipped ${res.skipped} server(s) already configured` : ''}`,
      );
      reset();
      onApplied();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Import failed', true);
    } finally {
      setBusy(false);
    }
  };

  const needsConfirm = (importServers && replaceServers) || importApiKey || importNzbKey;
  const overwriteReasons: string[] = [];
  if (importServers && replaceServers) overwriteReasons.push('replace all existing Usenet servers');
  if (importApiKey) overwriteReasons.push('overwrite the NZBduck Full API Key');
  if (importNzbKey) overwriteReasons.push('overwrite the NZBduck Add-Only NZB Key');

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Import settings</h1>
          <p className="page-desc">
            Migrate servers, categories, and optional API keys from SABnzbd or NZBGet with live connection probing before saving.
          </p>
        </div>
      </div>

      {/* 3-Step Visual Progress Header */}
      <ol className="stepper" aria-label="Import workflow steps">
        <li className={`step-pill ${!preview ? 'active' : 'done'}`}>
          {preview && <IconCheck size={13} />}
          <span>1. Upload or Paste</span>
        </li>
        <li className={`step-pill ${preview ? 'active' : ''}`}>
          <span>2. Preview &amp; Probe</span>
        </li>
        <li className="step-pill">
          <span>3. Apply to Config</span>
        </li>
      </ol>

      <div className="alert alert-info">
        <IconInfo />
        <span>
          Existing filesystem roots stay untouched. After importing, bind each new category to an empty directory under Categories.
        </span>
      </div>

      <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
        {preview ? (
          <div className="btn-row" style={{ justifyContent: 'space-between' }}>
            <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
              <span className="badge badge-green"><IconCheck size={12} /> Parsed</span>
              <strong className="mono">{file?.name || filename}</strong>
            </div>
            <button type="button" className="btn btn-sm" disabled={busy} onClick={reset}>
              Choose another file
            </button>
          </div>
        ) : (
          <>
            <div className="grid-2">
              <div className="field">
                <label htmlFor="import-source">Import from</label>
                <select
                  id="import-source"
                  disabled={busy}
                  value={source}
                  onChange={(e) => {
                    reset();
                    setSource(e.target.value);
                  }}
                >
                  <option value="sab">SABnzbd (sabnzbd.ini)</option>
                  <option value="nzbget">NZBGet (nzbget.conf)</option>
                </select>
              </div>
              <div className="field">
                <label htmlFor="import-file">Upload {filename}</label>
                <input
                  key={source}
                  id="import-file"
                  type="file"
                  accept=".ini,.conf,.txt"
                  disabled={busy}
                  onChange={(e) => {
                    const chosen = e.target.files?.[0] || null;
                    setFile(chosen);
                    setContent('');
                  }}
                />
              </div>
            </div>
            {!file && (
              <div className="field">
                <label htmlFor="import-text">Or paste {filename} contents</label>
                <textarea
                  id="import-text"
                  className="mono"
                  disabled={busy}
                  autoComplete="off"
                  spellCheck={false}
                  placeholder={`Paste ${filename} configuration here...`}
                  value={content}
                  onChange={(e) => setContent(e.target.value)}
                />
              </div>
            )}
            <div>
              <button
                type="button"
                className="btn btn-primary"
                disabled={(!file && !content.trim()) || busy}
                onClick={runPreview}
              >
                {busy ? 'Parsing...' : 'Preview Import'}
              </button>
            </div>
          </>
        )}
      </div>

      {preview && (
        <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <h2 className="card-title">Import Preview</h2>

          {(preview.warnings || []).map((w, i) => (
            <div key={i} className="alert alert-warn" role="alert">
              <IconAlert />
              <span>{w}</span>
            </div>
          ))}

          <div className="grid-2">
            <div className="stat-card">
              <div className="stat-label">Servers discovered</div>
              <div className="stat-value tabular">{(preview.servers || []).length}</div>
              {(preview.servers || []).length > 0 && (
                <ul style={{ margin: '8px 0 0', paddingLeft: 18, display: 'flex', flexDirection: 'column', gap: 4 }}>
                  {(preview.servers || []).map((s, i) => (
                    <li key={i} className="field-help">
                      <strong style={{ color: 'var(--text-primary)' }}>{s.name}</strong>{' '}
                      <span className="mono">({s.address})</span> · {s.backup ? 'backup' : 'main'} · {s.connections} conn ·{' '}
                      {s.plaintext ? 'plaintext' : 'TLS'}
                      {!s.enabled && ' · disabled'}
                    </li>
                  ))}
                </ul>
              )}
            </div>
            <div className="stat-card">
              <div className="stat-label">Categories discovered</div>
              <div className="stat-value tabular">{(preview.categories || []).length}</div>
              {(preview.categories || []).length > 0 && (
                <ul style={{ margin: '8px 0 0', paddingLeft: 18, display: 'flex', flexDirection: 'column', gap: 4 }}>
                  {(preview.categories || []).map((c) => (
                    <li key={c.name} className="field-help">
                      <strong style={{ color: 'var(--text-primary)' }}>{c.name}</strong>
                      {c.priority !== undefined && ` (priority ${c.priority})`}
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </div>

          {(preview.notifications || []).length > 0 && (
            <div className="stat-card">
              <div className="stat-label">Notifications discovered</div>
              <div className="stat-value tabular">{(preview.notifications || []).length}</div>
              <ul style={{ margin: '8px 0 0', paddingLeft: 18, display: 'flex', flexDirection: 'column', gap: 4 }}>
                {(preview.notifications || []).map((n) => (
                  <li key={n.id} className="field-help">
                    <strong style={{ color: 'var(--text-primary)' }}>{n.name}</strong> ({n.type})
                    {n.url_masked ? <span className="mono"> · {n.url_masked}</span> : n.smtp_host ? <span className="mono"> · {n.smtp_host}</span> : null}
                    {!n.enabled && ' · disabled'}
                  </li>
                ))}
              </ul>
            </div>
          )}

          {!!preview.servers?.length && <TestAll servers={preview.servers} source={source} content={content} />}

          <fieldset className="field-group" disabled={busy}>
            <legend>Select Sections to Apply</legend>
            <label className="checkbox-row">
              <input
                type="checkbox"
                disabled={!preview.servers?.length}
                checked={importServers}
                onChange={(e) => setImportServers(e.target.checked)}
              />
              <span>Import {(preview.servers || []).length} server(s)</span>
            </label>
            {importServers && (
              <label className="checkbox-row" style={{ marginLeft: 26 }}>
                <input
                  type="checkbox"
                  checked={replaceServers}
                  onChange={(e) => setReplaceServers(e.target.checked)}
                />
                <span>Replace existing servers instead of appending</span>
              </label>
            )}
            <label className="checkbox-row">
              <input
                type="checkbox"
                disabled={!preview.categories?.length}
                checked={importCategories}
                onChange={(e) => setImportCategories(e.target.checked)}
              />
              <span>Import {(preview.categories || []).length} category policy entries (bind empty directories separately)</span>
            </label>
            {(preview.notifications || []).length > 0 && (
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={importNotifications}
                  onChange={(e) => setImportNotifications(e.target.checked)}
                />
                <span>Import {(preview.notifications || []).length} notification channel(s)</span>
              </label>
            )}
            {(preview.precheck !== undefined || !!preview.rate_limit_bytes) && (
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={importMisc}
                  onChange={(e) => setImportMisc(e.target.checked)}
                />
                <span>Import pre-check and speed limit preferences</span>
              </label>
            )}
            {preview.has_api_key && (
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={importApiKey}
                  onChange={(e) => setImportApiKey(e.target.checked)}
                />
                <span>Adopt SAB Full API Key (lets Sonarr/Radarr switch by changing only the port)</span>
              </label>
            )}
            {preview.has_nzb_key && (
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={importNzbKey}
                  onChange={(e) => setImportNzbKey(e.target.checked)}
                />
                <span>Adopt SAB Add-Only NZB Key</span>
              </label>
            )}
          </fieldset>

          <div className="btn-row">
            <button
              type="button"
              className="btn btn-primary"
              disabled={busy || !(importServers || importCategories || importNotifications || importMisc || importApiKey || importNzbKey)}
              onClick={() => {
                if (needsConfirm) setConfirmOverwrite(true);
                else executeApply();
              }}
            >
              <IconCheck size={15} /> {busy ? 'Applying...' : 'Apply Import'}
            </button>
          </div>
        </div>
      )}

      <ConfirmDialog
        open={confirmOverwrite}
        title="Confirm Overwriting Existing Settings"
        description={`This import will ${overwriteReasons.join(', ')}. Existing clients using replaced keys will need to match the imported key. Continue?`}
        confirmLabel="Apply Import"
        danger
        busy={busy}
        onCancel={() => setConfirmOverwrite(false)}
        onConfirm={executeApply}
      />
    </div>
  );
};
