import React, { useCallback, useEffect, useRef, useState } from 'react';
import {
  APIError,
  apiFetch,
  AuthStatus,
  CategoryView,
  DiskResponse,
  formatBytes,
  formatSpeed,
  HistoryItem,
  QueueResponse,
  setCSRFToken,
} from './api';
import { FirstRunWizard, LoginScreen } from './components/AuthViews';
import { BrandIcon, BrandWordmark } from './components/Brand';
import { CategoriesView } from './components/CategoriesView';
import { DiskView } from './components/DiskView';
import { HistoryView } from './components/HistoryView';
import { QueueView } from './components/QueueView';
import { ServersView } from './components/ServersView';
import {
  APIKeysView,
  GeneralSettingsView,
  LogsView,
  ImportWizardView,
} from './components/SettingsView';
import {
  IconAlert,
  IconClose,
  IconDisk,
  IconFolder,
  IconHistory,
  IconImport,
  IconKey,
  IconLogout,
  IconMenu,
  IconMoon,
  IconPause,
  IconPlay,
  IconQueue,
  IconServer,
  IconSettings,
  IconSun,
  IconTerminal,
} from './icons';

type Tab =
  | 'queue'
  | 'history'
  | 'disk'
  | 'servers'
  | 'categories'
  | 'settings'
  | 'keys'
  | 'logs'
  | 'import';

type ThemeMode = 'dark' | 'light';

interface Toast {
  id: number;
  msg: string;
  isError: boolean;
}

const THEME_KEY = 'nzbduck-theme';
const validTabs: Tab[] = ['queue', 'history', 'disk', 'servers', 'categories', 'settings', 'keys', 'logs', 'import'];

