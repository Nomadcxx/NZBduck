import { formatBytes, formatTimestamp, JobFile, QueueItem, QueueResponse } from './api';

/**
 * explainJob says in plain words what a queued job is doing now and why.
 * `ahead` counts jobs that download before it; `files`, when known, lets a
 * download report files instead of bytes.
 */
export function explainJob(
  item: QueueItem,
  queue: QueueResponse | null,
  lowSpace: boolean,
  opts: { ahead?: number; files?: JobFile[] } = {},
): string {
  const downloadStep = ['waiting', 'checking', 'downloading'].includes(item.state);
  if (downloadStep && queue?.paused) {
    return queue.pause_until
      ? `The whole queue is paused until ${formatTimestamp(queue.pause_until)}.`
      : 'The whole queue is paused. Resume it to continue.';
  }
  // A job too big for the space above the floor says how much it needs.
  if (item.state === 'waiting' && item.reason?.startsWith('waiting for disk space: ')) {
    return `Waiting for disk space: ${item.reason.slice('waiting for disk space: '.length)}.`;
  }
  if (downloadStep && lowSpace) {
    return 'Waiting for disk space: nothing queued fits above the download disk\'s safety floor right now.';
  }
  if (item.state === 'verifying' && queue?.paused_pp) {
    return 'Downloaded. Post-processing is paused, so it waits before checking and unpacking.';
  }
  if (item.state === 'verifying' && queue?.post_job && queue.post_job !== item.id) {
    return `Downloaded. Waiting for job #${queue.post_job} to finish post-processing first.`;
  }
  switch (item.state) {
    case 'waiting':
      if (opts.ahead) {
        return `Waiting for its turn: ${opts.ahead} ${opts.ahead === 1 ? 'job downloads' : 'jobs download'} first.`;
      }
      return 'Waiting for its turn in the queue.';
    case 'checking':
      return 'Getting ready: checking disk space and connecting to your servers.';
    case 'downloading': {
      const files = opts.files;
      if (files && files.length > 0) {
        const finished = files.filter((f) => f.status === 'finished').length;
        return `Downloading: ${finished} of ${files.length} files finished.`;
      }
      return `Downloading: ${formatBytes(Math.max(0, item.remaining_bytes))} still to fetch.`;
    }
    case 'held':
      if (item.password_until) return 'Waiting for the archive password.';
      if (item.reason?.includes('repeat-failure cap')) {
        return 'Held because releases of this title failed too often recently. Force Once tries it now.';
      }
      if (item.hold_until) return `On hold until ${formatTimestamp(item.hold_until)}, then it retries by itself.`;
      if (item.reason?.includes('retries exhausted')) return 'Gave up retrying. Resume it to try again.';
      return 'Paused until you resume it.';
    case 'verifying':
      return 'Checking the downloaded files against their PAR2 recovery data.';
    case 'repairing':
      return 'Rebuilding damaged or missing pieces from the PAR2 recovery data.';
    case 'extracting':
      return 'Unpacking the archives.';
    case 'publishing':
      return 'Moving the finished files into the category folder.';
    case 'discarding':
      return 'Removing its files after a discard or failure.';
    default:
      return item.sab_status;
  }
}
