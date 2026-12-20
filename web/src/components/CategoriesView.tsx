import React, { useRef, useState } from 'react';
import { apiFetch, CategoryPolicy, CategoryView, formatBytes, PP_LABELS } from '../api';
import {
  IconAlert,
  IconArrowRight,
  IconCheck,
  IconDisk,
  IconFilm,
  IconFolder,
  IconHeadphones,
  IconLayers,
  IconPlus,
  IconSliders,
  IconTrash,
} from '../icons';
import { ConfirmDialog, ErrorSummary, FormFieldError, Modal } from './Modal';

interface Props {
  categories: CategoryView[];
  onRefresh: () => void;
  onNotify: (msg: string, isError?: boolean) => void;
}

type ContentMode = 'any' | 'video' | 'audio';
type StorageMode = 'same' | 'stage' | 'work';

const resolveContent = (p: CategoryPolicy): ContentMode => {
  if (p.content === 'video' || p.content === 'audio' || p.content === 'any') {
    return p.content;
  }
  if (p.video_only) return 'video';
  if (p.library) return 'audio';
  return 'any';
};

const defaultPolicy = (): CategoryPolicy => ({
  video_only: false,
  content: 'any',
  detect_moves: false,
  keep_extras: true,
  keep_archives: false,
  keep_parity: false,
  warn_days: 0,
  warn_bytes: 0,
  expire_days: 0,
  password_hold_hours: 0,
  priority: 0,
  library: '',
  pp_mode: 3,
});

const CATEGORY_NAME_RE = /^[a-zA-Z0-9_-]{1,64}$/;

function mountShortName(p?: string): string {
  if (!p) return 'Main';
  const parts = p.split('/').filter(Boolean);
  if (parts[0] === 'mnt' && parts[1]) return parts[1];
  if (parts[0] === 'media' && parts[2]) return parts[2];
  if (parts[0] === 'media' && parts[1]) return parts[1];
  if (parts[0] === 'Volumes' && parts[1]) return parts[1];
  if (parts.length >= 2) return `/${parts[0]}/${parts[1]}`;
  return parts[0] ? `/${parts[0]}` : 'Local';
}

