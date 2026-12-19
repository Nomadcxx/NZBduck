import React, { useEffect, useRef, useState } from 'react';
import {
  apiFetch,
  CategoryView,
  formatTimestamp,
  NotificationEvent,
  NotificationPriority,
  NotificationsResponse,
  NotificationTestResult,
  NotificationType,
  NotificationView,
} from '../api';
import {
  IconAlert,
  IconBell,
  IconCheck,
  IconInfo,
  IconPlus,
  IconSend,
  IconShield,
  IconSliders,
  IconTrash,
} from '../icons';
import { ConfirmDialog, ErrorSummary, FormFieldError, Modal } from './Modal';

interface Props {
  categories: CategoryView[];
  onNotify: (msg: string, isError?: boolean) => void;
}

interface EditNotification {
  id: string;
  name: string;
  type: NotificationType;
  enabled: boolean;
  url: string;
  keep_url: boolean;
  has_url: boolean;
  url_masked: string;
  token: string;
  keep_token: boolean;
  has_token: boolean;
  user_key: string;
  keep_user_key: boolean;
  has_user_key: boolean;
  smtp_host: string;
  smtp_port: number;
  smtp_user: string;
  smtp_pass: string;
  keep_smtp_pass: boolean;
  has_smtp_pass: boolean;
  email_from: string;
  email_to: string;
  events: NotificationEvent[];
  categories: string[];
  priority: NotificationPriority;
}

const PROVIDER_META: Record<
  NotificationType,
  { label: string; badge: string; summary: string }
> = {
  discord: {
    label: 'Discord',
    badge: 'badge-violet',
    summary: 'Rich embed alerts via Discord webhook URL',
  },
  ntfy: {
    label: 'ntfy',
    badge: 'badge-green',
    summary: 'Push alerts to ntfy.sh or self-hosted ntfy topic',
  },
  pushover: {
    label: 'Pushover',
    badge: 'badge-sky',
    summary: 'Mobile push alerts with priority levels',
  },
  gotify: {
    label: 'Gotify',
    badge: 'badge-sky',
    summary: 'Self-hosted Gotify server message stream',
  },
  telegram: {
    label: 'Telegram',
    badge: 'badge-sky',
    summary: 'Telegram Bot API messages to a chat or group',
  },
  webhook: {
    label: 'Webhook',
    badge: 'badge-muted',
    summary: 'Structured JSON POST to any HTTP(S) endpoint',
  },
  email: {
    label: 'Email / SMTP',
    badge: 'badge-amber',
    summary: 'Direct SMTP email delivery (STARTTLS / port 465)',
  },
  apprise: {
    label: 'Apprise',
    badge: 'badge-violet',
    summary: 'Self-hosted Apprise API server gateway',
  },
};

const PROVIDER_ORDER: NotificationType[] = [
  'discord',
  'ntfy',
  'pushover',
  'gotify',
  'telegram',
  'webhook',
  'email',
  'apprise',
];

const EVENT_META: Array<{
  id: NotificationEvent;
  label: string;
  short: string;
  desc: string;
}> = [
  {
    id: 'complete',
    label: 'Download Complete',
    short: 'Complete',
    desc: 'Job verified, unpacked, and published',
  },
  {
    id: 'failed',
    label: 'Download Failed',
    short: 'Failed',
    desc: 'Job permanently failed and cannot be repaired',
  },
  {
    id: 'password',
    label: 'Password Required',
    short: 'Password',
    desc: 'Encrypted archive paused awaiting password',
  },
  {
    id: 'queue_done',
    label: 'Queue Finished',
    short: 'Queue Done',
    desc: 'Active queue emptied and became idle',
  },
  {
    id: 'warning',
    label: 'System Warning',
    short: 'Warning',
    desc: 'Disk, offline root, or unclaimed output notices (10m settle)',
  },
  {
    id: 'add',
    label: 'Job Added',
    short: 'Job Added',
    desc: 'New NZB added via API, UI, or watch folder',
  },
  {
    id: 'startup',
    label: 'Daemon Startup',
    short: 'Startup',
    desc: 'NZBduck service started and listening',
  },
];

const DEFAULT_EVENTS: NotificationEvent[] = ['complete', 'failed', 'password', 'warning'];

const isSecretUserKey = (t: NotificationType) => t === 'pushover' || t === 'apprise';

const emptyChannel = (): EditNotification => ({
  id: '',
  name: '',
  type: 'discord',
  enabled: true,
  url: '',
  keep_url: false,
  has_url: false,
  url_masked: '',
  token: '',
  keep_token: false,
  has_token: false,
  user_key: '',
  keep_user_key: false,
  has_user_key: false,
  smtp_host: '',
  smtp_port: 587,
  smtp_user: '',
  smtp_pass: '',
  keep_smtp_pass: false,
  has_smtp_pass: false,
  email_from: '',
  email_to: '',
  events: [...DEFAULT_EVENTS],
  categories: [],
  priority: 'default',
});

