import { json } from '@sveltejs/kit';
import { forwardOrError } from '#lib/server/dlq.js';

const allowed = new Set(['remove', 'retry-decrypt']);

export async function POST(
  { params, fetch, request }: { params: { groupId: string; action: string }; fetch: typeof globalThis.fetch; request: Request }
) {
  if (!allowed.has(params.action)) {
    return json({ error: 'unsupported_action' }, { status: 400 });
  }
  const body = (await request.text()).trim() || '{}';
  return forwardOrError(fetch, `/jobs/groups/${encodeURIComponent(params.groupId)}/${params.action}`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body
  });
}
