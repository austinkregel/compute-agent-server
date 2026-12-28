/** Scheduled jobs: the crontab of a machine, or without a client of the server itself. Admin only. */

export const cronUrl = (client) => (client ? `/api/client/${encodeURIComponent(client)}/cron` : '/api/cron');

/** What crontab says when there is none yet. Any other error means that it could not be read. */
const NONE_YET = /\bno crontab for /;

async function answer(res) {
  const body = await res.json().catch(() => ({}));
  if (!res.ok && !body.error) body.error = `request failed (${res.status})`;
  return body;
}

/** Resolves to the crontab's text. Rejects when it could not be read: empty would look like no jobs. */
export async function loadCrontab(client) {
  const body = await answer(await fetch(cronUrl(client)));
  if (body.error && !NONE_YET.test(body.error)) throw new Error(body.error);
  return body.crontab || '';
}

/** Rejects when it wasn't saved. The error's details are the lines that aren't valid. */
export async function saveCrontab(client, crontab) {
  const res = await fetch(cronUrl(client), {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ crontab }),
  });
  const body = await answer(res);
  // A machine's own failure comes as 200 with ok: false.
  if (body.error || body.ok === false) {
    throw Object.assign(new Error(body.error || 'the machine did not say why'), { details: body.details || [] });
  }
}
