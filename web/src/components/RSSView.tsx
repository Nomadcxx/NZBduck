import React, { useEffect, useState } from 'react';
import {
  apiFetch,
  CategoryView,
  formatBytes,
  formatTimestamp,
  RSSFeedView,
  RSSFilter,
  RSSFilterMode,
  RSSItem,
  RSSItemsResponse,
  RSSResponse,
} from '../api';
import { IconAlert, IconDownload, IconEye, IconPlus, IconRefresh, IconRSS, IconSliders, IconTrash } from '../icons';
import { ConfirmDialog, Modal } from './Modal';

interface Props {
  categories: CategoryView[];
  onNotify: (msg: string, isError?: boolean) => void;
  onApplied: () => void;
}

interface Draft {
  id: string;
  name: string;
  url: string;
  enabled: boolean;
  interval: string;
  category: string;
  priority: string;
  filters: Array<{ mode: RSSFilterMode; pattern: string; min: string; max: string }>;
}

const MODE_LABEL: Record<RSSFilterMode, string> = {
  accept: 'Accept',
  reject: 'Reject',
  require: 'Require',
};

const MiB = 1 << 20;

function toDraft(f?: RSSFeedView): Draft {
  return {
    id: f?.id || '',
    name: f?.name || '',
    url: '',
    enabled: f ? f.enabled : true,
    interval: String(f?.interval_minutes || 15),
    category: f?.category || 'default',
    priority: f?.priority == null ? '' : String(f.priority),
    filters: (f?.filters || []).map((x) => ({
      mode: x.mode,
      pattern: x.pattern,
      min: x.min_bytes ? String(Math.round(x.min_bytes / MiB)) : '',
      max: x.max_bytes ? String(Math.round(x.max_bytes / MiB)) : '',
    })),
  };
}

// toPayload turns a feed into the PUT shape. An empty url keeps the saved one.
function toPayload(f: RSSFeedView | Draft) {
  if ('url_masked' in f) {
    return {
      id: f.id,
      name: f.name,
      url: '',
      enabled: f.enabled,
      interval_minutes: f.interval_minutes,
      category: f.category,
      priority: f.priority,
      filters: f.filters,
    };
  }
  const filters: RSSFilter[] = f.filters.map((x) => ({
    mode: x.mode,
    pattern: x.pattern.trim(),
    min_bytes: (parseInt(x.min, 10) || 0) * MiB,
    max_bytes: (parseInt(x.max, 10) || 0) * MiB,
  }));
  return {
    id: f.id,
    name: f.name.trim(),
    url: f.url.trim(),
    enabled: f.enabled,
    interval_minutes: parseInt(f.interval, 10) || 15,
    category: f.category,
    priority: f.priority === '' ? null : parseInt(f.priority, 10),
    filters,
  };
}

function describeFilter(f: RSSFilter): string {
  const parts = [f.pattern ? `"${f.pattern}"` : 'any title'];
  if (f.min_bytes) parts.push(`≥ ${formatBytes(f.min_bytes)}`);
  if (f.max_bytes) parts.push(`≤ ${formatBytes(f.max_bytes)}`);
  return `${MODE_LABEL[f.mode]} ${parts.join(', ')}`;
}