const toEditModel = (n: NotificationView): EditNotification => ({
  id: n.id,
  name: n.name,
  type: n.type,
  enabled: n.enabled,
  url: '',
  keep_url: n.has_url,
  has_url: n.has_url,
  url_masked: n.url_masked || '',
  token: '',
  keep_token: n.has_token,
  has_token: n.has_token,
  user_key: isSecretUserKey(n.type) ? '' : n.user_key || '',
  keep_user_key: isSecretUserKey(n.type) && n.has_user_key,
  has_user_key: n.has_user_key,
  smtp_host: n.smtp_host || '',
  smtp_port: n.smtp_port || 587,
  smtp_user: n.smtp_user || '',
  smtp_pass: '',
  keep_smtp_pass: n.has_smtp_pass,
  has_smtp_pass: n.has_smtp_pass,
  email_from: n.email_from || '',
  email_to: n.email_to || '',
  events: [...(n.events || [])],
  categories: [...(n.categories || [])],
  priority: n.priority || 'default',
});

function toAPIPayload(d: EditNotification) {
  return {
    id: d.id.trim(),
    name: d.name.trim(),
    type: d.type,
    enabled: d.enabled,
    url: d.url.trim(),
    keep_url: d.keep_url && d.url.trim() === '',
    token: d.token,
    keep_token: d.keep_token && d.token === '',
    user_key: d.user_key.trim(),
    keep_user_key: d.keep_user_key && d.user_key.trim() === '',
    smtp_host: d.smtp_host.trim(),
    smtp_port: d.type === 'email' ? Number(d.smtp_port) || 587 : 0,
    smtp_user: d.smtp_user.trim(),
    smtp_pass: d.smtp_pass,
    keep_smtp_pass: d.keep_smtp_pass && d.smtp_pass === '',
    email_from: d.email_from.trim(),
    email_to: d.email_to.trim(),
    events: d.events,
    categories: d.categories,
    priority: d.priority,
  };
}

function isValidHttpUrl(raw: string): boolean {
  try {
    const u = new URL(raw.trim());
    return (u.protocol === 'http:' || u.protocol === 'https:') && Boolean(u.host);
  } catch {
    return false;
  }
}

function validateChannel(
  draft: EditNotification,
  forTest = false,
): { fieldErrors: Record<string, string>; list: FormFieldError[] } {
  const fieldErrors: Record<string, string> = {};
  const list: FormFieldError[] = [];
  const add = (fieldId: string, message: string) => {
    fieldErrors[fieldId] = message;
    list.push({ fieldId, message });
  };

  if (!forTest && !draft.name.trim()) {
    add('notif-name', 'Enter a display name for this notification channel.');
  }

  const hasSavedUrl = draft.keep_url && draft.has_url;
  const hasSavedToken = draft.keep_token && draft.has_token;
  const hasSavedUserKey = draft.keep_user_key && draft.has_user_key;

  switch (draft.type) {
    case 'discord':
    case 'ntfy':
    case 'webhook':
    case 'apprise':
      if (!draft.url.trim() && !hasSavedUrl) {
        add('notif-url', 'Enter a valid http:// or https:// endpoint URL.');
      } else if (draft.url.trim() && !isValidHttpUrl(draft.url)) {
        add('notif-url', 'URL must start with http:// or https:// and include a hostname.');
      }
      break;
    case 'gotify':
      if (!draft.url.trim() && !hasSavedUrl) {
        add('notif-url', 'Enter your Gotify server URL (for example, https://gotify.example.org).');
      } else if (draft.url.trim() && !isValidHttpUrl(draft.url)) {
        add('notif-url', 'Gotify URL must start with http:// or https:// and include a hostname.');
      }
      if (!draft.token.trim() && !hasSavedToken) {
        add('notif-token', 'Enter the Gotify application token.');
      }
      break;
    case 'pushover':
      if (!draft.token.trim() && !hasSavedToken) {
        add('notif-token', 'Enter your Pushover application API token.');
      }
      if (!draft.user_key.trim() && !hasSavedUserKey) {
        add('notif-user-key', 'Enter your Pushover user or group key.');
      }
      if (draft.url.trim() && !isValidHttpUrl(draft.url)) {
        add('notif-url', 'Custom endpoint override must be a valid http:// or https:// URL.');
      }
      break;
    case 'telegram':
      if (!draft.token.trim() && !hasSavedToken) {
        add('notif-token', 'Enter your Telegram bot token from @BotFather.');
      }
      if (!draft.user_key.trim()) {
        add('notif-user-key', 'Enter the target Telegram chat ID (numeric ID or @channel).');
      }
      if (draft.url.trim() && !isValidHttpUrl(draft.url)) {
        add('notif-url', 'Custom API base URL must be a valid http:// or https:// URL.');
      }
      break;
    case 'email':
      if (!draft.smtp_host.trim() || /\s/.test(draft.smtp_host.trim())) {
        add('notif-smtp-host', 'Enter a valid SMTP server hostname (without port or spaces).');
      }
      if (!Number.isInteger(draft.smtp_port) || draft.smtp_port < 1 || draft.smtp_port > 65535) {
        add('notif-smtp-port', 'SMTP port must be between 1 and 65535 (commonly 587 or 465).');
      }
      if (!draft.email_from.trim() || !draft.email_from.includes('@')) {
        add('notif-email-from', 'Enter a valid sender email address.');
      }
      if (!draft.email_to.trim() || !draft.email_to.includes('@')) {
        add('notif-email-to', 'Enter at least one recipient email address.');
      }
      if ((draft.smtp_pass !== '' || (draft.keep_smtp_pass && draft.has_smtp_pass)) && !draft.smtp_user.trim()) {
        add('notif-smtp-user', 'Enter an SMTP username when an SMTP password is set.');
      }
      break;
  }

  return { fieldErrors, list };
}

