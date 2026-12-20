import React, { useEffect, useState } from 'react';
import {
  apiFetch,
  formatBytes,
  formatTimestamp,
  JobFile,
  JobFilesResponse,
  PP_LABELS,
  QueueItem,
  QueueResponse,
  StageEntry,
} from '../api';
import { IconAlert, IconInfo } from '../icons';
import { Modal } from './Modal';

interface Props {
  item: QueueItem | null;
  queue: QueueResponse | null;
  lowSpace: boolean;
  onClose: () => void;
  onNotify: (msg: string, isError?: boolean) => void;
  onRefresh: () => void;
}

// explain says in plain words what the job is doing now and why.
function explain(item: QueueItem, queue: QueueResponse | null, lowSpace: boolean, files: JobFile[]): string {
  const finished = files.filter((f) => f.status === 'finished').length;
  const downloadStep = ['waiting', 'checking', 'downloading'].includes(item.state);
  if (downloadStep && queue?.paused) {
    return queue.pause_until
      ? `The whole queue is paused until ${formatTimestamp(queue.pause_until)}.`
      : 'The whole queue is paused. Resume it to continue.';
  }
  if (downloadStep && lowSpace) {
    return 'Waiting for disk space: the download folder is below its safety floor.';
  }
  if (item.state === 'verifying' && queue?.paused_pp) {
    return 'Downloaded. Post-processing is paused, so it waits before checking and unpacking.';
  }
  switch (item.state) {
    case 'waiting':
      return 'Waiting for its turn in the queue.';
    case 'checking':
      return 'Checking that the articles are still on your server before downloading.';
    case 'downloading':
      return `Downloading: ${finished} of ${files.length} files finished.`;
    case 'held':
      if (item.password_until) return 'Waiting for the archive password.';
      if (item.hold_until) return `On hold until ${formatTimestamp(item.hold_until)}, then it retries by itself.`;
      return 'Paused until you resume it.';
    case 'verifying':
      return 'Checking the downloaded files against their PAR2 recovery data.';
    case 'repairing':
      return 'Rebuilding damaged or missing pieces from the PAR2 recovery data.';
    case 'extracting':
      return 'Unpacking the archives.';
    case 'publishing':
      return 'Moving the finished files into the category folder.';
    default:
      return item.sab_status;
  }
}

