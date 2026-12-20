import type { JobView } from './types';

const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB', 'PiB'];

export function humanBytes(n: number): string {
  if (!Number.isFinite(n) || n <= 0) {
    return '0.0B';
  }
  let val = n;
  let idx = 0;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx += 1;
  }
  return `${val.toFixed(1)}${units[idx]}`;
}

export function humanDuration(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) {
    return '—';
  }
  const s = Math.floor(seconds);
  const h = Math.floor(s / 3600);
  const m = Math.floor((s % 3600) / 60);
  const sec = s % 60;
  if (h > 0) {
    return `${h}h${String(m).padStart(2, '0')}m`;
  }
  if (m > 0) {
    return `${m}m${String(sec).padStart(2, '0')}s`;
  }
  return `${sec}s`;
}

function urlLastSegment(url: string): string {
  try {
    const segments = new URL(url).pathname.split('/').filter(Boolean);
    let last = segments[segments.length - 1] ?? '';
    try {
      last = decodeURIComponent(last);
    } catch {
      // keep the raw segment
    }
    // Only a file-like segment; MEGA ids or "/download" say nothing.
    return last.includes('.') ? last : '';
  } catch {
    return '';
  }
}

export function fileName(job: JobView): string {
  const name = job.filename || job.name || urlLastSegment(job.url) || shortURL(job.url);
  if (!name) {
    return '—';
  }
  return name;
}

export function folderPath(job: JobView): string {
  const outDir = job.out_dir || '';
  if (!outDir || outDir === '/') {
    return outDir || '';
  }
  if (outDir.endsWith('/')) {
    return outDir;
  }
  return `${outDir}/`;
}

export function formatProgress(job: JobView): string {
  const total = job.size_bytes ?? 0;
  let done = job.bytes_done ?? 0;
  if (done === 0 && (job.status === 'completed' || job.status === 'decrypting' || job.status === 'decrypt_failed') && total > 0) {
    done = total;
  }
  if (total <= 0) {
    return humanBytes(done);
  }
  const pct = Math.min(100, (done / total) * 100);
  if (pct >= 100) {
    return humanBytes(total);
  }
  return `${humanBytes(done)} / ${humanBytes(total)} (${pct.toFixed(1)}%)`;
}

export function formatSpeed(job: JobView): string {
  if (job.status !== 'downloading' || !job.download_speed || job.download_speed <= 0) {
    return '—';
  }
  return `${humanBytes(job.download_speed)}/s`;
}

export function formatETA(job: JobView): string {
  if (job.status !== 'downloading' || !job.eta_seconds || job.eta_seconds <= 0) {
    return '—';
  }
  return humanDuration(job.eta_seconds);
}

export function retryIn(nextRetryAt: string | undefined): string {
  if (!nextRetryAt) return '';
  const seconds = Math.floor((new Date(nextRetryAt).getTime() - Date.now()) / 1000);
  if (seconds <= 0) return ' · retrying soon';
  return ` · retry in ${humanDuration(seconds)}`;
}

export function formatDateTime(value: string | undefined | null): string {
  if (!value) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  return date.toLocaleString('cs-CZ', {
    year: 'numeric',
    month: 'numeric',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false
  });
}

export function formatDateTimeShort(value: string | undefined | null): string {
  if (!value) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  return date.toLocaleString('cs-CZ', {
    year: 'numeric',
    month: 'numeric',
    day: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false
  });
}

/** "Wed 24. 9. 18:40" for an episode air time. */
export function formatAirTime(value: string | undefined | null): string {
  if (!value) return '—';
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  const weekday = date.toLocaleDateString('en-GB', { weekday: 'short' });
  const time = date.toLocaleTimeString('cs-CZ', { hour: '2-digit', minute: '2-digit', hour12: false });
  return `${weekday} ${date.getDate()}. ${date.getMonth() + 1}. ${time}`;
}

export function localTimeZone(): string {
  return Intl.DateTimeFormat().resolvedOptions().timeZone || 'local';
}

const MINUTE_MS = 60000;
const HOUR_MS = 3600000;
const DAY_MS = 86400000;

/** "in 2 d" / "15 min ago", bucketed to minutes, hours or days. */
export function relativeTime(value: string | undefined | null): string {
  if (!value) return '—';
  const target = new Date(value);
  if (Number.isNaN(target.getTime())) return String(value);
  const diffMs = target.getTime() - Date.now();
  const absMs = Math.abs(diffMs);
  if (absMs < 30000) return 'just now';
  let amount: number;
  let unit: string;
  if (absMs < HOUR_MS) {
    amount = Math.round(absMs / MINUTE_MS);
    unit = 'min';
  } else if (absMs < DAY_MS) {
    amount = Math.round(absMs / HOUR_MS);
    unit = 'h';
  } else {
    amount = Math.round(absMs / DAY_MS);
    unit = 'd';
  }
  const label = `${amount} ${unit}`;
  return diffMs >= 0 ? `in ${label}` : `${label} ago`;
}

export function shortURL(url: string): string {
  if (!url) return '';
  if (url.length <= 64) return url;
  return `${url.slice(0, 61)}…`;
}
