import React, { useRef, useState } from 'react';
import { APIError, apiFetch, setCSRFToken } from '../api';
import { IconAlert, IconCheck, IconCopy, IconImport, IconLock, IconMoon, IconSun } from '../icons';
import { BrandIcon, BrandWordmark, SpectrumBar } from './Brand';
import { ErrorSummary, FormFieldError } from './Modal';

interface AuthDone {
  username: string;
  csrf_token: string;
}

interface ThemeControlProps {
  theme: 'dark' | 'light';
  onToggleTheme: () => void;
}

export const LoginScreen: React.FC<{ onSuccess: (a: AuthDone) => void } & ThemeControlProps> = ({
  onSuccess,
  theme,
  onToggleTheme,
}) => {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [showPw, setShowPw] = useState(false);
  const [error, setError] = useState('');
  const [rateLimited, setRateLimited] = useState(false);
  const [busy, setBusy] = useState(false);
  const alertRef = useRef<HTMLDivElement>(null);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError('');
    setRateLimited(false);
    if (!username.trim() || !password) {
      setError('Enter both your username and password.');
      window.requestAnimationFrame(() => alertRef.current?.focus());
      return;
    }
    setBusy(true);
    try {
      const res = await apiFetch<AuthDone>('/api/v1/auth/login', {
        method: 'POST',
        body: JSON.stringify({ username: username.trim(), password }),
      });
      setCSRFToken(res.csrf_token);
      onSuccess(res);
    } catch (err) {
      if (err instanceof APIError && err.status === 429) {
        setRateLimited(true);
        setError('Too many failed sign-in attempts. Wait 60 seconds before trying again.');
      } else {
        setError(err instanceof Error ? err.message : 'Sign-in failed');
      }
      window.requestAnimationFrame(() => alertRef.current?.focus());
    } finally {
      setBusy(false);
    }
  };

  return (
    <>
      <SpectrumBar />
      <main className="auth-center">
        <form
          className="auth-card auth-card-compact"
          onSubmit={submit}
          noValidate
          aria-labelledby="login-heading"
        >
          <SpectrumBar className="spectrum-bar-inline" />
          <div className="auth-card-inner">
            <div className="auth-hero-top">
              <div className="auth-theme-corner">
                <button
                  type="button"
                  className="btn btn-xs"
                  aria-pressed={theme === 'light'}
                  aria-label={
                    theme === 'dark'
                      ? 'Switch to RubberDuck Daylight light theme'
                      : 'Switch to DarkDuck Obsidian dark theme'
                  }
                  onClick={onToggleTheme}
                >
                  {theme === 'dark' ? <IconSun size={13} /> : <IconMoon size={13} />}
                  <span>{theme === 'dark' ? 'Daylight' : 'Obsidian'}</span>
                </button>
              </div>
              <BrandIcon size={64} />
              <div>
                <h1 id="login-heading" className="page-title auth-wordmark-lg">
                  <BrandWordmark />
                </h1>
                <p className="page-desc" style={{ marginTop: 4 }}>
                  Sign in to your local Usenet operations console
                </p>
              </div>
            </div>

            {error && (
              <div
                ref={alertRef}
                id="login-error"
                className={`alert ${rateLimited ? 'alert-warn' : 'alert-error'}`}
                role="alert"
                tabIndex={-1}
              >
                <IconAlert />
                <span>{error}</span>
              </div>
            )}

            <div className="field">
              <label htmlFor="login-user">Username *</label>
              <input
                id="login-user"
                name="username"
                type="text"
                autoComplete="username"
                required
                aria-invalid={Boolean(error)}
                aria-describedby={error ? 'login-error' : undefined}
                value={username}
                onChange={(e) => setUsername(e.target.value)}
              />
            </div>

            <div className="field">
              <label htmlFor="login-pass">Password *</label>
              <div className="input-group">
                <input
                  id="login-pass"
                  name="password"
                  type={showPw ? 'text' : 'password'}
                  autoComplete="current-password"
                  required
                  aria-invalid={Boolean(error)}
                  aria-describedby={error ? 'login-error' : undefined}
                  value={password}
                  onChange={(e) => setPassword(e.target.value)}
                />
                <button
                  type="button"
                  className="btn"
                  aria-pressed={showPw}
                  aria-label={showPw ? 'Hide password' : 'Show password'}
                  onClick={() => setShowPw((v) => !v)}
                >
                  {showPw ? 'Hide' : 'Show'}
                </button>
              </div>
              <span className="field-help">Password managers and paste are supported.</span>
            </div>

            <button type="submit" className="btn btn-primary" disabled={busy} style={{ width: '100%' }}>
              <IconLock size={15} />
              {busy ? 'Signing in...' : 'Sign in'}
            </button>
          </div>
        </form>
      </main>
    </>
  );
};