export const QueueInspector: React.FC<Props> = ({ item, queue, lowSpace, onClose, onNotify, onRefresh }) => {
  const [data, setData] = useState<JobFilesResponse | null>(null);
  const [name, setName] = useState('');
  const [password, setPassword] = useState('');
  const [showTiming, setShowTiming] = useState(false);
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    if (!item) {
      setData(null);
      return;
    }
    setName(item.name);
    setPassword('');
    let stop = false;
    const load = async () => {
      try {
        const res = await apiFetch<JobFilesResponse>(`/api/v1/queue/${item.id}/files`);
        if (!stop) setData(res);
      } catch (err) {
        if (!stop) onNotify(err instanceof Error ? err.message : 'Failed to load job files', true);
      }
    };
    load();
    const timer = window.setInterval(load, 2000);
    return () => {
      stop = true;
      window.clearInterval(timer);
    };
  }, [item?.id]);

  const run = async (fn: () => Promise<unknown>, ok: string) => {
    setBusy(true);
    try {
      await fn();
      onNotify(ok);
      onRefresh();
    } catch (err) {
      onNotify(err instanceof Error ? err.message : 'Request failed', true);
    } finally {
      setBusy(false);
    }
  };

  if (!item) return null;
  const files = data?.files || [];
  const stages: StageEntry[] = (data?.stage_log || []).filter((s) => showTiming || s.stage !== 'Timing');
  const lastStep = [...(data?.stage_log || [])].reverse().find((s) => s.stage !== 'Timing');
  const ppLocked = !['waiting', 'checking', 'downloading', 'held', 'verifying'].includes(item.state);

  return (
    <Modal
      open
      variant="drawer"
      title={`Job #${item.id}: ${item.name}`}
      description={`Category ${item.category} · ${item.files} files · ${formatBytes(item.bytes)}`}
      onClose={onClose}
      maxWidth={680}
    >
      <div className="alert alert-info" role="status">
        <IconInfo />
        <div>
          <strong>{explain(item, queue, lowSpace, files)}</strong>
          {item.reason && <div style={{ marginTop: 4 }}>Why: {item.reason}</div>}
          {lastStep && (
            <div className="field-help" style={{ marginTop: 4 }}>
              Last step: <span className="mono">{lastStep.stage}</span>, {lastStep.message} ({formatTimestamp(lastStep.time)})
            </div>
          )}
        </div>
      </div>

      <form
        className="btn-row"
        style={{ alignItems: 'flex-end' }}
        onSubmit={(e) => {
          e.preventDefault();
          run(
            () => apiFetch(`/api/v1/queue/${item.id}/rename`, { method: 'POST', body: JSON.stringify({ name }) }),
            `Renamed job #${item.id}`,
          );
        }}
      >
        <div className="field" style={{ flex: 1, minWidth: 200 }}>
          <label htmlFor="insp-name">Job name (sets the output folder)</label>
          <input id="insp-name" type="text" value={name} onChange={(e) => setName(e.target.value)} />
        </div>
        <button type="submit" className="btn btn-sm" disabled={busy || !name.trim() || name === item.name}>
          Rename
        </button>
      </form>

      <div className="grid-2">
        <form
          className="field"
          onSubmit={(e) => {
            e.preventDefault();
            run(
              () =>
                apiFetch(`/api/v1/queue/${item.id}/password`, {
                  method: 'POST',
                  body: JSON.stringify({ password: password.trim() }),
                }),
              `Password supplied for job #${item.id}`,
            ).then(() => setPassword(''));
          }}
        >
          <label htmlFor="insp-pw">Archive password</label>
          <div className="btn-row">
            <input
              id="insp-pw"
              type="password"
              autoComplete="off"
              style={{ flex: 1, minWidth: 0 }}
              value={password}
              onChange={(e) => setPassword(e.target.value)}
            />
            <button type="submit" className="btn btn-sm" disabled={busy || !password.trim()}>
              Set
            </button>
          </div>
        </form>
        <div className="field">
          <label htmlFor="insp-pp">Post-processing</label>
          <select
            id="insp-pp"
            value={String(item.pp)}
            disabled={busy || ppLocked}
            aria-describedby={ppLocked ? 'insp-pp-help' : undefined}
            onChange={(e) =>
              run(
                () =>
                  apiFetch(`/api/v1/queue/${item.id}/pp`, {
                    method: 'POST',
                    body: JSON.stringify({ pp: parseInt(e.target.value, 10) }),
                  }),
                `Post-processing set to ${PP_LABELS[parseInt(e.target.value, 10)]}`,
              )
            }
          >
            {[3, 2, 1, 0].map((pp) => (
              <option key={pp} value={pp}>
                {PP_LABELS[pp]}
              </option>
            ))}
          </select>
          {ppLocked && (
            <span id="insp-pp-help" className="field-help">
              Post-processing has started, so this can no longer change.
            </span>
          )}
        </div>
      </div>

      <div>
        <div className="section-kicker" style={{ marginBottom: 8 }}>
          Files ({files.filter((f) => f.status === 'finished').length}/{files.length} finished)
        </div>
        <ul className="insp-files" aria-label="Files in this job">
          {files.map((f) => {
            const pct = f.bytes > 0 ? Math.round((f.done_bytes / f.bytes) * 100) : 0;
            return (
              <li key={f.index} className="insp-file">
                <div className="insp-file-top">
                  <span className="mono insp-file-name">{f.name}</span>
                  <span className="field-help tabular">
                    {f.parity && <span className="badge badge-muted">PAR2</span>} {formatBytes(f.bytes)} · {f.status}
                  </span>
                </div>
                <div
                  className="m3-progress"
                  role="progressbar"
                  aria-label={`${f.name} ${pct}%`}
                  aria-valuenow={pct}
                  aria-valuemin={0}
                  aria-valuemax={100}
                >
                  {pct > 0 && (
                    <div className={`m3-prog-fill ${f.status === 'finished' ? 'state-postproc' : 'state-downloading'}`} style={{ width: `${pct}%` }} />
                  )}
                  {pct < 100 && <div className="m3-prog-track" />}
                </div>
              </li>
            );
          })}
        </ul>
        {!data && <div className="field-help">Loading files…</div>}
      </div>

      <div>
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', marginBottom: 8, gap: 8 }}>
          <div className="section-kicker">Step log</div>
          <label className="checkbox-row">
            <input type="checkbox" checked={showTiming} onChange={(e) => setShowTiming(e.target.checked)} />
            <span>Show timing details</span>
          </label>
        </div>
        {stages.length === 0 ? (
          <div className="field-help">Nothing has happened yet for this attempt.</div>
        ) : (
          <ul style={{ margin: 0, paddingLeft: 18, display: 'flex', flexDirection: 'column', gap: 4 }}>
            {stages.map((st, idx) => (
              <li key={idx} className="field-help" style={{ color: 'var(--text-primary)', overflowWrap: 'anywhere' }}>
                {st.stage === 'Hold' || st.stage === 'Failed' ? <IconAlert size={12} /> : null}{' '}
                <strong className="mono">{st.stage}</strong>: {st.message}{' '}
                <span style={{ color: 'var(--text-muted)' }}>({formatTimestamp(st.time)})</span>
              </li>
            ))}
          </ul>
        )}
      </div>
    </Modal>
  );
};