export const RSSView: React.FC<Props> = ({ categories, onNotify, onApplied }) => {
  const [feeds, setFeeds] = useState<RSSFeedView[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [editIdx, setEditIdx] = useState(-1);
  const [saving, setSaving] = useState(false);
  const [busyId, setBusyId] = useState('');
  const [removeIdx, setRemoveIdx] = useState<number | null>(null);
  const [preview, setPreview] = useState<{ feed: RSSFeedView; items: RSSItem[] } | null>(null);

  const load = async () => {
    try {
      const res = await apiFetch<RSSResponse>('/api/v1/rss');
      setFeeds(res.feeds || []);
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed to load feeds', true);
    } finally {
      setLoaded(true);
    }
  };

  useEffect(() => {
    load();
  }, []);

  const saveAll = async (next: Array<ReturnType<typeof toPayload>>, ok: string) => {
    setSaving(true);
    try {
      const res = await apiFetch<RSSResponse>('/api/v1/rss', { method: 'PUT', body: JSON.stringify({ feeds: next }) });
      setFeeds(res.feeds || []);
      onNotify(ok);
      return true;
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed to save feeds', true);
      return false;
    } finally {
      setSaving(false);
    }
  };

  const submitDraft = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!draft) return;
    const next = feeds.map(toPayload);
    if (editIdx < 0) next.push(toPayload(draft));
    else next[editIdx] = toPayload(draft);
    if (await saveAll(next, editIdx < 0 ? `Added feed ${draft.name.trim()}` : `Saved feed ${draft.name.trim()}`)) {
      setDraft(null);
    }
  };

  const readNow = async (f: RSSFeedView) => {
    setBusyId(f.id);
    try {
      const res = await apiFetch<RSSItemsResponse>(`/api/v1/rss/${f.id}/read`, { method: 'POST' });
      onNotify(
        res.error
          ? `${f.name}: ${res.error}`
          : `${f.name}: ${res.items.length} items, ${res.queued} queued`,
        Boolean(res.error),
      );
      if (res.queued > 0) onApplied();
      await load();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Read failed', true);
    } finally {
      setBusyId('');
    }
  };

  const openPreview = async (f: RSSFeedView) => {
    setBusyId(f.id);
    try {
      const res = await apiFetch<RSSItemsResponse>(`/api/v1/rss/${f.id}/preview`, { method: 'POST' });
      setPreview({ feed: f, items: res.items || [] });
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Preview failed', true);
    } finally {
      setBusyId('');
    }
  };

  const download = async (f: RSSFeedView, it: RSSItem) => {
    setBusyId(it.key);
    try {
      const res = await apiFetch<{ id: number }>(`/api/v1/rss/${f.id}/download`, {
        method: 'POST',
        body: JSON.stringify({ key: it.key }),
      });
      onNotify(`Queued ${it.title} as job #${res.id}`);
      setPreview((p) => p && { ...p, items: p.items.map((x) => (x.key === it.key ? { ...x, seen: true, job: res.id } : x)) });
      onApplied();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Download failed', true);
    } finally {
      setBusyId('');
    }
  };

  const catOptions = Array.from(new Set(['default', ...categories.filter((c) => c.bound).map((c) => c.name)]));
  const setFilter = (i: number, patch: Partial<Draft['filters'][number]>) =>
    setDraft((d) => d && { ...d, filters: d.filters.map((x, k) => (k === i ? { ...x, ...patch } : x)) });

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 20 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">RSS Feeds</h1>
          <p className="page-desc">
            Read indexer feeds on a timer and queue the releases your filters accept. A new feed's first read only marks what is
            already there, so it never grabs the backlog.
          </p>
        </div>
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => {
            setEditIdx(-1);
            setDraft(toDraft());
          }}
        >
          <IconPlus size={15} /> Add Feed
        </button>
      </div>

      {loaded && feeds.length === 0 ? (
        <div className="card empty-state">
          <IconRSS size={32} />
          <div>No feeds yet. Add an indexer's RSS link, then filters such as Accept "1080p" or Reject "cam".</div>
        </div>
      ) : (
        <div className="grid-2">
          {feeds.map((f, idx) => (
            <article key={f.id} className="card" style={{ display: 'flex', flexDirection: 'column', gap: 12, opacity: f.enabled ? 1 : 0.72 }}>
              <div className="card-header" style={{ marginBottom: 0 }}>
                <div style={{ display: 'flex', flexDirection: 'column', gap: 6, minWidth: 0 }}>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                    <span className={`live-dot ${f.enabled ? '' : 'paused'}`} aria-hidden="true" />
                    <h2 className="card-title">{f.name}</h2>
                    {!f.enabled && <span className="badge badge-muted">Disabled</span>}
                  </div>
                  <span className="field-help mono" style={{ overflowWrap: 'anywhere' }}>{f.url_masked}</span>
                </div>
              </div>
              <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
                <span className="badge badge-sky">{f.category}</span>
                <span className="badge badge-muted">every {f.interval_minutes} min</span>
                {f.priority != null && <span className="badge badge-muted">priority {['low', 'normal', 'high'][f.priority + 1]}</span>}
              </div>
              <div className="field-help">
                {f.filters.length === 0 ? 'No filters: every new release is queued.' : f.filters.map(describeFilter).join(' · ')}
              </div>
              <div className="field-help tabular">
                {f.stats.last_read_at
                  ? `Last read ${formatTimestamp(f.stats.last_read_at)}: ${f.stats.items} items, ${f.stats.queued} queued since start.`
                  : 'Not read since NZBduck started.'}
              </div>
              {f.stats.last_error && (
                <div className="queue-row-reason">
                  <IconAlert size={14} />
                  <span>{f.stats.last_error}</span>
                </div>
              )}
              <div className="btn-row">
                <button type="button" className="btn btn-sm" disabled={busyId !== ''} onClick={() => readNow(f)} aria-label={`Read ${f.name} now`}>
                  <IconRefresh size={13} /> {busyId === f.id ? 'Reading...' : 'Read Now'}
                </button>
                <button type="button" className="btn btn-sm" disabled={busyId !== ''} onClick={() => openPreview(f)} aria-label={`Preview ${f.name}`}>
                  <IconEye size={13} /> Preview
                </button>
                <button
                  type="button"
                  className="btn btn-sm"
                  aria-label={`Edit ${f.name}`}
                  onClick={() => {
                    setEditIdx(idx);
                    setDraft(toDraft(f));
                  }}
                >
                  <IconSliders size={13} /> Edit
                </button>
                <button type="button" className="btn btn-sm danger" aria-label={`Delete ${f.name}`} onClick={() => setRemoveIdx(idx)}>
                  <IconTrash size={13} />
                </button>
              </div>
            </article>
          ))}
        </div>
      )}

      {draft && (
        <Modal open title={editIdx < 0 ? 'Add Feed' : `Edit ${feeds[editIdx]?.name}`} onClose={() => setDraft(null)} maxWidth={640}>
          <form onSubmit={submitDraft} style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <div className="grid-2">
              <div className="field">
                <label htmlFor="rss-name">Name</label>
                <input id="rss-name" type="text" required value={draft.name} onChange={(e) => setDraft({ ...draft, name: e.target.value })} />
              </div>
              <div className="field">
                <label htmlFor="rss-interval">Read every (minutes)</label>
                <input
                  id="rss-interval"
                  type="number"
                  min={15}
                  max={1440}
                  value={draft.interval}
                  onChange={(e) => setDraft({ ...draft, interval: e.target.value })}
                />
              </div>
            </div>
            <div className="field">
              <label htmlFor="rss-url">Feed URL</label>
              <input
                id="rss-url"
                type="url"
                autoComplete="off"
                required={editIdx < 0}
                placeholder={editIdx < 0 ? 'https://indexer.example/rss?t=5000&apikey=…' : 'Leave blank to keep the saved URL'}
                value={draft.url}
                onChange={(e) => setDraft({ ...draft, url: e.target.value })}
              />
              <span className="field-help">The URL usually holds your indexer API key, so NZBduck never shows it again.</span>
            </div>
            <div className="grid-2">
              <div className="field">
                <label htmlFor="rss-cat">Category</label>
                <select id="rss-cat" value={draft.category} onChange={(e) => setDraft({ ...draft, category: e.target.value })}>
                  {Array.from(new Set([draft.category, ...catOptions])).map((c) => (
                    <option key={c} value={c}>{c}</option>
                  ))}
                </select>
              </div>
              <div className="field">
                <label htmlFor="rss-prio">Priority</label>
                <select id="rss-prio" value={draft.priority} onChange={(e) => setDraft({ ...draft, priority: e.target.value })}>
                  <option value="">Category default</option>
                  <option value="1">High</option>
                  <option value="0">Normal</option>
                  <option value="-1">Low</option>
                </select>
              </div>
            </div>
            <label className="checkbox-row">
              <input type="checkbox" checked={draft.enabled} onChange={(e) => setDraft({ ...draft, enabled: e.target.checked })} />
              <span>Read this feed automatically</span>
            </label>

            <div>
              <div className="section-kicker" style={{ marginBottom: 6 }}>Filters</div>
              <p className="field-help" style={{ margin: '0 0 8px' }}>
                Reject drops matching titles, Require drops titles that don't match, and when any Accept filter exists a title must
                match one. Patterns use * and ? and match anywhere; start with re: for a regular expression. Sizes are in MiB.
              </p>
              <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
                {draft.filters.map((x, i) => (
                  <div key={i} className="rss-filter-row">
                    <select aria-label={`Filter ${i + 1} mode`} value={x.mode} onChange={(e) => setFilter(i, { mode: e.target.value as RSSFilterMode })}>
                      {(Object.keys(MODE_LABEL) as RSSFilterMode[]).map((m) => (
                        <option key={m} value={m}>{MODE_LABEL[m]}</option>
                      ))}
                    </select>
                    <input
                      aria-label={`Filter ${i + 1} pattern`}
                      type="text"
                      placeholder="1080p"
                      value={x.pattern}
                      onChange={(e) => setFilter(i, { pattern: e.target.value })}
                    />
                    <input aria-label={`Filter ${i + 1} minimum MiB`} type="number" min={0} placeholder="min" value={x.min} onChange={(e) => setFilter(i, { min: e.target.value })} />
                    <input aria-label={`Filter ${i + 1} maximum MiB`} type="number" min={0} placeholder="max" value={x.max} onChange={(e) => setFilter(i, { max: e.target.value })} />
                    <button
                      type="button"
                      className="btn btn-icon"
                      aria-label={`Remove filter ${i + 1}`}
                      onClick={() => setDraft({ ...draft, filters: draft.filters.filter((_, k) => k !== i) })}
                    >
                      <IconTrash size={14} />
                    </button>
                  </div>
                ))}
              </div>
              <button
                type="button"
                className="btn btn-sm"
                style={{ marginTop: 8 }}
                onClick={() => setDraft({ ...draft, filters: [...draft.filters, { mode: 'accept', pattern: '', min: '', max: '' }] })}
              >
                <IconPlus size={13} /> Add Filter
              </button>
            </div>

            <div className="btn-row modal-footer-actions">
              <button type="button" className="btn" onClick={() => setDraft(null)}>Cancel</button>
              <button type="submit" className="btn btn-primary" disabled={saving}>{saving ? 'Saving...' : 'Save Feed'}</button>
            </div>
          </form>
        </Modal>
      )}

      {preview && (
        <Modal
          open
          variant="drawer"
          title={`Preview: ${preview.feed.name}`}
          description={`${preview.items.length} items. Nothing is queued unless you press Download.`}
          onClose={() => setPreview(null)}
          maxWidth={680}
        >
          {preview.items.length === 0 ? (
            <div className="field-help">The feed has no items right now.</div>
          ) : (
            <ul className="insp-files" aria-label="Feed items">
              {preview.items.map((it) => (
                <li key={it.key} className="insp-file">
                  <div className="insp-file-top">
                    <span className="insp-file-name">{it.title}</span>
                    <span className="field-help tabular">{it.size ? formatBytes(it.size) : ''}</span>
                  </div>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', justifyContent: 'space-between' }}>
                    <span className="field-help">
                      <span className={`badge ${it.matched ? 'badge-green' : 'badge-muted'}`}>{it.matched ? 'Match' : 'Skip'}</span> {it.reason}
                      {it.job ? ` · job #${it.job}` : it.seen ? ' · seen' : ''}
                    </span>
                    {!it.job && (
                      <button type="button" className="btn btn-xs" disabled={busyId !== ''} onClick={() => download(preview.feed, it)} aria-label={`Download ${it.title}`}>
                        <IconDownload size={12} /> Download
                      </button>
                    )}
                  </div>
                </li>
              ))}
            </ul>
          )}
        </Modal>
      )}

      <ConfirmDialog
        open={removeIdx !== null}
        title={`Delete feed ${removeIdx !== null ? feeds[removeIdx]?.name : ''}?`}
        description="NZBduck stops reading it and forgets which of its items it has seen. Jobs it already queued stay."
        confirmLabel="Delete Feed"
        busy={saving}
        onCancel={() => setRemoveIdx(null)}
        onConfirm={async () => {
          if (removeIdx === null) return;
          const name = feeds[removeIdx]?.name;
          if (await saveAll(feeds.filter((_, k) => k !== removeIdx).map(toPayload), `Deleted feed ${name}`)) setRemoveIdx(null);
        }}
      />
    </div>
  );
};