function targetSummary(n: NotificationView): string {
  switch (n.type) {
    case 'email':
      return `${n.smtp_host}:${n.smtp_port || 587} → ${n.email_to}`;
    case 'pushover':
      return n.url_masked || 'https://api.pushover.net (saved key)';
    case 'telegram':
      return n.user_key ? `Chat ${n.user_key}` : 'Telegram Bot API';
    default:
      return n.url_masked || 'Endpoint configured';
  }
}

export const NotificationsView: React.FC<Props> = ({ categories, onNotify }) => {
  const [data, setData] = useState<NotificationsResponse | null>(null);
  const [channels, setChannels] = useState<NotificationView[]>([]);
  const [editingIdx, setEditingIdx] = useState<number | null>(null);
  const [draft, setDraft] = useState<EditNotification>(emptyChannel());
  const [showSecret, setShowSecret] = useState(false);
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const [errorList, setErrorList] = useState<FormFieldError[]>([]);
  const [saving, setSaving] = useState(false);
  const [testingModal, setTestingModal] = useState(false);
  const [modalTestResult, setModalTestResult] = useState<NotificationTestResult | null>(null);
  const [cardTesting, setCardTesting] = useState<Record<string, boolean>>({});
  const [cardTestResult, setCardTestResult] = useState<Record<string, NotificationTestResult>>({});
  const [removeIdx, setRemoveIdx] = useState<number | null>(null);
  const errorSummaryRef = useRef<HTMLDivElement | null>(null);

  const load = async () => {
    try {
      const res = await apiFetch<NotificationsResponse>('/api/v1/notifications');
      setData(res);
      setChannels(res.notifications || []);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed to load notifications', true);
    }
  };

  useEffect(() => {
    load();
  }, []);

  const openEditor = (idx: number, initial: EditNotification) => {
    setDraft(initial);
    setShowSecret(false);
    setFieldErrors({});
    setErrorList([]);
    setModalTestResult(null);
    setEditingIdx(idx);
  };

  const persistAll = async (next: EditNotification[], successMsg: string, closeModal = true) => {
    setSaving(true);
    try {
      const res = await apiFetch<NotificationsResponse>('/api/v1/notifications', {
        method: 'PUT',
        body: JSON.stringify({ notifications: next.map(toAPIPayload) }),
      });
      setData(res);
      setChannels(res.notifications || []);
      onNotify(successMsg);
      if (closeModal) setEditingIdx(null);
      setRemoveIdx(null);
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to save notifications';
      if (closeModal && editingIdx !== null) {
        setErrorList([{ fieldId: '', message: msg }]);
        requestAnimationFrame(() => errorSummaryRef.current?.focus());
      }
      onNotify(msg, true);
    } finally {
      setSaving(false);
    }
  };

  const toggleEnabled = (idx: number) => {
    const models = channels.map(toEditModel);
    models[idx] = { ...models[idx], enabled: !models[idx].enabled };
    const ch = models[idx];
    persistAll(
      models,
      `${ch.name} ${ch.enabled ? 'enabled' : 'disabled'}`,
      false,
    );
  };

  const testSavedChannel = async (ch: NotificationView) => {
    setCardTesting((prev) => ({ ...prev, [ch.id]: true }));
    try {
      const res = await apiFetch<NotificationTestResult>('/api/v1/notifications/test', {
        method: 'POST',
        body: JSON.stringify({ id: ch.id }),
      });
      setCardTestResult((prev) => ({ ...prev, [ch.id]: res }));
      if (res.ok) {
        onNotify(`Test sent to ${ch.name} (${res.latency_ms} ms)`);
      } else {
        onNotify(`${ch.name} test failed: ${res.error || 'delivery error'}`, true);
      }
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Test failed';
      setCardTestResult((prev) => ({ ...prev, [ch.id]: { ok: false, latency_ms: 0, error: msg } }));
      onNotify(msg, true);
    } finally {
      setCardTesting((prev) => ({ ...prev, [ch.id]: false }));
    }
  };

  const testModalDraft = async () => {
    const { fieldErrors: errs, list } = validateChannel(draft, true);
    setFieldErrors(errs);
    setErrorList(list);
    if (list.length > 0) {
      requestAnimationFrame(() => errorSummaryRef.current?.focus());
      return;
    }
    setTestingModal(true);
    setModalTestResult(null);
    try {
      const res = await apiFetch<NotificationTestResult>('/api/v1/notifications/test', {
        method: 'POST',
        body: JSON.stringify(toAPIPayload(draft)),
      });
      setModalTestResult(res);
    } catch (err) {
      setModalTestResult({
        ok: false,
        latency_ms: 0,
        error: err instanceof Error ? err.message : 'Test request failed',
      });
    } finally {
      setTestingModal(false);
    }
  };

  const submitForm = (e: React.FormEvent) => {
    e.preventDefault();
    if (editingIdx === null) return;
    const { fieldErrors: errs, list } = validateChannel(draft, false);
    setFieldErrors(errs);
    setErrorList(list);
    if (list.length > 0) {
      requestAnimationFrame(() => errorSummaryRef.current?.focus());
      return;
    }
    const models = channels.map(toEditModel);
    if (editingIdx === -1) models.push(draft);
    else models[editingIdx] = draft;
    persistAll(
      models,
      editingIdx === -1 ? `Added notification channel "${draft.name.trim()}"` : `Updated "${draft.name.trim()}"`,
      true,
    );
  };

  const toggleDraftEvent = (ev: NotificationEvent) => {
    setDraft((prev) => {
      const exists = prev.events.includes(ev);
      const next = exists ? prev.events.filter((e) => e !== ev) : [...prev.events, ev];
      return { ...prev, events: next };
    });
  };

  const toggleDraftCategory = (cat: string) => {
    setDraft((prev) => {
      const exists = prev.categories.includes(cat);
      const next = exists ? prev.categories.filter((c) => c !== cat) : [...prev.categories, cat];
      return { ...prev, categories: next };
    });
  };

  const changeDraftType = (nextType: NotificationType) => {
    setDraft((prev) => ({
      ...prev,
      type: nextType,
      url: '',
      keep_url: false,
      has_url: false,
      url_masked: '',
      token: '',
      keep_token: false,
      has_token: false,
      user_key: '',
      keep_user_key: false,
      has_user_key: false,
      smtp_pass: '',
      keep_smtp_pass: false,
      has_smtp_pass: false,
    }));
    setFieldErrors({});
    setErrorList([]);
    setModalTestResult(null);
  };

  const enabledCount = channels.filter((c) => c.enabled).length;
  const totalSent = channels.reduce((acc, c) => acc + (c.stats?.sent_count || 0), 0);
  const totalErrors = channels.reduce((acc, c) => acc + (c.stats?.error_count || 0), 0);
  const coveredEvents = new Set(
    channels.filter((c) => c.enabled).flatMap((c) => c.events || []),
  ).size;
  const channelToRemove = removeIdx !== null ? channels[removeIdx] : null;
  const categoryNames = Array.from(
    new Set(['default', 'tv', 'movies', ...categories.map((c) => c.name)]),
  ).sort();

  const needsPriorityField =
    draft.type === 'ntfy' ||
    draft.type === 'pushover' ||
    draft.type === 'gotify' ||
    draft.type === 'telegram';

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 20 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Notifications</h1>
          <p className="page-desc">
            Multi-channel alerts for completed downloads, failures, password holds, and disk warnings — delivered natively without external runtimes.
          </p>
        </div>
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => openEditor(-1, emptyChannel())}
        >
          <IconPlus size={15} /> Add Channel
        </button>
      </div>

      <div className="grid-4">
        <div className="stat-card-surface">
          <div className="stat-label">Active Channels</div>
          <div className="stat-value tabular">{enabledCount} / {channels.length}</div>
          <div className="field-help">Live-reloaded in config.toml</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Events Covered</div>
          <div className="stat-value tabular">{coveredEvents} / {EVENT_META.length}</div>
          <div className="field-help">Across enabled channels</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Deliveries Sent</div>
          <div className="stat-value tabular">{totalSent}</div>
          <div className="field-help">Since daemon startup</div>
        </div>
        <div className="stat-card-surface">
          <div className="stat-label">Delivery Errors</div>
          <div className="stat-value tabular">{totalErrors}</div>
          <div className="field-help">
            {data && data.dropped_events > 0
              ? `${data.dropped_events} dropped (queue saturated)`
              : 'Async non-blocking queue'}
          </div>
        </div>
      </div>

      {data?.legacy_notify_url?.configured && (
        <div className="alert alert-info" role="status">
          <IconInfo />
          <span>
            Legacy <span className="mono">notify_url</span> ({data.legacy_notify_url.masked_host || 'configured'}) is active in{' '}
            <span className="mono">config.toml</span> and continues receiving system warnings after the 10-minute settle window.
          </span>
        </div>
      )}

      {channels.length === 0 ? (
        <div className="card empty-state">
          <IconBell size={32} />
          <div>
            No notification channels configured yet. Add Discord, ntfy, Pushover, Gotify, Telegram, Webhook, Email, or Apprise alerts.
          </div>
          <button
            type="button"
            className="btn btn-primary"
            onClick={() => openEditor(-1, emptyChannel())}
          >
            <IconPlus size={15} /> Add First Channel
          </button>
        </div>
      ) : (
        <div className="grid-2">
          {channels.map((ch, idx) => {
            const meta = PROVIDER_META[ch.type] || { label: ch.type, badge: 'badge-muted', summary: '' };
            const testRes = cardTestResult[ch.id];
            const isTesting = Boolean(cardTesting[ch.id]);

            return (
              <article
                key={ch.id}
                className="card"
                style={{
                  display: 'flex',
                  flexDirection: 'column',
                  gap: 14,
                  opacity: ch.enabled ? 1 : 0.72,
                }}
              >
                <div className="card-header" style={{ marginBottom: 0 }}>
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 4, minWidth: 0 }}>
                    <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                      <span className={`live-dot ${ch.enabled ? '' : 'paused'}`} aria-hidden="true" />
                      <h2 className="card-title">{ch.name}</h2>
                      <span className={`badge ${meta.badge}`}>{meta.label}</span>
                      {!ch.enabled && <span className="badge badge-muted">Disabled</span>}
                    </div>
                    <div className="field-help mono" style={{ wordBreak: 'break-all' }}>
                      {targetSummary(ch)}
                    </div>
                  </div>

                  <div style={{ display: 'flex', gap: 4, flexWrap: 'wrap', flexShrink: 0 }}>
                    <button
                      type="button"
                      className="btn btn-sm"
                      disabled={isTesting}
                      aria-label={`Send test notification to ${ch.name}`}
                      onClick={() => testSavedChannel(ch)}
                    >
                      <IconSend size={13} /> {isTesting ? 'Sending...' : 'Test'}
                    </button>
                    <button
                      type="button"
                      className="btn btn-sm"
                      aria-label={`Edit notification channel ${ch.name}`}
                      onClick={() => openEditor(idx, toEditModel(ch))}
                    >
                      <IconSliders size={13} /> Edit
                    </button>
                    <button
                      type="button"
                      className="btn btn-icon danger"
                      aria-label={`Delete notification channel ${ch.name}`}
                      title="Delete channel"
                      onClick={() => setRemoveIdx(idx)}
                    >
                      <IconTrash size={15} />
                    </button>
                  </div>
                </div>

                {/* Subscribed event chips */}
                <div className="notif-chip-row" aria-label="Subscribed events">
                  {ch.events.length === 0 ? (
                    <span className="badge badge-muted">No events selected</span>
                  ) : (
                    ch.events.map((ev) => {
                      const em = EVENT_META.find((m) => m.id === ev);
                      const cls =
                        ev === 'failed'
                          ? 'badge-rose'
                          : ev === 'complete' || ev === 'queue_done'
                            ? 'badge-green'
                            : ev === 'password' || ev === 'warning'
                              ? 'badge-amber'
                              : 'badge-sky';
                      return (
                        <span key={ev} className={`badge ${cls}`}>
                          {em?.short || ev}
                        </span>
                      );
                    })
                  )}
                  <span className="badge badge-muted">
                    {ch.categories.length === 0 ? 'All categories' : ch.categories.join(', ')}
                  </span>
                </div>

                {/* Inline Test result */}
                {testRes && (
                  <div
                    className={`alert ${testRes.ok ? 'alert-ok' : 'alert-error'}`}
                    role={testRes.ok ? 'status' : 'alert'}
                    style={{ padding: '8px 12px', fontSize: 12.5 }}
                  >
                    {testRes.ok ? (
                      <>
                        <IconCheck size={14} />
                        <span>Test delivered in {testRes.latency_ms} ms</span>
                      </>
                    ) : (
                      <>
                        <IconAlert size={14} />
                        <span>Test failed: {testRes.error}</span>
                      </>
                    )}
                  </div>
                )}

                {ch.stats?.last_error && (
                  <div className="alert alert-warn" role="status" style={{ padding: '8px 12px', fontSize: 12 }}>
                    <IconAlert size={14} />
                    <span>Last error: {ch.stats.last_error}</span>
                  </div>
                )}

                <div className="notif-card-meta">
                  <div className="tabular mono" style={{ color: 'var(--text-secondary)' }}>
                    {ch.stats?.sent_count || 0} sent · {ch.stats?.error_count || 0} err
                    {ch.stats?.last_sent_at ? ` · Last ${formatTimestamp(ch.stats.last_sent_at)}` : ' · Not sent yet'}
                  </div>
                  <button
                    type="button"
                    className="btn btn-xs"
                    disabled={saving}
                    aria-pressed={ch.enabled}
                    onClick={() => toggleEnabled(idx)}
                  >
                    {ch.enabled ? 'Disable' : 'Enable'}
                  </button>
                </div>
              </article>
            );
          })}
        </div>
      )}

      <Modal
        open={editingIdx !== null}
        title={editingIdx === -1 ? 'Add Notification Channel' : 'Edit Notification Channel'}
        description="Secrets are stored with mode 0600 permissions in config.toml, scrubbed from logs, and never returned after saving."
        onClose={() => setEditingIdx(null)}
        maxWidth={680}
      >
        <form onSubmit={submitForm} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <ErrorSummary errors={errorList} summaryRef={errorSummaryRef} />

          <div className="grid-2">
            <div className="field">
              <label htmlFor="notif-name">Channel name *</label>
              <input
                id="notif-name"
                type="text"
                required
                placeholder="Discord Homelab"
                value={draft.name}
                aria-invalid={Boolean(fieldErrors['notif-name']) || undefined}
                aria-describedby={fieldErrors['notif-name'] ? 'notif-name-err' : undefined}
                onChange={(e) => setDraft({ ...draft, name: e.target.value })}
              />
              {fieldErrors['notif-name'] && (
                <p id="notif-name-err" className="field-error">{fieldErrors['notif-name']}</p>
              )}
            </div>

            <div className="field">
              <label htmlFor="notif-type">Provider</label>
              <select
                id="notif-type"
                value={draft.type}
                onChange={(e) => changeDraftType(e.target.value as NotificationType)}
              >
                {PROVIDER_ORDER.map((t) => (
                  <option key={t} value={t}>
                    {PROVIDER_META[t].label}
                  </option>
                ))}
              </select>
              <span className="field-help">{PROVIDER_META[draft.type].summary}</span>
            </div>
          </div>

          {/* Provider-specific fields */}
          {(draft.type === 'discord' ||
            draft.type === 'ntfy' ||
            draft.type === 'gotify' ||
            draft.type === 'webhook' ||
            draft.type === 'apprise') && (
            <div className="field">
              <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                <label htmlFor="notif-url">
                  {draft.type === 'discord'
                    ? 'Discord Webhook URL *'
                    : draft.type === 'ntfy'
                      ? 'ntfy Topic URL *'
                      : draft.type === 'gotify'
                        ? 'Gotify Server URL *'
                        : draft.type === 'apprise'
                          ? 'Apprise API Endpoint URL *'
                          : 'Webhook URL *'}
                </label>
                {draft.has_url && draft.url === '' && draft.keep_url && (
                  <span className="badge badge-green">Saved URL retained ({draft.url_masked})</span>
                )}
              </div>
              <div className="input-group">
                <input
                  id="notif-url"
                  type={showSecret ? 'text' : draft.type === 'discord' || draft.type === 'webhook' ? 'password' : 'url'}
                  className="mono"
                  autoComplete="off"
                  spellCheck={false}
                  placeholder={
                    draft.has_url && draft.keep_url
                      ? 'Leave blank to keep saved URL'
                      : draft.type === 'discord'
                        ? 'https://discord.com/api/webhooks/...'
                        : draft.type === 'ntfy'
                          ? 'https://ntfy.sh/my-nzbduck-topic'
                          : draft.type === 'gotify'
                            ? 'https://gotify.example.org'
                            : draft.type === 'apprise'
                              ? 'http://apprise.lan:8000/notify/nzbduck'
                              : 'https://hooks.example.org/nzbduck'
                  }
                  value={draft.url}
                  aria-invalid={Boolean(fieldErrors['notif-url']) || undefined}
                  aria-describedby={fieldErrors['notif-url'] ? 'notif-url-err' : 'notif-url-help'}
                  onChange={(e) =>
                    setDraft({
                      ...draft,
                      url: e.target.value,
                      keep_url: e.target.value === '' && draft.has_url,
                    })
                  }
                />
                {(draft.type === 'discord' || draft.type === 'webhook') && (
                  <button
                    type="button"
                    className="btn btn-sm"
                    aria-pressed={showSecret}
                    onClick={() => setShowSecret((v) => !v)}
                  >
                    {showSecret ? 'Hide' : 'Show'}
                  </button>
                )}
              </div>
              {fieldErrors['notif-url'] ? (
                <p id="notif-url-err" className="field-error">{fieldErrors['notif-url']}</p>
              ) : (
                <span id="notif-url-help" className="field-help">
                  Private LAN or Docker endpoints require matching entries in General Settings → Allowed Private URLs.
                </span>
              )}
            </div>
          )}

          {(draft.type === 'ntfy' ||
            draft.type === 'pushover' ||
            draft.type === 'gotify' ||
            draft.type === 'telegram' ||
            draft.type === 'webhook' ||
            draft.type === 'apprise') && (
            <div className="grid-2">
              <div className="field">
                <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                  <label htmlFor="notif-token">
                    {draft.type === 'pushover'
                      ? 'API Token *'
                      : draft.type === 'gotify'
                        ? 'Application Token *'
                        : draft.type === 'telegram'
                          ? 'Bot Token *'
                          : draft.type === 'ntfy'
                            ? 'Access Token / Password (optional)'
                            : 'Bearer Token (optional)'}
                  </label>
                  {draft.has_token && draft.token === '' && draft.keep_token && (
                    <span className="badge badge-green">Saved</span>
                  )}
                </div>
                <div className="input-group">
                  <input
                    id="notif-token"
                    type={showSecret ? 'text' : 'password'}
                    className="mono"
                    autoComplete="new-password"
                    placeholder={
                      draft.has_token && draft.keep_token
                        ? 'Leave blank to keep saved token'
                        : draft.type === 'telegram'
                          ? '123456:ABC-DEF...'
                          : 'Token'
                    }
                    value={draft.token}
                    aria-invalid={Boolean(fieldErrors['notif-token']) || undefined}
                    aria-describedby={fieldErrors['notif-token'] ? 'notif-token-err' : undefined}
                    onChange={(e) =>
                      setDraft({
                        ...draft,
                        token: e.target.value,
                        keep_token: e.target.value === '' && draft.has_token,
                      })
                    }
                  />
                  <button
                    type="button"
                    className="btn btn-sm"
                    aria-pressed={showSecret}
                    onClick={() => setShowSecret((v) => !v)}
                  >
                    {showSecret ? 'Hide' : 'Show'}
                  </button>
                </div>
                {fieldErrors['notif-token'] && (
                  <p id="notif-token-err" className="field-error">{fieldErrors['notif-token']}</p>
                )}
              </div>

              {(draft.type === 'pushover' ||
                draft.type === 'telegram' ||
                draft.type === 'ntfy' ||
                draft.type === 'apprise') && (
                <div className="field">
                  <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                    <label htmlFor="notif-user-key">
                      {draft.type === 'pushover'
                        ? 'User / Group Key *'
                        : draft.type === 'telegram'
                          ? 'Chat ID *'
                          : draft.type === 'ntfy'
                            ? 'Username (Basic Auth, optional)'
                            : 'Apprise URLs or Tag (optional)'}
                    </label>
                    {isSecretUserKey(draft.type) && draft.has_user_key && draft.user_key === '' && draft.keep_user_key && (
                      <span className="badge badge-green">Saved</span>
                    )}
                  </div>
                  <input
                    id="notif-user-key"
                    type={isSecretUserKey(draft.type) && !showSecret ? 'password' : 'text'}
                    className="mono"
                    autoComplete="off"
                    placeholder={
                      isSecretUserKey(draft.type) && draft.has_user_key && draft.keep_user_key
                        ? 'Leave blank to keep saved value'
                        : draft.type === 'telegram'
                          ? '-1001234567890'
                          : draft.type === 'apprise'
                            ? 'tag name or stateless apprise URL(s)'
                            : draft.type === 'ntfy'
                              ? 'Leave blank for Bearer token'
                              : 'uQiRzpo4DXghDmr9QzzfQu27cmVRsG'
                    }
                    value={draft.user_key}
                    aria-invalid={Boolean(fieldErrors['notif-user-key']) || undefined}
                    aria-describedby={fieldErrors['notif-user-key'] ? 'notif-user-key-err' : undefined}
                    onChange={(e) =>
                      setDraft({
                        ...draft,
                        user_key: e.target.value,
                        keep_user_key:
                          isSecretUserKey(draft.type) && e.target.value === '' && draft.has_user_key,
                      })
                    }
                  />
                  {fieldErrors['notif-user-key'] && (
                    <p id="notif-user-key-err" className="field-error">{fieldErrors['notif-user-key']}</p>
                  )}
                </div>
              )}
            </div>
          )}

          {draft.type === 'email' && (
            <>
              <div className="grid-2">
                <div className="field">
                  <label htmlFor="notif-smtp-host">SMTP Host *</label>
                  <input
                    id="notif-smtp-host"
                    type="text"
                    className="mono"
                    placeholder="smtp.example.org"
                    value={draft.smtp_host}
                    aria-invalid={Boolean(fieldErrors['notif-smtp-host']) || undefined}
                    aria-describedby={fieldErrors['notif-smtp-host'] ? 'notif-smtp-host-err' : undefined}
                    onChange={(e) => setDraft({ ...draft, smtp_host: e.target.value })}
                  />
                  {fieldErrors['notif-smtp-host'] && (
                    <p id="notif-smtp-host-err" className="field-error">{fieldErrors['notif-smtp-host']}</p>
                  )}
                </div>
                <div className="field">
                  <label htmlFor="notif-smtp-port">SMTP Port *</label>
                  <input
                    id="notif-smtp-port"
                    type="number"
                    min={1}
                    max={65535}
                    value={draft.smtp_port}
                    aria-invalid={Boolean(fieldErrors['notif-smtp-port']) || undefined}
                    aria-describedby={fieldErrors['notif-smtp-port'] ? 'notif-smtp-port-err' : 'notif-smtp-port-help'}
                    onChange={(e) =>
                      setDraft({ ...draft, smtp_port: parseInt(e.target.value, 10) || 0 })
                    }
                  />
                  {fieldErrors['notif-smtp-port'] ? (
                    <p id="notif-smtp-port-err" className="field-error">{fieldErrors['notif-smtp-port']}</p>
                  ) : (
                    <span id="notif-smtp-port-help" className="field-help">587 (STARTTLS) or 465 (implicit TLS).</span>
                  )}
                </div>
              </div>

              <div className="grid-2">
                <div className="field">
                  <label htmlFor="notif-email-from">From Address *</label>
                  <input
                    id="notif-email-from"
                    type="email"
                    placeholder="nzbduck@example.org"
                    value={draft.email_from}
                    aria-invalid={Boolean(fieldErrors['notif-email-from']) || undefined}
                    aria-describedby={fieldErrors['notif-email-from'] ? 'notif-email-from-err' : undefined}
                    onChange={(e) => setDraft({ ...draft, email_from: e.target.value })}
                  />
                  {fieldErrors['notif-email-from'] && (
                    <p id="notif-email-from-err" className="field-error">{fieldErrors['notif-email-from']}</p>
                  )}
                </div>
                <div className="field">
                  <label htmlFor="notif-email-to">To Address(es) *</label>
                  <input
                    id="notif-email-to"
                    type="text"
                    placeholder="ops@example.org"
                    value={draft.email_to}
                    aria-invalid={Boolean(fieldErrors['notif-email-to']) || undefined}
                    aria-describedby={fieldErrors['notif-email-to'] ? 'notif-email-to-err' : 'notif-email-to-help'}
                    onChange={(e) => setDraft({ ...draft, email_to: e.target.value })}
                  />
                  {fieldErrors['notif-email-to'] ? (
                    <p id="notif-email-to-err" className="field-error">{fieldErrors['notif-email-to']}</p>
                  ) : (
                    <span id="notif-email-to-help" className="field-help">Separate multiple recipients with commas.</span>
                  )}
                </div>
              </div>

              <div className="grid-2">
                <div className="field">
                  <label htmlFor="notif-smtp-user">SMTP Username (optional)</label>
                  <input
                    id="notif-smtp-user"
                    type="text"
                    autoComplete="username"
                    value={draft.smtp_user}
                    aria-invalid={Boolean(fieldErrors['notif-smtp-user']) || undefined}
                    aria-describedby={fieldErrors['notif-smtp-user'] ? 'notif-smtp-user-err' : undefined}
                    onChange={(e) => setDraft({ ...draft, smtp_user: e.target.value })}
                  />
                  {fieldErrors['notif-smtp-user'] && (
                    <p id="notif-smtp-user-err" className="field-error">{fieldErrors['notif-smtp-user']}</p>
                  )}
                </div>
                <div className="field">
                  <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
                    <label htmlFor="notif-smtp-pass">SMTP Password</label>
                    {draft.has_smtp_pass && draft.smtp_pass === '' && draft.keep_smtp_pass && (
                      <span className="badge badge-green">Saved</span>
                    )}
                  </div>
                  <div className="input-group">
                    <input
                      id="notif-smtp-pass"
                      type={showSecret ? 'text' : 'password'}
                      autoComplete="new-password"
                      placeholder={
                        draft.has_smtp_pass && draft.keep_smtp_pass
                          ? 'Leave blank to keep saved password'
                          : 'SMTP password'
                      }
                      value={draft.smtp_pass}
                      onChange={(e) =>
                        setDraft({
                          ...draft,
                          smtp_pass: e.target.value,
                          keep_smtp_pass: e.target.value === '' && draft.has_smtp_pass,
                        })
                      }
                    />
                    <button
                      type="button"
                      className="btn btn-sm"
                      aria-pressed={showSecret}
                      onClick={() => setShowSecret((v) => !v)}
                    >
                      {showSecret ? 'Hide' : 'Show'}
                    </button>
                  </div>
                </div>
              </div>
            </>
          )}

          {needsPriorityField && (
            <div className="grid-2">
              <div className="field">
                <label htmlFor="notif-priority">Priority override</label>
                <select
                  id="notif-priority"
                  value={draft.priority}
                  onChange={(e) =>
                    setDraft({ ...draft, priority: e.target.value as NotificationPriority })
                  }
                >
                  <option value="default">Default (auto by severity)</option>
                  <option value="low">Low / Silent</option>
                  <option value="high">High</option>
                </select>
              </div>
              <div className="field" style={{ justifyContent: 'flex-end' }}>
                <label className="checkbox-row" style={{ marginTop: 22 }}>
                  <input
                    type="checkbox"
                    checked={draft.enabled}
                    onChange={(e) => setDraft({ ...draft, enabled: e.target.checked })}
                  />
                  <span>Channel enabled</span>
                </label>
              </div>
            </div>
          )}

          {!needsPriorityField && (
            <label className="checkbox-row">
              <input
                type="checkbox"
                checked={draft.enabled}
                onChange={(e) => setDraft({ ...draft, enabled: e.target.checked })}
              />
              <span>Channel enabled</span>
            </label>
          )}

          {/* Event subscription matrix */}
          <fieldset className="field-group">
            <legend>Subscribed Events</legend>
            <div className="notif-event-grid">
              {EVENT_META.map((ev) => (
                <label key={ev.id} className="checkbox-row notif-event-option">
                  <input
                    type="checkbox"
                    checked={draft.events.includes(ev.id)}
                    onChange={() => toggleDraftEvent(ev.id)}
                  />
                  <span style={{ display: 'flex', flexDirection: 'column', gap: 1 }}>
                    <strong style={{ fontSize: 13 }}>{ev.label}</strong>
                    <span className="field-help" style={{ fontSize: 11.5 }}>{ev.desc}</span>
                  </span>
                </label>
              ))}
            </div>
          </fieldset>

          {/* Optional category scope */}
          <fieldset className="field-group">
            <legend>Category Scope (optional)</legend>
            <div className="notif-chip-row">
              <button
                type="button"
                className={`notif-chip ${draft.categories.length === 0 ? 'active' : ''}`}
                aria-pressed={draft.categories.length === 0}
                onClick={() => setDraft({ ...draft, categories: [] })}
              >
                All categories
              </button>
              {categoryNames.map((cat) => {
                const active = draft.categories.includes(cat);
                return (
                  <button
                    key={cat}
                    type="button"
                    className={`notif-chip ${active ? 'active' : ''}`}
                    aria-pressed={active}
                    onClick={() => toggleDraftCategory(cat)}
                  >
                    {cat}
                  </button>
                );
              })}
            </div>
            <span className="field-help">
              Leave on All categories to notify for every job, or pick specific categories. System warnings and queue-done events always deliver.
            </span>
          </fieldset>

          <div aria-live="polite">
            {modalTestResult && (
              <div
                className={`alert ${modalTestResult.ok ? 'alert-ok' : 'alert-error'}`}
                role={modalTestResult.ok ? 'status' : 'alert'}
              >
                {modalTestResult.ok ? (
                  <>
                    <IconShield />
                    <span>Test notification delivered ({modalTestResult.latency_ms} ms)</span>
                  </>
                ) : (
                  <>
                    <IconAlert />
                    <span>Test failed: {modalTestResult.error}</span>
                  </>
                )}
              </div>
            )}
          </div>

          <div className="btn-row" style={{ justifyContent: 'space-between', paddingTop: 4 }}>
            <button
              type="button"
              className="btn"
              disabled={testingModal || saving}
              onClick={testModalDraft}
            >
              <IconSend size={14} /> {testingModal ? 'Sending test...' : 'Send Test'}
            </button>
            <div className="btn-row">
              <button type="button" className="btn" disabled={saving} onClick={() => setEditingIdx(null)}>
                Cancel
              </button>
              <button type="submit" className="btn btn-primary" disabled={saving}>
                {saving ? 'Saving...' : 'Save Channel'}
              </button>
            </div>
          </div>
        </form>
      </Modal>

      <ConfirmDialog
        open={removeIdx !== null && channelToRemove !== null}
        title="Delete Notification Channel?"
        description={
          channelToRemove
            ? `Remove "${channelToRemove.name}" (${PROVIDER_META[channelToRemove.type]?.label || channelToRemove.type})? Pending events will no longer deliver to this channel.`
            : ''
        }
        confirmLabel="Delete Channel"
        danger
        busy={saving}
        onCancel={() => setRemoveIdx(null)}
        onConfirm={() => {
          if (removeIdx === null) return;
          const remaining = channels.filter((_, i) => i !== removeIdx).map(toEditModel);
          persistAll(remaining, `Deleted notification channel "${channelToRemove?.name}"`, false);
        }}
      />
    </div>
  );
};
