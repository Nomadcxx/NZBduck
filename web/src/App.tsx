import React, { useCallback, useEffect, useRef, useState } from 'react';
import {
  APIError,
  apiFetch,
  AuthStatus,
  CategoryView,
  DiskResponse,
  formatSpeed,
  HistoryItem,
  QueueResponse,
  setCSRFToken,
} from './api';
import { FirstRunWizard, LoginScreen } from './components/AuthViews';
import { BrandIcon, BrandWordmark, SpectrumBar } from './components/Brand';
import { CategoriesView } from './components/CategoriesView';
import { DiskView } from './components/DiskView';
import { HistoryView } from './components/HistoryView';
import { QueueView } from './components/QueueView';
import { ServersView } from './components/ServersView';
import { NotificationsView } from './components/NotificationsView';
import { SchedulesView } from './components/SchedulesView';
import { RSSView } from './components/RSSView';
import {
  APIKeysView,
  GeneralSettingsView,
  LogsView,
  ImportWizardView,
} from './components/SettingsView';
import {
  IconAlert,
  IconBell,
  IconClock,
  IconRSS,
  IconClose,
  IconDisk,
  IconFolder,
  IconHistory,
  IconImport,
  IconKey,
  IconLogout,
  IconMenu,
  IconMoon,
  IconPlus,
  IconQueue,
  IconRailCollapse,
  IconRailExpand,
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
  | 'notifications'
  | 'schedules'
  | 'rss'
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
const COMPACT_KEY = 'nzbduck-nav-compact';
const validTabs: Tab[] = [
  'queue',
  'history',
  'disk',
  'servers',
  'categories',
  'notifications',
  'schedules',
  'rss',
  'settings',
  'keys',
  'logs',
  'import',
];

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

function initialCompact(): boolean {
  try {
    return localStorage.getItem(COMPACT_KEY) === '1';
  } catch {
    return false;
  }
}

export const App: React.FC = () => {
  const [auth, setAuth] = useState<AuthStatus | null>(null);
  const [theme, setTheme] = useState<ThemeMode>(initialTheme);
  const [compactNav, setCompactNav] = useState<boolean>(initialCompact);
  const [tab, setTab] = useState<Tab>(tabFromHash);
  const [navOpen, setNavOpen] = useState(false);
  const [liveUpdates, setLiveUpdates] = useState(true);
  const [lastUpdated, setLastUpdated] = useState<string>('');
  const [queue, setQueue] = useState<QueueResponse | null>(null);
  const [speedHistory, setSpeedHistory] = useState<number[]>([]);
  const [history, setHistory] = useState<HistoryItem[]>([]);
  const [disk, setDisk] = useState<DiskResponse | null>(null);
  const [categories, setCategories] = useState<CategoryView[]>([]);
  const [toasts, setToasts] = useState<Toast[]>([]);
  const [addSignal, setAddSignal] = useState(0);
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
      meta.setAttribute('content', theme === 'light' ? '#FAF8F3' : '#111318');
    }
    try {
      localStorage.setItem(THEME_KEY, theme);
    } catch {
      // Ignore storage errors
    }
  }, [theme]);

  useEffect(() => {
    try {
      localStorage.setItem(COMPACT_KEY, compactNav ? '1' : '0');
    } catch {
      // Ignore storage errors
    }
  }, [compactNav]);

  const toggleTheme = useCallback(() => {
    setTheme((prev) => (prev === 'dark' ? 'light' : 'dark'));
  }, []);

  const toggleCompactNav = useCallback(() => {
    setCompactNav((prev) => !prev);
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
      setSpeedHistory((prev) => [...prev.slice(-59), Math.max(0, q.speed_bytes_per_sec || 0)]);
      setHistory(h.items || []);
      setDisk(d);
      setCategories(c.categories || []);
      setLastUpdated(
        new Date().toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' }),
      );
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

  const triggerAddNzb = () => {
    setNavOpen(false);
    if (tab !== 'queue') {
      setTab('queue');
      window.location.hash = 'queue';
    }
    setAddSignal((n) => n + 1);
  };

  const logout = async () => {
    await apiFetch('/api/v1/auth/logout', { method: 'POST', body: '{}' }).catch(() => {});
    setCSRFToken('');
    setAuth((prev) => (prev ? { ...prev, authenticated: false } : prev));
  };

  if (!auth) {
    return (
      <>
        <SpectrumBar />
        <main className="auth-center">
          <div className="card" role="status" aria-live="polite" style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
            <BrandIcon size={32} />
            <span>Connecting to NZBduck...</span>
          </div>
        </main>
      </>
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
          setAuth({
            ...auth,
            setup_complete: true,
            authenticated: true,
            username: a.username,
            csrf_token: a.csrf_token,
          });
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
  const queueItems = queue?.items || [];
  const queueCount = queueItems.length;
  const speed = queue?.speed_bytes_per_sec || 0;
  const isDownloading =
    speed > 0 || queueItems.some((i) => i.state === 'downloading' || i.state === 'checking');

  const navItem = (
    id: Tab,
    label: string,
    shortLabel: string,
    icon: React.ReactNode,
    count?: number,
    isWarn?: boolean,
  ) => (
    <button
      type="button"
      className={`nav-btn ${tab === id ? 'active' : ''}`}
      aria-current={tab === id ? 'page' : undefined}
      aria-label={compactNav ? label : undefined}
      title={compactNav ? label : undefined}
      onClick={() => navigate(id)}
    >
      <span className="nav-icon-pill">
        {icon}
        {count && count > 0 ? (
          <span className={`nav-rail-badge ${isWarn ? 'warn' : ''}`} aria-hidden="true">
            {count > 99 ? '99+' : count}
          </span>
        ) : null}
      </span>
      <span className="nav-full-label">{label}</span>
      <span className="nav-rail-label" aria-hidden="true">{shortLabel}</span>
      {count && count > 0 ? (
        <span className={`nav-badge tabular ${isWarn ? 'warn' : ''}`} aria-hidden="true">
          {count}
        </span>
      ) : null}
    </button>
  );

  return (
    <div className="app-shell">
      <SpectrumBar active={isDownloading} />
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

      {/* M3 Expandable Navigation Drawer <-> Compact Navigation Rail */}
      <aside
        className={`m3-nav ${compactNav ? 'compact' : ''} ${navOpen ? 'open' : ''}`}
        aria-label="Main navigation"
      >
        <div className="m3-nav-header">
          <BrandIcon size={compactNav ? 38 : 36} />
          <div className="m3-brand-meta">
            <div className="m3-brand-title">
              <BrandWordmark />
            </div>
            <div className="m3-brand-sub">
              <span
                className={`live-dot ${isDownloading ? 'downloading' : queue?.paused ? 'paused' : ''}`}
                aria-hidden="true"
              />
              <span>SAB API {auth.version}</span>
            </div>
          </div>

          {!compactNav && (
            <button
              type="button"
              className="btn btn-icon hide-mobile"
              aria-label="Enable compact navigation mode"
              aria-pressed={compactNav}
              title="Compact mode"
              onClick={toggleCompactNav}
            >
              <IconRailCollapse />
            </button>
          )}

          <button
            type="button"
            className="btn btn-icon mobile-only-btn"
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

        {/* M3 Extended FAB (Expanded) / Square-Rounded FAB (Compact Rail) */}
        <button
          type="button"
          className="m3-fab"
          aria-label="Add NZB"
          title="Add NZB"
          onClick={triggerAddNzb}
        >
          <IconPlus size={20} />
          <span className="nav-full-label">Add NZB</span>
        </button>

        <nav className="nav-group" aria-label="Primary sections">
          <div className="nav-section">Activity</div>
          {navItem('queue', 'Queue', 'Queue', <IconQueue />, queueCount)}
          {navItem('history', 'History', 'History', <IconHistory />, history.length)}
          {navItem('disk', 'Disk Report', 'Disk', <IconDisk />, warnCount, true)}

          <div className="nav-rail-divider" aria-hidden="true" />
          <div className="nav-section">Storage &amp; Routing</div>
          {navItem('categories', 'Categories', 'Routes', <IconFolder />)}
          {navItem('servers', 'Servers', 'Servers', <IconServer />)}

          <div className="nav-rail-divider" aria-hidden="true" />
          <div className="nav-section">System</div>
          {navItem('notifications', 'Notifications', 'Alerts', <IconBell />)}
          {navItem('schedules', 'Schedules', 'Schedule', <IconClock />)}
          {navItem('rss', 'RSS Feeds', 'RSS', <IconRSS />)}
          {navItem('settings', 'General Settings', 'Settings', <IconSettings />)}
          {navItem('keys', 'API Keys', 'Keys', <IconKey />)}
          {navItem('logs', 'Logs', 'Logs', <IconTerminal />)}
          {navItem('import', 'Import settings', 'Import', <IconImport />)}
        </nav>

        <div className="m3-nav-footer">
          {compactNav ? (
            <>
              <button
                type="button"
                className="btn btn-icon hide-mobile"
                aria-label="Exit compact navigation mode"
                aria-pressed={compactNav}
                title="Expand navigation"
                onClick={toggleCompactNav}
              >
                <IconRailExpand />
              </button>
              <button
                type="button"
                className="btn btn-icon"
                aria-pressed={theme === 'light'}
                aria-label={
                  theme === 'dark'
                    ? 'Switch to RubberDuck Daylight light theme'
                    : 'Switch to DarkDuck Obsidian dark theme'
                }
                title={theme === 'dark' ? 'Switch to Daylight' : 'Switch to Obsidian'}
                onClick={toggleTheme}
              >
                {theme === 'dark' ? <IconSun size={17} /> : <IconMoon size={17} />}
              </button>
              <button
                type="button"
                className="btn btn-icon"
                aria-label="Sign out"
                title={`Sign out (${auth.username})`}
                onClick={logout}
              >
                <IconLogout size={17} />
              </button>
            </>
          ) : (
            <div className="m3-footer-row">
              <div className="m3-user-pill">
                <div className="user-avatar" aria-hidden="true">
                  {(auth.username || 'A').slice(0, 1)}
                </div>
                <div style={{ minWidth: 0 }}>
                  <div style={{ fontSize: 13, fontWeight: 700, overflow: 'hidden', textOverflow: 'ellipsis' }}>
                    {auth.username}
                  </div>
                  <div className="field-help" style={{ fontSize: 11 }}>
                    {queue?.paused ? 'Paused' : isDownloading ? formatSpeed(speed) : 'Ready'}
                  </div>
                </div>
              </div>
              <div style={{ display: 'flex', alignItems: 'center', gap: 2 }}>
                <button
                  type="button"
                  className="btn btn-icon"
                  aria-pressed={theme === 'light'}
                  aria-label={
                    theme === 'dark'
                      ? 'Switch to RubberDuck Daylight light theme'
                      : 'Switch to DarkDuck Obsidian dark theme'
                  }
                  title={theme === 'dark' ? 'Switch to Daylight' : 'Switch to Obsidian'}
                  onClick={toggleTheme}
                >
                  {theme === 'dark' ? <IconSun size={17} /> : <IconMoon size={17} />}
                </button>
                <button
                  type="button"
                  className="btn btn-icon"
                  aria-label="Sign out"
                  title="Sign out"
                  onClick={logout}
                >
                  <IconLogout size={17} />
                </button>
              </div>
            </div>
          )}
        </div>
      </aside>

      <div className="main-area">
        {/* Clean single-row Mobile App Bar (<= 960px only) */}
        <header className="mobile-topbar">
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <button
              ref={menuBtnRef}
              type="button"
              className="btn btn-icon mobile-only-btn"
              aria-label="Open navigation menu"
              aria-expanded={navOpen}
              onClick={() => setNavOpen(true)}
            >
              <IconMenu />
            </button>
            <BrandIcon size={26} />
            <BrandWordmark />
          </div>
          <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
            <span className="badge badge-muted mono tabular">{formatSpeed(speed)}</span>
            {warnCount > 0 && (
              <button
                type="button"
                className="btn btn-xs btn-warn"
                aria-label={`${warnCount} disk notice${warnCount > 1 ? 's' : ''}, inspect Disk Report`}
                onClick={() => navigate('disk')}
              >
                <IconAlert size={14} />
                <span className="tabular">{warnCount}</span>
              </button>
            )}
          </div>
        </header>

        <div className="sr-only" role="status" aria-live="polite" aria-atomic="true">
          {queueCount} {queueCount === 1 ? 'job' : 'jobs'} in queue; {warnCount} active{' '}
          {warnCount === 1 ? 'warning' : 'warnings'}.
        </div>

        <main ref={mainRef} id="main-content" className="page-content" tabIndex={-1}>
          {tab === 'queue' && (
            <QueueView
              queue={queue}
              speedHistory={speedHistory}
              categories={categories}
              disk={disk}
              liveUpdates={liveUpdates}
              lastUpdated={lastUpdated}
              addSignal={addSignal}
              onToggleLive={() => setLiveUpdates((v) => !v)}
              onOpenDisk={() => navigate('disk')}
              onRefresh={refreshCore}
              onNotify={notify}
            />
          )}
          {tab === 'history' && (
            <HistoryView
              items={history}
              categories={categories}
              onRefresh={refreshCore}
              onNotify={notify}
            />
          )}
          {tab === 'disk' && <DiskView disk={disk} categories={categories} onRefresh={refreshCore} onNotify={notify} />}
          {tab === 'servers' && <ServersView onNotify={notify} />}
          {tab === 'categories' && (
            <CategoriesView categories={categories} onRefresh={refreshCore} onNotify={notify} />
          )}
          {tab === 'notifications' && (
            <NotificationsView categories={categories} onNotify={notify} />
          )}
          {tab === 'rss' && <RSSView categories={categories} onNotify={notify} onApplied={refreshCore} />}
          {tab === 'schedules' && (
            <SchedulesView onNotify={notify} onApplied={refreshCore} />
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
          <div
            key={t.id}
            className={`toast ${t.isError ? 'error' : ''}`}
            role={t.isError ? 'alert' : 'status'}
          >
            {t.msg}
          </div>
        ))}
      </div>
    </div>
  );
};