function tabFromHash(): Tab {
  const raw = window.location.hash.replace(/^#/, '') as Tab;
  return validTabs.includes(raw) ? raw : 'queue';
}

function initialTheme(): ThemeMode {
  try {
    return localStorage.getItem(THEME_KEY) === 'light' ? 'light' : 'dark';
  } catch {
    return 'dark';
  }
}

export const App: React.FC = () => {
  const [auth, setAuth] = useState<AuthStatus | null>(null);
  const [theme, setTheme] = useState<ThemeMode>(initialTheme);
  const [tab, setTab] = useState<Tab>(tabFromHash);
  const [navOpen, setNavOpen] = useState(false);
  const [liveUpdates, setLiveUpdates] = useState(true);
  const [lastUpdated, setLastUpdated] = useState<string>('');
  const [queue, setQueue] = useState<QueueResponse | null>(null);
  const [history, setHistory] = useState<HistoryItem[]>([]);
  const [disk, setDisk] = useState<DiskResponse | null>(null);
  const [categories, setCategories] = useState<CategoryView[]>([]);
  const [toasts, setToasts] = useState<Toast[]>([]);
  const mainRef = useRef<HTMLElement>(null);
  const menuBtnRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    const root = document.documentElement;
    if (theme === 'light') {
      root.setAttribute('data-theme', 'light');
    } else {
      root.removeAttribute('data-theme');
    }
    const meta = document.querySelector('meta[name="theme-color"]');
    if (meta) {
      meta.setAttribute('content', theme === 'light' ? '#FAF9F5' : '#0D0F12');
    }
    try {
      localStorage.setItem(THEME_KEY, theme);
    } catch {
      // Ignore storage errors in restricted environments
    }
  }, [theme]);

  const toggleTheme = useCallback(() => {
    setTheme((prev) => (prev === 'dark' ? 'light' : 'dark'));
  }, []);

  const notify = useCallback((msg: string, isError = false) => {
    const id = Date.now() + Math.random();
    setToasts((prev) => [...prev, { id, msg, isError }]);
    window.setTimeout(() => {
      setToasts((prev) => prev.filter((t) => t.id !== id));
    }, 4500);
  }, []);

  const loadAuth = useCallback(async () => {
    const st = await apiFetch<AuthStatus>('/api/v1/auth/status');
    if (st.csrf_token) setCSRFToken(st.csrf_token);
    setAuth(st);
  }, []);

  const refreshCore = useCallback(async () => {
    try {
      const [q, h, d, c] = await Promise.all([
        apiFetch<QueueResponse>('/api/v1/queue'),
        apiFetch<{ items: HistoryItem[] }>('/api/v1/history?limit=200'),
        apiFetch<DiskResponse>('/api/v1/disk'),
        apiFetch<{ categories: CategoryView[] }>('/api/v1/categories'),
      ]);
      setQueue(q);
      setHistory(h.items || []);
      setDisk(d);
      setCategories(c.categories || []);
      setLastUpdated(new Date().toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' }));
    } catch (err) {
      if (err instanceof APIError && err.status === 401) {
        setAuth((prev) => (prev ? { ...prev, authenticated: false } : prev));
      }
    }
  }, []);

  useEffect(() => {
    loadAuth().catch(() => {});
  }, [loadAuth]);

  useEffect(() => {
    const onHash = () => setTab(tabFromHash());
    window.addEventListener('hashchange', onHash);
    return () => window.removeEventListener('hashchange', onHash);
  }, []);

  useEffect(() => {
    if (!auth?.authenticated) return;
    refreshCore();
    if (!liveUpdates) return;
    const id = window.setInterval(() => {
      if (!document.hidden) refreshCore();
    }, 3000);
    return () => window.clearInterval(id);
  }, [auth?.authenticated, liveUpdates, refreshCore]);

  useEffect(() => {
    if (!navOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        setNavOpen(false);
        menuBtnRef.current?.focus();
      }
    };
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [navOpen]);

  const navigate = (next: Tab) => {
    setTab(next);
    window.location.hash = next;
    setNavOpen(false);
    window.requestAnimationFrame(() => mainRef.current?.focus());
  };

  const logout = async () => {
    await apiFetch('/api/v1/auth/logout', { method: 'POST', body: '{}' }).catch(() => {});
    setCSRFToken('');
    setAuth((prev) => (prev ? { ...prev, authenticated: false } : prev));
  };

  if (!auth) {
    return (
      <main className="auth-center">
        <div className="card" role="status" aria-live="polite">Connecting to NZBduck...</div>
      </main>
    );
  }

  if (!auth.setup_complete) {
    return (
      <FirstRunWizard
        initialized={auth.initialized}
        defaultListen={auth.listen}
        theme={theme}
        onToggleTheme={toggleTheme}
        onComplete={(a, openImport) => {
          if (openImport) navigate('import');
          setAuth({ ...auth, setup_complete: true, authenticated: true, username: a.username, csrf_token: a.csrf_token });
        }}
      />
    );
  }

  if (!auth.authenticated) {
    return (
      <LoginScreen
        theme={theme}
        onToggleTheme={toggleTheme}
        onSuccess={(a) => {
          setAuth({ ...auth, authenticated: true, username: a.username, csrf_token: a.csrf_token });
        }}
      />
    );
  }

  const warnCount = (disk?.warnings || []).length;
  const queueCount = (queue?.items || []).length;

  const navItem = (id: Tab, label: string, icon: React.ReactNode, badge?: React.ReactNode) => (
    <button
      type="button"
      className={`nav-btn ${tab === id ? 'active' : ''}`}
      aria-current={tab === id ? 'page' : undefined}
      onClick={() => navigate(id)}
    >
      {icon}
      <span>{label}</span>
      {badge}
    </button>
  );

  return (
    <div className="app-shell">
      <a className="skip-link" href="#main-content">Skip to main content</a>

      {navOpen && (
        <div
          className="drawer-backdrop"
          role="presentation"
          onClick={() => {
            setNavOpen(false);
            menuBtnRef.current?.focus();
          }}
        />
      )}

      <aside className={`sidebar ${navOpen ? 'open' : ''}`} aria-label="Main navigation">
        <div className="brand">
          <BrandIcon size={32} />
          <div>
            <div className="brand-title">
              <BrandWordmark />
            </div>
            <div className="brand-sub">SAB API {auth.version}</div>
          </div>
          <button
            type="button"
            className="btn btn-icon mobile-menu-btn"
            style={{ marginLeft: 'auto' }}
            aria-label="Close navigation menu"
            onClick={() => {
              setNavOpen(false);
              menuBtnRef.current?.focus();
            }}
          >
            <IconClose />
          </button>
        </div>

        <nav className="nav-group" aria-label="Primary sections">
          <div className="nav-section">Activity</div>
          {navItem(
            'queue',
            'Queue',
            <IconQueue />,
            queueCount > 0 ? <span className="nav-badge tabular" aria-hidden="true">{queueCount}</span> : undefined,
          )}
          {navItem('history', 'History', <IconHistory />)}
          {navItem(
            'disk',
            'Disk Report',
            <IconDisk />,
            warnCount > 0 ? <span className="nav-badge warn tabular" aria-hidden="true">{warnCount}</span> : undefined,
          )}

          <div className="nav-section">Configuration</div>
          {navItem('servers', 'Servers', <IconServer />)}
          {navItem('categories', 'Categories', <IconFolder />)}
          {navItem('settings', 'General Settings', <IconSettings />)}
          {navItem('keys', 'API Keys', <IconKey />)}

          <div className="nav-section">Operations</div>
          {navItem('logs', 'Logs', <IconTerminal />)}
          {navItem('import', 'Import settings', <IconImport />)}
        </nav>

        <div className="sidebar-footer">
          <div className="field-help" style={{ padding: '0 10px' }}>
            Signed in as <strong>{auth.username}</strong>
          </div>
          <button type="button" className="nav-btn" onClick={logout}>
            <IconLogout />
            <span>Sign out</span>
          </button>
        </div>
      </aside>

      <div className="main-area">
        <header className="topbar">
          <button
            ref={menuBtnRef}
            type="button"
            className="btn btn-icon mobile-menu-btn"
            aria-label="Open navigation menu"
            aria-expanded={navOpen}
            onClick={() => setNavOpen(true)}
          >
            <IconMenu />
          </button>

          <div className="telemetry-strip">
            <span className="telemetry-pill tabular">
              Speed: <strong>{formatSpeed(queue?.speed_bytes_per_sec || 0)}</strong>
            </span>
            {disk && (
              <span className="telemetry-pill tabular">
                Free: <strong>{formatBytes(disk.report.available)}</strong>
              </span>
            )}
            <button
              type="button"
              className="btn btn-sm"
              aria-pressed={!liveUpdates}
              title={lastUpdated ? `Last updated ${lastUpdated}` : 'Toggle live polling'}
              onClick={() => setLiveUpdates((v) => !v)}
            >
              <span className={`live-dot ${liveUpdates ? '' : 'paused'}`} aria-hidden="true" />
              {liveUpdates ? <IconPause size={13} /> : <IconPlay size={13} />}
              <span>{liveUpdates ? 'Live' : 'Paused'}</span>
              {lastUpdated && <span className="field-help tabular">({lastUpdated})</span>}
            </button>
            <button
              type="button"
              className="btn btn-sm"
              aria-pressed={theme === 'light'}
              aria-label={theme === 'dark' ? 'Switch to RubberDuck Daylight light theme' : 'Switch to DarkDuck Obsidian dark theme'}
              title={theme === 'dark' ? 'Switch to RubberDuck Daylight' : 'Switch to DarkDuck Obsidian'}
              onClick={toggleTheme}
            >
              {theme === 'dark' ? <IconSun size={14} /> : <IconMoon size={14} />}
              <span>{theme === 'dark' ? 'Daylight' : 'Obsidian'}</span>
            </button>
            {warnCount > 0 && (
              <button
                type="button"
                className="btn btn-sm btn-danger"
                onClick={() => navigate('disk')}
              >
                <IconAlert size={14} /> {warnCount} Warning{warnCount > 1 ? 's' : ''}
              </button>
            )}
          </div>
        </header>

        <div className="sr-only" role="status" aria-live="polite" aria-atomic="true">
          {queueCount} {queueCount === 1 ? 'job' : 'jobs'} in queue; {warnCount} active {warnCount === 1 ? 'warning' : 'warnings'}.
        </div>

        <main ref={mainRef} id="main-content" className="page-content" tabIndex={-1}>
          {warnCount > 0 && tab !== 'disk' && (
            <div className="alert alert-warn" role="status">
              <IconAlert />
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', flexWrap: 'wrap', gap: 10, flex: 1 }}>
                <span>
                  <strong>{warnCount} active warning{warnCount > 1 ? 's' : ''}:</strong>{' '}
                  {(disk?.warnings || [])[0]?.message}
                </span>
                <button
                  type="button"
                  className="btn btn-sm"
                  onClick={() => navigate('disk')}
                >
                  Inspect Disk Report
                </button>
              </div>
            </div>
          )}

          {tab === 'queue' && (
            <QueueView queue={queue} categories={categories} onRefresh={refreshCore} onNotify={notify} />
          )}
          {tab === 'history' && (
            <HistoryView items={history} onRefresh={refreshCore} onNotify={notify} />
          )}
          {tab === 'disk' && <DiskView disk={disk} />}
          {tab === 'servers' && <ServersView onNotify={notify} />}
          {tab === 'categories' && (
            <CategoriesView categories={categories} onRefresh={refreshCore} onNotify={notify} />
          )}
          {tab === 'settings' && (
            <GeneralSettingsView onNotify={notify} onSettingsSaved={refreshCore} />
          )}
          {tab === 'keys' && <APIKeysView onNotify={notify} />}
          {tab === 'logs' && <LogsView onNotify={notify} />}
          {tab === 'import' && (
            <ImportWizardView onNotify={notify} onApplied={refreshCore} />
          )}
        </main>
      </div>

      <div className="toast-area" aria-live="polite" aria-atomic="true">
        {toasts.map((t) => (
          <div key={t.id} className={`toast ${t.isError ? 'error' : ''}`} role={t.isError ? 'alert' : 'status'}>
            {t.msg}
          </div>
        ))}
      </div>
    </div>
  );
};
