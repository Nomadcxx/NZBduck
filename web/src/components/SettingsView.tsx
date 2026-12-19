import React, { useEffect, useRef, useState } from 'react';
import {
  apiFetch,
  formatTimestamp,
  LogEntry,
  ImportPreview,
  setCSRFToken,
  SettingsView as SettingsData,
} from '../api';
import { IconAlert, IconCheck, IconCopy, IconPause, IconPlay, IconRefresh } from '../icons';
import { ConfirmDialog, ErrorSummary, FormFieldError } from './Modal';
import { TestAll } from './ServersView';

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
            allow_private_urls: allowPriv
              .split(/[\n,]/)
              .map((v) => v.trim())
              .filter(Boolean),
            current_password: curPw,
            new_password: newPw,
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

      <form className="card" onSubmit={save} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
        <ErrorSummary errors={errorList} summaryRef={errorSummaryRef} />

        <div className="grid-2">
          <div className="field">
            <label htmlFor="set-statedir">State directory (read-only)</label>
            <input id="set-statedir" type="text" readOnly className="mono" value={data.state_dir} />
          </div>
          <div className="field">
            <label htmlFor="set-dlroot">Download root (bound, read-only)</label>
            <input id="set-dlroot" type="text" readOnly className="mono" value={data.download_root || 'Not bound'} />
          </div>
        </div>

        <div className="grid-3">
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
              <span id="set-floor-help" className="field-help">New allocations pause before pushing any filesystem below this floor.</span>
            )}
          </div>
          <div className="field">
            <label htmlFor="set-rate">Global speed limit (MiB/s, 0 = unlimited)</label>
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
              <span id="set-listen-help" className="field-help">Default loopback 127.0.0.1:8080. Separate several addresses with commas, such as 127.0.0.1:8080,172.17.0.1:8080 for Docker containers on this host. Restart to apply.</span>
            )}
          </div>
        </div>

        <label className="checkbox-row">
          <input
            type="checkbox"
            checked={data.precheck}
            onChange={(e) => setData({ ...data, precheck: e.target.checked })}
          />
          <span>Enable pipelined STAT pre-check before downloading articles</span>
        </label>

        <div className="grid-3">
          <div className="field">
            <label htmlFor="set-cap">Repeat-failure cap (0 = disabled)</label>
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
            <label htmlFor="set-win">Failure cap window (hours)</label>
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
            <label htmlFor="set-nzbret">NZB blob retry retention (days, 0 = keep)</label>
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
              Only removes .nzb files after committing into SQLite. Must not overlap NZBduck state, download, or category roots.
            </span>
          </div>
          <div className="field">
            <label htmlFor="set-watchcat">Watch folder default category</label>
            <input
              id="set-watchcat"
              type="text"
              placeholder="default"
              value={data.watch_category}
              onChange={(e) => setData({ ...data, watch_category: e.target.value })}
            />
          </div>
        </div>

        <div className="field">
          <label htmlFor="set-allowpriv">Allowed private URL destinations for addurl (one IP, CIDR, or host per line)</label>
          <textarea
            id="set-allowpriv"
            className="mono"
            placeholder={'127.0.0.1\n192.168.1.0/24\nprowlarr.local'}
            value={allowPriv}
            aria-describedby="set-allowpriv-help"
            onChange={(e) => setAllowPriv(e.target.value)}
          />
          <span id="set-allowpriv-help" className="field-help">
            Private, loopback, and link-local destinations are blocked by default to prevent SSRF.
          </span>
        </div>

        <fieldset className="field-group">
          <legend>Change Web UI Password (Optional)</legend>
          <div className="grid-2">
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
          </div>
          <span className="field-help">
            Changing your password invalidates all other browser sessions immediately while keeping this session signed in.
          </span>
        </fieldset>

        <div className="btn-row" style={{ justifyContent: 'flex-end' }}>
          <button type="submit" className="btn btn-primary" disabled={saving}>
            {saving ? 'Saving...' : 'Save Settings'}
          </button>
        </div>
      </form>
    </div>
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
            Authenticate Sonarr, Radarr, Prowlarr, nzb360, LunaSea, and browser add-ons with scoped SABnzbd-compatible keys.
          </p>
        </div>
        <button
          type="button"
          className="btn btn-sm"
          aria-pressed={reveal}
          onClick={() => setReveal((v) => !v)}
        >
          {reveal ? 'Hide Keys' : 'Show Keys'}
        </button>
      </div>

      {keys ? (
        <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
          <div className="field">
            <label htmlFor="key-api">Full API Key (Sonarr, Radarr, Prowlarr, nzb360, LunaSea)</label>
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
                className="btn"
                onClick={() => copyText('api', keys.api_key, 'Full API Key')}
              >
                {copiedId === 'api' ? <><IconCheck /> Copied</> : <><IconCopy /> Copy</>}
              </button>
              <button
                type="button"
                className="btn btn-danger"
                onClick={() => setConfirmRegen('api')}
              >
                <IconRefresh /> Regenerate
              </button>
            </div>
            <span className="field-help">Grants full queue, history, category, and status control via SAB and native APIs.</span>
          </div>

          <div className="field">
            <label htmlFor="key-nzb">Add-Only NZB Key (restricted to addfile and addurl only)</label>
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
                {copiedId === 'nzb' ? <><IconCheck /> Copied</> : <><IconCopy /> Copy</>}
              </button>
              <button
                type="button"
                className="btn btn-danger"
                onClick={() => setConfirmRegen('nzb')}
              >
                <IconRefresh /> Regenerate
              </button>
            </div>
            <span className="field-help">Safe for browser extensions and bookmarklets; cannot read history, delete files, or modify settings.</span>
          </div>
        </div>
      ) : (
        <div className="card empty-state" role="status">Loading API keys...</div>
      )}

      <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
        <h2 className="card-title">SABnzbd-Compatible Endpoints</h2>
        <div className="grid-2">
          <div className="field">
            <label htmlFor="ep-api">Primary API URL</label>
            <div className="input-group">
              <input id="ep-api" type="text" readOnly className="mono" value={sabEndpoint} />
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => copyText('ep-api', sabEndpoint, 'Primary API URL')}
              >
                {copiedId === 'ep-api' ? <><IconCheck /> Copied</> : <><IconCopy /> Copy</>}
              </button>
            </div>
          </div>
          <div className="field">
            <label htmlFor="ep-sab">Alias API URL (/sabnzbd/api)</label>
            <div className="input-group">
              <input id="ep-sab" type="text" readOnly className="mono" value={sabCompatEndpoint} />
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => copyText('ep-sab', sabCompatEndpoint, 'Alias API URL')}
              >
                {copiedId === 'ep-sab' ? <><IconCheck /> Copied</> : <><IconCopy /> Copy</>}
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
  const [level, setLevel] = useState('');
  const [search, setSearch] = useState('');
  const [paused, setPaused] = useState(false);

  const load = async () => {
    try {
      const q = level ? `?level=${encodeURIComponent(level)}&limit=300` : '?limit=300';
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
  }, [level, paused]);

  const filtered = entries.filter((e) => !search.trim() || e.message.toLowerCase().includes(search.toLowerCase()));
  const hasFilters = Boolean(level || search.trim());

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Logs</h1>
          <p className="page-desc">
            Recent daemon and worker activity (API keys, Usenet passwords, and archive passwords scrubbed).
          </p>
        </div>
        <div className="btn-row">
          <label htmlFor="logs-search" className="sr-only">Filter log messages</label>
          <input
            id="logs-search"
            type="text"
            placeholder="Filter logs..."
            value={search}
            onChange={(e) => setSearch(e.target.value)}
          />
          <label htmlFor="logs-level" className="sr-only">Log level</label>
          <select id="logs-level" value={level} onChange={(e) => setLevel(e.target.value)}>
            <option value="">All levels</option>
            <option value="INFO">Info</option>
            <option value="WARNING">Warning</option>
            <option value="ERROR">Error</option>
          </select>
          {hasFilters && (
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => {
                setSearch('');
                setLevel('');
              }}
            >
              Clear Filters
            </button>
          )}
          <button
            type="button"
            className="btn btn-sm"
            aria-pressed={paused}
            onClick={() => setPaused((p) => !p)}
          >
            {paused ? <><IconPlay /> Resume Stream</> : <><IconPause /> Pause Stream</>}
          </button>
          <button type="button" className="btn btn-sm" onClick={load}>
            <IconRefresh /> Refresh
          </button>
        </div>
      </div>

      <div className="card">
        <div className="card-header">
          <span className="field-help tabular" role="status">
            Showing {filtered.length} of {entries.length} log entries
            {paused ? ' · Live refresh paused' : ' · Auto-refreshing every 4s'}
          </span>
        </div>
        {filtered.length === 0 ? (
          <div className="empty-state">
            <div>{hasFilters ? 'No log entries match the active filters.' : 'No log entries yet.'}</div>
            {hasFilters && (
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => {
                  setSearch('');
                  setLevel('');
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
                  <th scope="col">Time</th>
                  <th scope="col">Level</th>
                  <th scope="col">Message</th>
                </tr>
              </thead>
              <tbody>
                {filtered.map((e, i) => (
                  <tr key={`${e.time}-${i}`}>
                    <td className="tabular mono" style={{ whiteSpace: 'nowrap' }}>{formatTimestamp(e.time)}</td>
                    <td>
                      <span
                        className={
                          e.level === 'ERROR'
                            ? 'badge badge-rose'
                            : e.level === 'WARNING'
                              ? 'badge badge-amber'
                              : 'badge badge-muted'
                        }
                      >
                        {e.level === 'ERROR' || e.level === 'WARNING' ? <IconAlert size={13} /> : null}
                        {e.level}
                      </span>
                    </td>
                    <td className="mono">{e.message}</td>
                  </tr>
                ))}
              </tbody>
            </table>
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
          import_misc: importMisc,
          import_api_key: importApiKey,
          import_nzb_key: importNzbKey,
        }),
      });
      onNotify(`Imported settings from ${filename}${res.skipped ? `. Skipped ${res.skipped} server(s) already configured` : ''}`);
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
            Preview providers and categories from SABnzbd or NZBGet. Test the connections before saving.
          </p>
        </div>
      </div>

      <div className="alert alert-info">
        <IconAlert />
        <span>
          Existing paths stay unchanged. Bind each new category to an empty folder under Categories.
        </span>
      </div>

      <div className="card" style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
        {preview ? (
          <div className="btn-row">
            <strong>{file?.name || filename}</strong>
            <button type="button" className="btn" disabled={busy} onClick={reset}>Choose another file</button>
          </div>
        ) : (
          <>
            <div className="field">
              <label htmlFor="import-source">Import from</label>
              <select id="import-source" disabled={busy} value={source} onChange={e => {
                reset();
                setSource(e.target.value);
              }}>
                <option value="sab">SABnzbd (sabnzbd.ini)</option>
                <option value="nzbget">NZBGet (nzbget.conf)</option>
              </select>
            </div>
            <div className="field">
              <label htmlFor="import-file">Upload {filename}</label>
              <input key={source} id="import-file" type="file" accept=".ini,.conf,.txt" disabled={busy}
                onChange={e => {
                  const chosen = e.target.files?.[0] || null;
                  setFile(chosen);
                  setContent('');
                }} />
            </div>
            {!file && (
              <div className="field">
                <label htmlFor="import-text">Or paste {filename} contents</label>
                <textarea id="import-text" className="mono" disabled={busy} autoComplete="off" spellCheck={false}
                  value={content} onChange={e => setContent(e.target.value)} />
              </div>
            )}
            <div>
              <button type="button" className="btn btn-primary" disabled={(!file && !content.trim()) || busy} onClick={runPreview}>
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
                <ul style={{ margin: '6px 0 0', paddingLeft: 18 }}>
                  {(preview.servers || []).map((s, i) => (
                    <li key={i} className="field-help">
                      <strong>{s.name}</strong> ({s.address}, {s.backup ? 'backup' : 'main'}, {s.connections} conn, {s.plaintext ? 'plaintext' : 'TLS'}{!s.enabled && ', disabled'})
                    </li>
                  ))}
                </ul>
              )}
            </div>
            <div className="stat-card">
              <div className="stat-label">Categories discovered</div>
              <div className="stat-value tabular">{(preview.categories || []).length}</div>
              {(preview.categories || []).length > 0 && (
                <ul style={{ margin: '6px 0 0', paddingLeft: 18 }}>
                  {(preview.categories || []).map((c) => (
                    <li key={c.name} className="field-help">
                      <strong>{c.name}</strong>{c.priority !== undefined && ` (priority ${c.priority})`}
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </div>

          {!!preview.servers?.length && <TestAll servers={preview.servers} source={source} content={content} />}

          <fieldset className="field-group" disabled={busy}>
            <legend>Select Sections to Apply</legend>
            <label className="checkbox-row">
              <input type="checkbox" disabled={!preview.servers?.length} checked={importServers} onChange={(e) => setImportServers(e.target.checked)} />
              <span>Import {(preview.servers || []).length} server(s)</span>
            </label>
            {importServers && (
              <label className="checkbox-row" style={{ marginLeft: 24 }}>
                <input type="checkbox" checked={replaceServers} onChange={(e) => setReplaceServers(e.target.checked)} />
                <span>Replace existing servers instead of appending</span>
              </label>
            )}
            <label className="checkbox-row">
              <input type="checkbox" disabled={!preview.categories?.length} checked={importCategories} onChange={(e) => setImportCategories(e.target.checked)} />
              <span>Import {(preview.categories || []).length} category policy entries (bind empty directories separately)</span>
            </label>
            {(preview.precheck !== undefined || !!preview.rate_limit_bytes) && (
              <label className="checkbox-row">
                <input type="checkbox" checked={importMisc} onChange={(e) => setImportMisc(e.target.checked)} />
                <span>Import pre-check and speed limit preferences</span>
              </label>
            )}
            {preview.has_api_key && (
              <label className="checkbox-row">
                <input type="checkbox" checked={importApiKey} onChange={(e) => setImportApiKey(e.target.checked)} />
                <span>Adopt SAB Full API Key (lets Sonarr/Radarr switch by changing only the port)</span>
              </label>
            )}
            {preview.has_nzb_key && (
              <label className="checkbox-row">
                <input type="checkbox" checked={importNzbKey} onChange={(e) => setImportNzbKey(e.target.checked)} />
                <span>Adopt SAB Add-Only NZB Key</span>
              </label>
            )}
          </fieldset>

          <div className="btn-row">
            <button
              type="button"
              className="btn btn-primary"
              disabled={busy || !(importServers || importCategories || importMisc || importApiKey || importNzbKey)}
              onClick={() => {
                if (needsConfirm) setConfirmOverwrite(true);
                else executeApply();
              }}
            >
              <IconCheck /> {busy ? 'Applying...' : 'Apply Import'}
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