export const CategoriesView: React.FC<Props> = ({ categories, onRefresh, onNotify }) => {
  const [editCat, setEditCat] = useState<{ name: string; policy: CategoryPolicy; isNew: boolean } | null>(null);
  const [editErrors, setEditErrors] = useState<Record<string, string>>({});
  const [editErrorList, setEditErrorList] = useState<FormFieldError[]>([]);
  const [bindCat, setBindCat] = useState<string | null>(null);
  const [bindMode, setBindMode] = useState<StorageMode>('same');
  const [bindPath, setBindPath] = useState('');
  const [stagePath, setStagePath] = useState('');
  const [workPath, setWorkPath] = useState('');
  const [bindErrors, setBindErrors] = useState<Record<string, string>>({});
  const [bindErrorList, setBindErrorList] = useState<FormFieldError[]>([]);
  const [deleteCat, setDeleteCat] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [hook, setHook] = useState({ saved: '', hasSecret: false, url: '', secret: '', remove: false });
  const editErrRef = useRef<HTMLDivElement | null>(null);
  const bindErrRef = useRef<HTMLDivElement | null>(null);

  const openEditModal = (name: string, policy: CategoryPolicy, isNew: boolean, webhook?: CategoryView['webhook']) => {
    const content = resolveContent(policy);
    setHook({ saved: webhook?.url_masked || '', hasSecret: Boolean(webhook?.has_secret), url: '', secret: '', remove: false });
    setEditErrors({});
    setEditErrorList([]);
    setEditCat({
      name,
      policy: { ...policy, content, video_only: content === 'video' },
      isNew,
    });
  };

  const openBindModal = (name: string) => {
    setBindErrors({});
    setBindErrorList([]);
    setBindMode('same');
    setBindPath('');
    setStagePath('');
    setWorkPath('');
    setBindCat(name);
  };

  const setContentMode = (mode: ContentMode) => {
    if (!editCat) return;
    setEditCat({
      ...editCat,
      policy: { ...editCat.policy, content: mode, video_only: mode === 'video' },
    });
  };

  const savePolicy = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!editCat) return;
    const errs: Record<string, string> = {};
    const list: FormFieldError[] = [];
    const addErr = (fieldId: string, message: string) => {
      errs[fieldId] = message;
      list.push({ fieldId, message });
    };

    const cleanName = editCat.name.trim().toLowerCase();
    if (editCat.isNew && !CATEGORY_NAME_RE.test(cleanName)) {
      addErr('cat-name-input', 'Category name must be 1–64 letters, numbers, hyphens, or underscores.');
    }
    if (editCat.policy.warn_days < 0 || editCat.policy.warn_days > 36500) {
      addErr('cat-warndays', 'Unclaimed warn age must be between 0 (automatic) and 36500 days.');
    }
    if (editCat.policy.expire_days < 0 || editCat.policy.expire_days > 36500) {
      addErr('cat-expire', 'Auto-expiry must be between 0 (off) and 36500 days.');
    }
    if (editCat.policy.library && !editCat.policy.library.startsWith('/')) {
      addErr('cat-library', 'Library folder must be an absolute path.');
    }
    if (hook.url.trim() && !/^https?:\/\/\S+$/i.test(hook.url.trim())) {
      addErr('cat-hook', 'Webhook must be an http or https address.');
    }
    if (editCat.policy.password_hold_hours < 0 || editCat.policy.password_hold_hours > 720) {
      addErr('cat-pwhold', 'Password hold must be between 0 and 720 hours.');
    }
    setEditErrors(errs);
    setEditErrorList(list);
    if (list.length > 0) {
      requestAnimationFrame(() => editErrRef.current?.focus());
      return;
    }

    const content = resolveContent(editCat.policy);
    const payload: CategoryPolicy & { post_webhook_url?: string; post_webhook_secret?: string } = {
      ...editCat.policy,
      content,
      video_only: content === 'video',
    };
    // Omitted webhook fields keep the saved ones.
    if (hook.remove) payload.post_webhook_url = '';
    else if (hook.url.trim()) payload.post_webhook_url = hook.url.trim();
    if (!hook.remove && hook.secret) payload.post_webhook_secret = hook.secret;

    setBusy(true);
    try {
      await apiFetch(`/api/v1/categories/${encodeURIComponent(cleanName)}`, {
        method: 'PUT',
        body: JSON.stringify(payload),
      });
      onNotify(`Saved policy for category "${cleanName}"`);
      setEditCat(null);
      onRefresh();
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Failed to save category';
      setEditErrorList([{ fieldId: '', message: msg }]);
      requestAnimationFrame(() => editErrRef.current?.focus());
      onNotify(msg, true);
    } finally {
      setBusy(false);
    }
  };

  const submitBind = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!bindCat) return;
    const errs: Record<string, string> = {};
    const list: FormFieldError[] = [];
    const outPath = bindPath.trim();
    const stgPath = bindMode === 'stage' ? stagePath.trim() : '';
    const wrkPath = bindMode === 'work' ? workPath.trim() : '';

    if (!outPath || !outPath.startsWith('/')) {
      errs['bind-out-path'] = 'Enter an absolute path to an existing, empty directory (starting with /).';
      list.push({ fieldId: 'bind-out-path', message: errs['bind-out-path'] });
    }
    if (bindMode === 'stage' && (!stgPath || !stgPath.startsWith('/'))) {
      errs['bind-stage-path'] = 'Enter an absolute path to an empty private (0700) staging directory on the destination drive.';
      list.push({ fieldId: 'bind-stage-path', message: errs['bind-stage-path'] });
    }
    if (bindMode === 'work' && (!wrkPath || !wrkPath.startsWith('/'))) {
      errs['bind-work-path'] = 'Enter an absolute path to an empty private (0700) work directory on the destination drive.';
      list.push({ fieldId: 'bind-work-path', message: errs['bind-work-path'] });
    }
    setBindErrors(errs);
    setBindErrorList(list);
    if (list.length > 0) {
      requestAnimationFrame(() => bindErrRef.current?.focus());
      return;
    }

    setBusy(true);
    try {
      await apiFetch(`/api/v1/categories/${encodeURIComponent(bindCat)}/bind`, {
        method: 'POST',
        body: JSON.stringify({ path: outPath, stage_path: stgPath, work_path: wrkPath }),
      });
      onNotify(`Bound completion root for "${bindCat}"`);
      setBindCat(null);
      setBindPath('');
      setStagePath('');
      setWorkPath('');
      onRefresh();
    } catch (err) {
      const msg = err instanceof Error ? err.message : 'Binding failed';
      setBindErrorList([{ fieldId: '', message: msg }]);
      requestAnimationFrame(() => bindErrRef.current?.focus());
      onNotify(msg, true);
    } finally {
      setBusy(false);
    }
  };

  const confirmDelete = async () => {
    if (!deleteCat) return;
    setBusy(true);
    try {
      await apiFetch(`/api/v1/categories/${encodeURIComponent(deleteCat)}`, {
        method: 'DELETE',
      });
      onNotify(`Deleted unbound category "${deleteCat}"`);
      setDeleteCat(null);
      onRefresh();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Failed to delete category', true);
    } finally {
      setBusy(false);
    }
  };

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 16 }}>
      <div className="page-header">
        <div>
          <h1 className="page-title">Categories &amp; Storage Roots</h1>
          <p className="page-desc">
            Create any category name you want. Each category controls where files unpack, which file types pass verification, and whether an importer watches completion or NZBduck moves releases straight into a library.
          </p>
        </div>
        <button
          type="button"
          className="btn btn-primary"
          onClick={() => openEditModal('', defaultPolicy(), true)}
        >
          <IconPlus size={15} /> New Category
        </button>
      </div>

      <div className="grid-2">
        {categories.map((c) => {
          const canDelete = c.name !== 'default' && !c.bound;
          const content = resolveContent(c.policy);
          const workLabel = c.work_path
            ? `Work (${mountShortName(c.work_path)})`
            : 'Work (Main)';
          const completeLabel = c.path
            ? `Complete (${mountShortName(c.path)})`
            : 'Complete (Unbound)';

          return (
            <article key={c.name} className="card" style={{ display: 'flex', flexDirection: 'column', gap: 12 }}>
              <div className="card-header" style={{ marginBottom: 0 }}>
                <div style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', minWidth: 0 }}>
                  <IconFolder size={17} />
                  <h2 className="card-title">{c.name}</h2>
                  {c.bound ? (
                    <span className={c.online ? 'badge badge-green' : 'badge badge-rose'}>
                      {c.online ? (
                        <><IconCheck size={12} /> Online</>
                      ) : (
                        <><IconAlert size={12} /> Offline</>
                      )}
                    </span>
                  ) : (
                    <span className="badge badge-muted">Unbound</span>
                  )}
                </div>

                <div className="btn-row">
                  {!c.bound && (
                    <button
                      type="button"
                      className="btn btn-sm btn-primary"
                      aria-label={`Bind completion root for ${c.name}`}
                      onClick={() => openBindModal(c.name)}
                    >
                      Bind Root
                    </button>
                  )}
                  <button
                    type="button"
                    className="btn btn-sm"
                    aria-label={`Edit rules for ${c.name}`}
                    onClick={() => openEditModal(c.name, { ...c.policy }, false, c.webhook)}
                  >
                    <IconSliders size={13} /> Edit Rules
                  </button>
                  {canDelete && (
                    <button
                      type="button"
                      className="btn btn-sm btn-danger"
                      aria-label={`Delete unbound category ${c.name}`}
                      onClick={() => setDeleteCat(c.name)}
                    >
                      <IconTrash size={13} /> Delete
                    </button>
                  )}
                </div>
              </div>

              {/* Visual Routing Flow Diagram */}
              <div className="routing-flow-box">
                <div className="routing-hops">
                  <span className={`routing-hop ${c.work_path ? 'work' : ''}`}>
                    {workLabel}
                  </span>
                  <IconArrowRight size={13} />
                  {c.stage_path && (
                    <>
                      <span className="routing-hop">Stage</span>
                      <IconArrowRight size={13} />
                    </>
                  )}
                  <span className={`routing-hop ${c.bound ? 'complete' : ''}`}>
                    {completeLabel}
                  </span>
                  <IconArrowRight size={13} />
                  <span className={`routing-hop ${c.policy.library ? 'library' : ''}`}>
                    {c.policy.library ? 'Library Handoff' : 'Importer Watch'}
                  </span>
                </div>

                {(c.path || c.stage_path || c.work_path) && (
                  <div className="routing-paths">
                    {c.work_path && (
                      <div className="routing-path-row">
                        <span className="routing-path-label">Work</span>
                        <span>{c.work_path}</span>
                      </div>
                    )}
                    {c.stage_path && (
                      <div className="routing-path-row">
                        <span className="routing-path-label">Staging</span>
                        <span>{c.stage_path}</span>
                      </div>
                    )}
                    {c.path && (
                      <div className="routing-path-row">
                        <span className="routing-path-label">Output</span>
                        <span>{c.path}</span>
                      </div>
                    )}
                  </div>
                )}
              </div>

              {c.error && (
                <div className="alert alert-error" role="alert">
                  <IconAlert />
                  <span>{c.error}</span>
                </div>
              )}

              {/* Policy Summary Chips */}
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6 }}>
                <span className="badge badge-muted">
                  Priority: {c.policy.priority > 0 ? 'High' : c.policy.priority < 0 ? 'Low' : 'Normal'}
                </span>
                {content === 'video' ? (
                  <span className="badge badge-sky">
                    <IconFilm size={12} /> Video only (rejects ISO/EXE)
                  </span>
                ) : content === 'audio' ? (
                  <span className="badge badge-sky">
                    <IconHeadphones size={12} /> Audio only (drops ISO/EXE)
                  </span>
                ) : (
                  <span className="badge badge-muted">Any files</span>
                )}
                {c.policy.detect_moves && (
                  <span className="badge badge-violet">Move claim detection</span>
                )}
                {c.policy.library && (
                  <span className="badge badge-sky badge-wrap">
                    Moves to library {c.policy.library}
                  </span>
                )}
                <span className="badge badge-muted tabular">
                  Warn &gt;= {c.policy.warn_days > 0 ? `${c.policy.warn_days}d` : c.policy.detect_moves ? '1h' : '7d'}
                </span>
                {c.policy.warn_bytes > 0 && (
                  <span className="badge badge-muted tabular">
                    Warn &gt;= {formatBytes(c.policy.warn_bytes)}
                  </span>
                )}
                <span className={c.policy.expire_days > 0 ? 'badge badge-amber tabular' : 'badge badge-muted'}>
                  {c.policy.expire_days > 0 ? `Auto-expire ${c.policy.expire_days}d` : 'Expiry off'}
                </span>
                {c.policy.password_hold_hours > 0 && (
                  <span className="badge badge-muted tabular">
                    Password hold {c.policy.password_hold_hours}h
                  </span>
                )}
              </div>
            </article>
          );
        })}
      </div>

      {/* Create / Edit Category Modal */}
      <Modal
        open={editCat !== null}
        title={editCat?.isNew ? 'Create Category' : `Edit Category "${editCat?.name || ''}"`}
        description="Choose allowed file types, finished-file handoff, and cleanup rules. Works identically for any category name."
        onClose={() => setEditCat(null)}
        maxWidth={640}
      >
        {editCat && (
          <form onSubmit={savePolicy} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
            <ErrorSummary errors={editErrorList} summaryRef={editErrRef} />

            {editCat.isNew && (
              <div className="field">
                <label htmlFor="cat-name-input">Category name *</label>
                <input
                  id="cat-name-input"
                  type="text"
                  required
                  placeholder="games, anime, audio, books..."
                  value={editCat.name}
                  aria-invalid={Boolean(editErrors['cat-name-input']) || undefined}
                  aria-describedby={editErrors['cat-name-input'] ? 'cat-name-err' : 'cat-name-help'}
                  onChange={(e) => setEditCat({ ...editCat, name: e.target.value })}
                />
                {editErrors['cat-name-input'] ? (
                  <p id="cat-name-err" className="field-error">{editErrors['cat-name-input']}</p>
                ) : (
                  <span id="cat-name-help" className="field-help">
                    Any name (1–64 letters, digits, hyphens, or underscores).
                  </span>
                )}
              </div>
            )}

            <div className="grid-2">
              <div className="field">
                <label htmlFor="cat-content">Content filter</label>
                <select
                  id="cat-content"
                  value={resolveContent(editCat.policy)}
                  onChange={(e) => setContentMode(e.target.value as ContentMode)}
                >
                  <option value="any">Any files (games, software, ebooks, mixed)</option>
                  <option value="video">Video only (TV / Movies — rejects ISO/EXE)</option>
                  <option value="audio">Audio only (Audiobooks / Music — drops ISO/EXE)</option>
                </select>
                <span className="field-help">
                  Controls which files survive verification and qualify for library handoff.
                </span>
              </div>

              <div className="field">
                <label htmlFor="cat-prio">Default priority</label>
                <select
                  id="cat-prio"
                  value={String(editCat.policy.priority)}
                  onChange={(e) =>
                    setEditCat({
                      ...editCat,
                      policy: { ...editCat.policy, priority: parseInt(e.target.value, 10) },
                    })
                  }
                >
                  <option value="-1">Low (-1)</option>
                  <option value="0">Normal (0)</option>
                  <option value="1">High (1)</option>
                </select>
              </div>

              <div className="field">
                <label htmlFor="cat-pp">Post-processing</label>
                <select
                  id="cat-pp"
                  value={String(editCat.policy.pp_mode ?? 3)}
                  aria-describedby="cat-pp-help"
                  onChange={(e) =>
                    setEditCat({
                      ...editCat,
                      policy: { ...editCat.policy, pp_mode: parseInt(e.target.value, 10) },
                    })
                  }
                >
                  {[3, 2, 1, 0].map((pp) => (
                    <option key={pp} value={pp}>
                      {PP_LABELS[pp]}
                    </option>
                  ))}
                </select>
                <span id="cat-pp-help" className="field-help">
                  Below full unpacking, the archives themselves are published. A job can override this.
                </span>
              </div>
            </div>

            <div className="field">
              <label htmlFor="cat-library">Library folder (optional direct handoff)</label>
              <input
                id="cat-library"
                type="text"
                className="mono"
                placeholder="/mnt/AUDIOBOOKS or /mnt/GAMES"
                value={editCat.policy.library}
                aria-invalid={Boolean(editErrors['cat-library']) || undefined}
                aria-describedby={editErrors['cat-library'] ? 'cat-library-err' : 'cat-library-help'}
                onChange={(e) =>
                  setEditCat({ ...editCat, policy: { ...editCat.policy, library: e.target.value.trim() } })
                }
              />
              {editErrors['cat-library'] ? (
                <p id="cat-library-err" className="field-error">{editErrors['cat-library']}</p>
              ) : (
                <span id="cat-library-help" className="field-help">
                  Leave blank if an importer watches the completion folder (Plex2Jellyfin, Sonarr, Radarr, Wizarrd). Or enter an existing folder on the same filesystem to atomically move each finished release folder there under the job name (never overwrites existing folders).
                </span>
              )}
            </div>

            <div className="field">
              <label htmlFor="cat-hook">Post-publish webhook (optional)</label>
              <input
                id="cat-hook"
                type="url"
                className="mono"
                autoComplete="off"
                placeholder={hook.saved ? `Saved: ${hook.saved} (leave blank to keep)` : 'https://jellyfin.local/refresh'}
                value={hook.url}
                disabled={hook.remove}
                aria-invalid={Boolean(editErrors['cat-hook']) || undefined}
                aria-describedby={editErrors['cat-hook'] ? 'cat-hook-err' : 'cat-hook-help'}
                onChange={(e) => setHook({ ...hook, url: e.target.value })}
              />
              {editErrors['cat-hook'] ? (
                <p id="cat-hook-err" className="field-error">{editErrors['cat-hook']}</p>
              ) : (
                <span id="cat-hook-help" className="field-help">
                  After each job publishes, NZBduck POSTs JSON (job, title, category, output folder, files) here. With a secret,
                  the X-NZBduck-Signature header carries sha256=HMAC of the body. No scripts run on this machine.
                </span>
              )}
            </div>
            <div className="grid-2">
              <div className="field">
                <label htmlFor="cat-hook-secret">Webhook signing secret</label>
                <input
                  id="cat-hook-secret"
                  type="password"
                  autoComplete="off"
                  placeholder={hook.hasSecret ? 'Saved (leave blank to keep)' : 'Optional'}
                  value={hook.secret}
                  disabled={hook.remove}
                  onChange={(e) => setHook({ ...hook, secret: e.target.value })}
                />
              </div>
              {hook.saved && (
                <label className="checkbox-row" style={{ alignSelf: 'end' }}>
                  <input type="checkbox" checked={hook.remove} onChange={(e) => setHook({ ...hook, remove: e.target.checked })} />
                  <span>Remove the webhook</span>
                </label>
              )}
            </div>

            <fieldset className="field-group">
              <legend>Handoff &amp; Cleanup Rules</legend>
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={editCat.policy.detect_moves}
                  onChange={(e) =>
                    setEditCat({ ...editCat, policy: { ...editCat.policy, detect_moves: e.target.checked } })
                  }
                />
                <span>Detect move-based importer handoff (cleans leftover sidecars after all primary files move)</span>
              </label>
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={editCat.policy.keep_extras}
                  onChange={(e) =>
                    setEditCat({ ...editCat, policy: { ...editCat.policy, keep_extras: e.target.checked } })
                  }
                />
                <span>Keep extra files (.nfo, .sfv, images, .txt)</span>
              </label>
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={editCat.policy.keep_archives}
                  onChange={(e) =>
                    setEditCat({ ...editCat, policy: { ...editCat.policy, keep_archives: e.target.checked } })
                  }
                />
                <span>Keep archives after extraction</span>
              </label>
              <label className="checkbox-row">
                <input
                  type="checkbox"
                  checked={editCat.policy.keep_parity}
                  onChange={(e) =>
                    setEditCat({ ...editCat, policy: { ...editCat.policy, keep_parity: e.target.checked } })
                  }
                />
                <span>Keep PAR2 recovery files</span>
              </label>
            </fieldset>

            <div className="grid-2">
              <div className="field">
                <label htmlFor="cat-warndays">Unclaimed warn age (days, 0 = auto)</label>
                <input
                  id="cat-warndays"
                  type="number"
                  min={0}
                  max={36500}
                  value={editCat.policy.warn_days}
                  aria-invalid={Boolean(editErrors['cat-warndays']) || undefined}
                  aria-describedby={editErrors['cat-warndays'] ? 'cat-warndays-err' : 'cat-warndays-help'}
                  onChange={(e) =>
                    setEditCat({
                      ...editCat,
                      policy: { ...editCat.policy, warn_days: parseInt(e.target.value, 10) || 0 },
                    })
                  }
                />
                {editErrors['cat-warndays'] ? (
                  <p id="cat-warndays-err" className="field-error">{editErrors['cat-warndays']}</p>
                ) : (
                  <span id="cat-warndays-help" className="field-help">0 uses 1h with move detection, else 7d.</span>
                )}
              </div>
              <div className="field">
                <label htmlFor="cat-warnbytes">Unclaimed warn size (MiB, 0 = off)</label>
                <input
                  id="cat-warnbytes"
                  type="number"
                  min={0}
                  value={Math.round(editCat.policy.warn_bytes / (1024 * 1024))}
                  onChange={(e) =>
                    setEditCat({
                      ...editCat,
                      policy: {
                        ...editCat.policy,
                        warn_bytes: Math.max(0, parseInt(e.target.value, 10) || 0) * 1024 * 1024,
                      },
                    })
                  }
                />
              </div>
              <div className="field">
                <label htmlFor="cat-expire">Unclaimed auto-expiry (days, 0 = OFF)</label>
                <input
                  id="cat-expire"
                  type="number"
                  min={0}
                  max={36500}
                  value={editCat.policy.expire_days}
                  aria-invalid={Boolean(editErrors['cat-expire']) || undefined}
                  aria-describedby={editErrors['cat-expire'] ? 'cat-expire-err' : undefined}
                  onChange={(e) =>
                    setEditCat({
                      ...editCat,
                      policy: { ...editCat.policy, expire_days: parseInt(e.target.value, 10) || 0 },
                    })
                  }
                />
                {editErrors['cat-expire'] && (
                  <p id="cat-expire-err" className="field-error">{editErrors['cat-expire']}</p>
                )}
              </div>
              <div className="field">
                <label htmlFor="cat-pwhold">Encrypted archive hold (hours, 0 = fail)</label>
                <input
                  id="cat-pwhold"
                  type="number"
                  min={0}
                  max={720}
                  value={editCat.policy.password_hold_hours}
                  aria-invalid={Boolean(editErrors['cat-pwhold']) || undefined}
                  aria-describedby={editErrors['cat-pwhold'] ? 'cat-pwhold-err' : undefined}
                  onChange={(e) =>
                    setEditCat({
                      ...editCat,
                      policy: { ...editCat.policy, password_hold_hours: parseInt(e.target.value, 10) || 0 },
                    })
                  }
                />
                {editErrors['cat-pwhold'] && (
                  <p id="cat-pwhold-err" className="field-error">{editErrors['cat-pwhold']}</p>
                )}
              </div>
            </div>

            {editCat.policy.expire_days > 0 ? (
              <div className="alert alert-warn" role="status">
                <IconAlert />
                <span>
                  <strong>Auto-expiry enabled:</strong> Unclaimed completed files older than{' '}
                  <strong>{editCat.policy.expire_days} day(s)</strong> will be permanently deleted by NZBduck.
                </span>
              </div>
            ) : (
              <div className="alert alert-info" role="status">
                <IconCheck />
                <span>
                  <strong>Expiry is OFF:</strong> Unclaimed completed files are retained indefinitely until claimed by an importer or manually deleted.
                </span>
              </div>
            )}

            <div className="btn-row modal-footer-actions">
              <button type="button" className="btn" disabled={busy} onClick={() => setEditCat(null)}>
                Cancel
              </button>
              <button type="submit" className="btn btn-primary" disabled={busy}>
                {busy ? 'Saving...' : 'Save Policy'}
              </button>
            </div>
          </form>
        )}
      </Modal>

      {/* Bind Storage Root Modal — Visual 3-Choice Selectable Cards */}
      <Modal
        open={bindCat !== null}
        title={`Bind Storage Root for "${bindCat || ''}"`}
        description="Choose where this category downloads and publishes finished files. Directories must already exist and be empty."
        onClose={() => setBindCat(null)}
        maxWidth={600}
      >
        <form onSubmit={submitBind} noValidate style={{ display: 'flex', flexDirection: 'column', gap: 14 }}>
          <ErrorSummary errors={bindErrorList} summaryRef={bindErrRef} />

          <fieldset style={{ border: 0, padding: 0, margin: 0 }}>
            <legend className="section-kicker" style={{ marginBottom: 8 }}>Storage mode</legend>
            <div className="choice-grid">
              <label className={`choice-card ${bindMode === 'same' ? 'selected' : ''}`}>
                <input
                  type="radio"
                  name="bind-storage-mode"
                  checked={bindMode === 'same'}
                  onChange={() => setBindMode('same')}
                />
                <div className="choice-card-body">
                  <div className="choice-card-title">
                    <IconDisk size={15} />
                    <span>Same drive as main download folder</span>
                  </div>
                  <div className="field-help">
                    Instant atomic rename with zero extra copy. Best for TV, movies, and fast shared volumes.
                  </div>
                  <div className="choice-flow">
                    <span>Main Work</span>
                    <IconArrowRight size={11} />
                    <span>Atomic Rename</span>
                    <IconArrowRight size={11} />
                    <span>Complete</span>
                  </div>
                </div>
              </label>

              <label className={`choice-card ${bindMode === 'stage' ? 'selected' : ''}`}>
                <input
                  type="radio"
                  name="bind-storage-mode"
                  checked={bindMode === 'stage'}
                  onChange={() => setBindMode('stage')}
                />
                <div className="choice-card-body">
                  <div className="choice-card-title">
                    <IconLayers size={15} />
                    <span>Different drive — download on main drive, copy over</span>
                  </div>
                  <div className="field-help">
                    Fast NVMe downloads for smaller categories (e.g. audiobooks, music), safely staged before publish.
                  </div>
                  <div className="choice-flow">
                    <span>Main Work</span>
                    <IconArrowRight size={11} />
                    <span>Copy to Stage</span>
                    <IconArrowRight size={11} />
                    <span>Complete</span>
                  </div>
                </div>
              </label>

              <label className={`choice-card ${bindMode === 'work' ? 'selected' : ''}`}>
                <input
                  type="radio"
                  name="bind-storage-mode"
                  checked={bindMode === 'work'}
                  onChange={() => setBindMode('work')}
                />
                <div className="choice-card-body">
                  <div className="choice-card-title">
                    <IconFolder size={15} />
                    <span>Different drive — download &amp; unpack directly here</span>
                  </div>
                  <div className="field-help">
                    Ideal for huge releases (games, software, 4K remuxes) that exceed your main drive capacity.
                  </div>
                  <div className="choice-flow">
                    <span>Local Work</span>
                    <IconArrowRight size={11} />
                    <span>Repair &amp; Unpack</span>
                    <IconArrowRight size={11} />
                    <span>Complete</span>
                  </div>
                </div>
              </label>
            </div>
          </fieldset>

          <div className="field">
            <label htmlFor="bind-out-path">Completion directory (empty, owned by service user) *</label>
            <input
              id="bind-out-path"
              type="text"
              required
              className="mono"
              placeholder="/srv/nzbduck/complete/tv"
              value={bindPath}
              aria-invalid={Boolean(bindErrors['bind-out-path']) || undefined}
              aria-describedby={bindErrors['bind-out-path'] ? 'bind-out-err' : undefined}
              onChange={(e) => setBindPath(e.target.value)}
            />
            {bindErrors['bind-out-path'] && (
              <p id="bind-out-err" className="field-error">{bindErrors['bind-out-path']}</p>
            )}
          </div>

          {bindMode === 'stage' && (
            <div className="field">
              <label htmlFor="bind-stage-path">Private staging directory on this drive (empty, mode 0700) *</label>
              <input
                id="bind-stage-path"
                type="text"
                required
                className="mono"
                placeholder="/srv/media/nzbduck-stage/audio"
                value={stagePath}
                aria-invalid={Boolean(bindErrors['bind-stage-path']) || undefined}
                aria-describedby={bindErrors['bind-stage-path'] ? 'bind-stage-err' : 'bind-stage-help'}
                onChange={(e) => setStagePath(e.target.value)}
              />
              {bindErrors['bind-stage-path'] ? (
                <p id="bind-stage-err" className="field-error">{bindErrors['bind-stage-path']}</p>
              ) : (
                <span id="bind-stage-help" className="field-help">
                  Must share a filesystem with the completion directory and sit outside any importer watch path.
                </span>
              )}
            </div>
          )}

          {bindMode === 'work' && (
            <div className="field">
              <label htmlFor="bind-work-path">Private work directory on this drive (empty, mode 0700) *</label>
              <input
                id="bind-work-path"
                type="text"
                required
                className="mono"
                placeholder="/srv/games/nzbduck-work/software"
                value={workPath}
                aria-invalid={Boolean(bindErrors['bind-work-path']) || undefined}
                aria-describedby={bindErrors['bind-work-path'] ? 'bind-work-err' : 'bind-work-help'}
                onChange={(e) => setWorkPath(e.target.value)}
              />
              {bindErrors['bind-work-path'] ? (
                <p id="bind-work-err" className="field-error">{bindErrors['bind-work-path']}</p>
              ) : (
                <span id="bind-work-help" className="field-help">
                  Downloads, repairs, and unpacks stay on this drive and rename atomically into completion.
                </span>
              )}
            </div>
          )}

          <div className="btn-row modal-footer-actions">
            <button type="button" className="btn" disabled={busy} onClick={() => setBindCat(null)}>
              Cancel
            </button>
            <button type="submit" className="btn btn-primary" disabled={busy}>
              {busy ? 'Binding...' : 'Bind Directory'}
            </button>
          </div>
        </form>
      </Modal>

      <ConfirmDialog
        open={deleteCat !== null}
        title="Delete Unbound Category?"
        description={
          deleteCat
            ? `Delete policy for unbound category "${deleteCat}"? No filesystem directories will be modified.`
            : ''
        }
        confirmLabel="Delete Category"
        danger
        busy={busy}
        onCancel={() => setDeleteCat(null)}
        onConfirm={confirmDelete}
      />
    </div>
  );
};
