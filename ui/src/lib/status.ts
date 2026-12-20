import { detectSite } from './job-utils';
import type { JobView } from './types';

type SiteURL = Pick<JobView, 'site' | 'url'>;
type StatusSiteURL = Pick<JobView, 'status' | 'site' | 'url'>;

// Hosts that ignore Range: pause = stop, resume = requeue.
export function isRestartOnlyJob(job: SiteURL): boolean {
  const restartOnly = ['webshare', 'fastshare'];
  const site = (job.site || '').trim().toLowerCase();
  return restartOnly.includes(site) || restartOnly.includes(detectSite(job.url || ''));
}

const waitingReasons: Record<string, string> = {
  slot_busy: 'waiting for host slot',
  too_many_downloads: 'account limit',
  free_tier_closed: 'peak hours',
};

// A queued job deferred by its host (not a failure): short reason shown under
// the status instead of an error row.
export function waitingReason(job: Pick<JobView, 'status' | 'error_code'>): string {
  if (job.status !== 'queued' && job.status !== 'resolving') {
    return '';
  }
  return waitingReasons[job.error_code || ''] || '';
}

export function displayStatus(job: StatusSiteURL): string {
  if (job.status === 'paused' && isRestartOnlyJob(job)) {
    return 'stopped';
  }
  return job.status.replace(/_/g, ' ');
}

export function displayStatusFilter(status: string): string {
  if (!status) return 'all statuses';
  if (status === 'paused') return 'paused/stopped';
  return status.replace(/_/g, ' ');
}