interface SetupResp {
  username: string;
  csrf_token: string;
  api_key: string;
  nzb_key: string;
  listen: string;
  restart_required: boolean;
}

export const FirstRunWizard: React.FC<
  {
    initialized: boolean;
    defaultListen: string;
    onComplete: (a: AuthDone, openImport?: boolean) => void;
  } & ThemeControlProps
> = ({ initialized, defaultListen, onComplete, theme, onToggleTheme }) => {
  const [step, setStep] = useState<1 | 2 | 3>(1);
  const [username, setUsername] = useState('admin');
  const [password, setPassword] = useState('');
  const [confirmPw, setConfirmPw] = useState('');
  const [showPw, setShowPw] = useState(false);
  const [lanAccess, setLanAccess] = useState(false);
  const [listen, setListen] = useState(defaultListen || '127.0.0.1:8080');
  const [downloadRoot, setDownloadRoot] = useState('');
  const [floorGiB, setFloorGiB] = useState('2');
  const [precheck, setPrecheck] = useState(true);
  const [tvPath, setTvPath] = useState('');
  const [moviesPath, setMoviesPath] = useState('');
  const [defaultPath, setDefaultPath] = useState('');
  const [fieldErrors, setFieldErrors] = useState<FormFieldError[]>([]);
  const [busy, setBusy] = useState(false);
  const [done, setDone] = useState<SetupResp | null>(null);
  const [copiedKey, setCopiedKey] = useState<string>('');
  const summaryRef = useRef<HTMLDivElement>(null);

  const errorFor = (id: string) => fieldErrors.find((e) => e.fieldId === id)?.message;
  const focusSummary = () => window.requestAnimationFrame(() => summaryRef.current?.focus());

  const toggleLan = (enabled: boolean) => {
    setLanAccess(enabled);
    const port = listen.includes(':') ? listen.split(':').pop() || '8080' : '8080';
    setListen(enabled ? `0.0.0.0:${port}` : `127.0.0.1:${port}`);
  };

  const nextStep = (e: React.FormEvent) => {
    e.preventDefault();
    const errs: FormFieldError[] = [];
    const u = username.trim();
    if (!u || /\s/.test(u) || u.length > 64) {
      errs.push({ fieldId: 'setup-user', message: 'Username must be 1–64 non-space characters.' });
    }
    if (password.length < 8) {
      errs.push({ fieldId: 'setup-pw', message: 'Password must be at least 8 characters.' });
    }
    if (password !== confirmPw) {
      errs.push({ fieldId: 'setup-pw2', message: 'Password confirmation does not match.' });
    }
    if (!listen.trim().includes(':')) {
      errs.push({ fieldId: 'setup-listen', message: 'Listen address must be host:port (for example 127.0.0.1:8080).' });
    }
    if (errs.length > 0) {
      setFieldErrors(errs);
      focusSummary();
      return;
    }
    setFieldErrors([]);
    setStep(2);
  };

  const finishSetup = async (e: React.FormEvent) => {
    e.preventDefault();
    const errs: FormFieldError[] = [];
    const floorNum = parseFloat(floorGiB);
    if (!Number.isFinite(floorNum) || floorNum < 0.01) {
      errs.push({ fieldId: 'setup-floor', message: 'Safety floor must be a positive number in GiB (e.g. 2).' });
    }
    if (!initialized && !downloadRoot.trim() && (defaultPath.trim() || tvPath.trim() || moviesPath.trim())) {
      errs.push({ fieldId: 'setup-dlroot', message: 'Provide a download root before binding category completion directories.' });
    }
    if (errs.length > 0) {
      setFieldErrors(errs);
      focusSummary();
      return;
    }
    setFieldErrors([]);
    setBusy(true);
    try {
      const categories: Array<{ name: string; path: string }> = [];
      if (defaultPath.trim()) categories.push({ name: 'default', path: defaultPath.trim() });
      if (tvPath.trim()) categories.push({ name: 'tv', path: tvPath.trim() });
      if (moviesPath.trim()) categories.push({ name: 'movies', path: moviesPath.trim() });

      const res = await apiFetch<SetupResp>('/api/v1/setup', {
        method: 'POST',
        body: JSON.stringify({
          username: username.trim(),
          password,
          listen: listen.trim(),
          download_root: initialized ? '' : downloadRoot.trim(),
          floor_bytes: Math.round(floorNum * 1024 * 1024 * 1024),
          precheck,
          categories,
        }),
      });
      setCSRFToken(res.csrf_token);
      setDone(res);
      setStep(3);
    } catch (err) {
      setFieldErrors([{ fieldId: '', message: err instanceof Error ? err.message : 'Setup failed' }]);
      focusSummary();
    } finally {
      setBusy(false);
    }
  };

  const copyValue = async (which: string, val: string) => {
    try {
      await navigator.clipboard?.writeText(val);
      setCopiedKey(which);
      window.setTimeout(() => setCopiedKey((cur) => (cur === which ? '' : cur)), 2200);
    } catch {
      // Fallback: user can copy manually from read-only input
    }
  };

  const steps = [
    { n: 1 as const, label: '1. Admin Account' },
    { n: 2 as const, label: '2. Storage Roots' },
    { n: 3 as const, label: '3. Ready' },
  ];

  return (
    <>
      <SpectrumBar />
      <main className="auth-center">
        <div className="auth-card" role="region" aria-labelledby="setup-heading">
          <SpectrumBar className="spectrum-bar-inline" />
          <div className="auth-card-inner">
            <div className="auth-hero-top">
              <div className="auth-theme-corner">
                <button
                  type="button"
                  className="btn btn-xs"
                  aria-pressed={theme === 'light'}
                  aria-label={
                    theme === 'dark'
                      ? 'Switch to RubberDuck Daylight light theme'
                      : 'Switch to DarkDuck Obsidian dark theme'
                  }
                  onClick={onToggleTheme}
                >
                  {theme === 'dark' ? <IconSun size={13} /> : <IconMoon size={13} />}
                  <span>{theme === 'dark' ? 'Daylight' : 'Obsidian'}</span>
                </button>
              </div>
              <BrandIcon size={64} />
              <div>
                <h1 id="setup-heading" className="page-title auth-wordmark-lg">
                  <BrandWordmark />
                </h1>
                <p className="page-desc" style={{ marginTop: 4 }}>
                  First-run setup — configure admin access, listener, and isolated roots
                </p>
              </div>
            </div>

            <ol className="stepper" aria-label="Setup steps">
              {steps.map((s) => (
                <li
                  key={s.n}
                  className={`step-pill ${step === s.n ? 'active' : step > s.n ? 'done' : ''}`}
                  aria-current={step === s.n ? 'step' : undefined}
                >
                  {step > s.n && <IconCheck size={13} />}
                  <span>{s.label}</span>
                </li>
              ))}
            </ol>

            <ErrorSummary errors={fieldErrors} summaryRef={summaryRef} />

            {step === 1 && (
              <form onSubmit={nextStep} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
                <div className="field">
                  <label htmlFor="setup-user">Admin username *</label>
                  <input
                    id="setup-user"
                    type="text"
                    autoComplete="username"
                    required
                    aria-invalid={Boolean(errorFor('setup-user'))}
                    aria-describedby={errorFor('setup-user') ? 'setup-user-err' : undefined}
                    value={username}
                    onChange={(e) => setUsername(e.target.value)}
                  />
                  {errorFor('setup-user') && <p id="setup-user-err" className="field-error">{errorFor('setup-user')}</p>}
                </div>

                <div className="field">
                  <label htmlFor="setup-pw">Admin password * (min 8 characters)</label>
                  <div className="input-group">
                    <input
                      id="setup-pw"
                      type={showPw ? 'text' : 'password'}
                      autoComplete="new-password"
                      required
                      minLength={8}
                      aria-invalid={Boolean(errorFor('setup-pw'))}
                      aria-describedby={errorFor('setup-pw') ? 'setup-pw-err' : undefined}
                      value={password}
                      onChange={(e) => setPassword(e.target.value)}
                    />
                    <button
                      type="button"
                      className="btn"
                      aria-pressed={showPw}
                      aria-label={showPw ? 'Hide passwords' : 'Show passwords'}
                      onClick={() => setShowPw((v) => !v)}
                    >
                      {showPw ? 'Hide' : 'Show'}
                    </button>
                  </div>
                  {errorFor('setup-pw') && <p id="setup-pw-err" className="field-error">{errorFor('setup-pw')}</p>}
                </div>

                <div className="field">
                  <label htmlFor="setup-pw2">Confirm password *</label>
                  <input
                    id="setup-pw2"
                    type={showPw ? 'text' : 'password'}
                    autoComplete="new-password"
                    required
                    minLength={8}
                    aria-invalid={Boolean(errorFor('setup-pw2'))}
                    aria-describedby={errorFor('setup-pw2') ? 'setup-pw2-err' : undefined}
                    value={confirmPw}
                    onChange={(e) => setConfirmPw(e.target.value)}
                  />
                  {errorFor('setup-pw2') && <p id="setup-pw2-err" className="field-error">{errorFor('setup-pw2')}</p>}
                </div>

                <label className="checkbox-row">
                  <input type="checkbox" checked={lanAccess} onChange={(e) => toggleLan(e.target.checked)} />
                  <span>Enable LAN access (bind 0.0.0.0 — always paired with password authentication)</span>
                </label>

                <div className="field">
                  <label htmlFor="setup-listen">Listen address *</label>
                  <input
                    id="setup-listen"
                    type="text"
                    className="mono"
                    aria-invalid={Boolean(errorFor('setup-listen'))}
                    aria-describedby={errorFor('setup-listen') ? 'setup-listen-err setup-listen-help' : 'setup-listen-help'}
                    value={listen}
                    onChange={(e) => setListen(e.target.value)}
                  />
                  {errorFor('setup-listen') && <p id="setup-listen-err" className="field-error">{errorFor('setup-listen')}</p>}
                  <span id="setup-listen-help" className="field-help">
                    Defaults to localhost (127.0.0.1:8080). Changing this takes effect after restarting NZBduck.
                  </span>
                </div>

                <button type="submit" className="btn btn-primary" style={{ width: '100%' }}>
                  Continue to Storage Roots
                </button>
              </form>
            )}

            {step === 2 && (
              <form onSubmit={finishSetup} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
                {!initialized && (
                  <div className="field">
                    <label htmlFor="setup-dlroot">Download root directory (optional now)</label>
                    <input
                      id="setup-dlroot"
                      type="text"
                      className="mono"
                      placeholder="/srv/nzbduck/work"
                      aria-invalid={Boolean(errorFor('setup-dlroot'))}
                      aria-describedby={errorFor('setup-dlroot') ? 'setup-dlroot-err setup-dlroot-help' : 'setup-dlroot-help'}
                      value={downloadRoot}
                      onChange={(e) => setDownloadRoot(e.target.value)}
                    />
                    {errorFor('setup-dlroot') && <p id="setup-dlroot-err" className="field-error">{errorFor('setup-dlroot')}</p>}
                    <span id="setup-dlroot-help" className="field-help">
                      Must exist, be empty, owned by the service user, mode 0700, and separate from the state directory.
                    </span>
                  </div>
                )}

                <div className="grid-2">
                  <div className="field">
                    <label htmlFor="setup-floor">Safety floor (GiB) *</label>
                    <input
                      id="setup-floor"
                      type="number"
                      step="0.5"
                      min="0.1"
                      aria-invalid={Boolean(errorFor('setup-floor'))}
                      aria-describedby={errorFor('setup-floor') ? 'setup-floor-err' : undefined}
                      value={floorGiB}
                      onChange={(e) => setFloorGiB(e.target.value)}
                    />
                    {errorFor('setup-floor') && <p id="setup-floor-err" className="field-error">{errorFor('setup-floor')}</p>}
                  </div>
                  <div className="field" style={{ justifyContent: 'flex-end' }}>
                    <label className="checkbox-row">
                      <input type="checkbox" checked={precheck} onChange={(e) => setPrecheck(e.target.checked)} />
                      <span>Enable STAT article pre-check</span>
                    </label>
                  </div>
                </div>

                <div className="field">
                  <label htmlFor="setup-def">Default completion directory (optional)</label>
                  <input
                    id="setup-def"
                    type="text"
                    className="mono"
                    placeholder="/srv/nzbduck/complete/default"
                    value={defaultPath}
                    onChange={(e) => setDefaultPath(e.target.value)}
                  />
                </div>

                <div className="grid-2">
                  <div className="field">
                    <label htmlFor="setup-tv">TV completion directory (optional)</label>
                    <input
                      id="setup-tv"
                      type="text"
                      className="mono"
                      placeholder="/srv/nzbduck/complete/tv"
                      value={tvPath}
                      onChange={(e) => setTvPath(e.target.value)}
                    />
                  </div>
                  <div className="field">
                    <label htmlFor="setup-mov">Movies completion directory (optional)</label>
                    <input
                      id="setup-mov"
                      type="text"
                      className="mono"
                      placeholder="/srv/nzbduck/complete/movies"
                      value={moviesPath}
                      onChange={(e) => setMoviesPath(e.target.value)}
                    />
                  </div>
                </div>

                <span className="field-help">
                  Cross-device category roots with private staging or per-category work directories can be bound anytime under Categories.
                </span>

                <div className="btn-row" style={{ justifyContent: 'space-between' }}>
                  <button type="button" className="btn" onClick={() => { setFieldErrors([]); setStep(1); }}>
                    Back
                  </button>
                  <button type="submit" className="btn btn-primary" disabled={busy}>
                    {busy ? 'Applying setup...' : 'Complete Setup'}
                  </button>
                </div>
              </form>
            )}

            {step === 3 && done && (
              <div style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
                <div className="alert alert-ok" role="status">
                  <IconCheck />
                  <span>NZBduck is configured and ready. Copy these keys for Sonarr, Radarr, Prowlarr, or mobile SAB clients.</span>
                </div>
                {done.restart_required && (
                  <div className="alert alert-warn" role="alert">
                    <IconAlert />
                    <span>
                      Listen address changed to <strong className="mono">{done.listen}</strong>. Restart NZBduck to bind the new interface.
                    </span>
                  </div>
                )}
                <div className="field">
                  <label htmlFor="setup-api-key">Full API Key (Sonarr / Radarr / Prowlarr)</label>
                  <div className="input-group">
                    <input id="setup-api-key" type="text" readOnly className="mono" value={done.api_key} />
                    <button type="button" className="btn" onClick={() => copyValue('api', done.api_key)}>
                      {copiedKey === 'api' ? <><IconCheck size={14} /> Copied</> : <><IconCopy size={14} /> Copy</>}
                    </button>
                  </div>
                </div>
                <div className="field">
                  <label htmlFor="setup-nzb-key">Add-Only NZB Key</label>
                  <div className="input-group">
                    <input id="setup-nzb-key" type="text" readOnly className="mono" value={done.nzb_key} />
                    <button type="button" className="btn" onClick={() => copyValue('nzb', done.nzb_key)}>
                      {copiedKey === 'nzb' ? <><IconCheck size={14} /> Copied</> : <><IconCopy size={14} /> Copy</>}
                    </button>
                  </div>
                </div>
                <button
                  type="button"
                  className="btn btn-primary"
                  style={{ width: '100%' }}
                  onClick={() => onComplete({ username: done.username, csrf_token: done.csrf_token })}
                >
                  Open Dashboard
                </button>
                <button
                  type="button"
                  className="btn"
                  style={{ width: '100%' }}
                  onClick={() => onComplete({ username: done.username, csrf_token: done.csrf_token }, true)}
                >
                  <IconImport size={15} /> Import from SABnzbd or NZBGet
                </button>
              </div>
            )}
          </div>
        </div>
      </main>
    </>
  );
};
