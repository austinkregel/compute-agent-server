/**
 * Machines that identify themselves with their own key: the admin API under
 * /api/devices, and the decisions the Devices page makes about it.
 */

const PATH = '/api/devices';

export const SCOPES = [
  { value: 'reporting', label: 'Metrics only' },
  { value: 'full', label: 'Full access' },
];

export const scopeLabel = (scope) => SCOPES.find((s) => s.value === scope)?.label || `Unknown scope "${scope}"`;

/** A refused or failed request. `code` is the server's reason, `status` 0 if it was never reached. */
export class DeviceApiError extends Error {
  constructor(code, status) {
    super(code || `request failed (${status})`);
    this.code = code;
    this.status = status;
  }
}

async function request(method, url, body) {
  let res;
  try {
    res = await fetch(url, {
      method,
      credentials: 'include',
      headers: body ? { 'Content-Type': 'application/json', Accept: 'application/json' } : { Accept: 'application/json' },
      body: body && JSON.stringify(body),
    });
  } catch {
    throw new DeviceApiError('unreachable', 0);
  }
  if (!res.ok) {
    const answer = await res.json().catch(() => null);
    throw new DeviceApiError(answer?.error || '', res.status);
  }
  if (res.status === 204) return null;
  try {
    return await res.json();
  } catch {
    throw new DeviceApiError('bad_response', res.status);
  }
}

const deviceUrl = (clientId) => `${PATH}/${encodeURIComponent(clientId)}`;

export const listDevices = () => request('GET', PATH);
export const createCode = (scope) => request('POST', `${PATH}/codes`, { scope });
export const approveDevice = (clientId, scope, fingerprint) =>
  request('POST', `${deviceUrl(clientId)}/approve`, { scope, fingerprint });
export const revokeDevice = (clientId) => request('POST', `${deviceUrl(clientId)}/revoke`);
export const removeDevice = (clientId) => request('DELETE', deviceUrl(clientId));
export const setSharedSecret = (accepted) => request('PUT', `${PATH}/shared-secret`, { accepted });

const REASONS = {
  unreachable: 'The server could not be reached. Check the connection and try again.',
  bad_response: 'The server answered with something this page cannot read.',
  too_many_codes: 'You already have 5 codes that are still open. Use one, or wait for one to expire (10 minutes), then try again.',
  key_changed: 'This machine has registered a different key than the one shown, so nothing was approved. Compare the check number again.',
  scope_too_wide: 'This machine may only have “Metrics only”: it was paired with a code that allows no more.',
};

/** The sentence to show a person for an error from the functions above. */
export function errorText(err) {
  if (!(err instanceof DeviceApiError)) return err?.message || String(err);
  if (REASONS[err.code]) return REASONS[err.code];
  if (err.status === 401) return 'Your sign-in has expired. Reload the page and sign in again.';
  if (err.status === 403) return 'Only an administrator can do this.';
  if (err.status === 404) return 'The server no longer knows this machine. It may have been removed already.';
  if (err.status === 429) return 'Too many requests. Wait a moment and try again.';
  const reason = err.code ? `: ${err.code.replaceAll('_', ' ')}` : '';
  return `The server refused the request (status ${err.status}${reason}).`;
}

export function sourceText({ source, owner }) {
  const by = owner ? ` by ${owner}` : '';
  switch (source) {
    case 'code': return `Paired with a code${by}`;
    case 'self': return `Sunday device signed in${by}`;
    case 'migrated': return 'Existing machine that now has its own key';
    default: return `Unknown origin "${source}"`;
  }
}

/** The scopes this machine may be given. */
export const allowedScopes = (device) => (device.maxScope === 'full' ? ['reporting', 'full'] : ['reporting']);

/** What the scope choice starts at. */
export function defaultScope(device) {
  const wanted = device.state === 'pending'
    ? (device.source === 'migrated' ? 'full' : 'reporting')
    : device.scope;
  return allowedScopes(device).includes(wanted) ? wanted : 'reporting';
}

const byName = (a, b) => a.clientId.localeCompare(b.clientId);

/** Pending ones apart, new machines before migrated ones; the rest by name. */
export function splitDevices(devices) {
  const pending = devices.filter((d) => d.state === 'pending');
  return {
    newMachines: pending.filter((d) => d.source !== 'migrated').sort((a, b) => b.createdAt - a.createdAt),
    migrated: pending.filter((d) => d.source === 'migrated').sort(byName),
    others: devices.filter((d) => d.state !== 'pending').sort(byName),
  };
}

/*
 * A selection is { clientId: fingerprint }: what was on screen when it was
 * ticked. Only pending migrated machines can be in it.
 */
export function toggleSelected(selection, device) {
  const next = { ...selection };
  if (next[device.clientId]) delete next[device.clientId];
  else next[device.clientId] = device.fingerprint;
  return next;
}

export const selectAll = (devices) => Object.fromEntries(devices.map((d) => [d.clientId, d.fingerprint]));

/** Drops what is no longer pending, or has another key than the one that was ticked. */
export function pruneSelection(selection, migrated) {
  return Object.fromEntries(
    migrated.filter((d) => selection[d.clientId] === d.fingerprint).map((d) => [d.clientId, d.fingerprint]),
  );
}

/** The ids whose fingerprint differs from the one in `seen`, which is updated. */
export function changedKeys(seen, devices) {
  const changed = [];
  for (const d of devices) {
    if (seen[d.clientId] && seen[d.clientId] !== d.fingerprint) changed.push(d.clientId);
    seen[d.clientId] = d.fingerprint;
  }
  return changed;
}

/**
 * Approves each { clientId, scope, fingerprint } with a request of its own, one
 * after the other. One failing doesn't stop the rest, and every failure is returned.
 */
export async function approveMany(items, approve = approveDevice) {
  const approved = [];
  const failed = [];
  for (const { clientId, scope, fingerprint } of items) {
    try {
      await approve(clientId, scope, fingerprint);
      approved.push(clientId);
    } catch (err) {
      failed.push({ clientId, message: errorText(err) });
    }
  }
  return { approved, failed };
}

/** Time left of a pairing code, as { expired, text: "m:ss" }. */
export function countdown(expiresAt, now) {
  const seconds = Math.max(0, Math.ceil((expiresAt - now) / 1000));
  return { expired: seconds === 0, text: `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}` };
}

export const pairCommand = (origin, code) => `compute-agent pair ${origin} ${code}`;

export function turnOffSecretQuestion(clients) {
  const off = 'Turn off the shared secret? The server will refuse it and close the connections that use it.';
  if (!clients.length) return `${off} No connected machine is using it now.`;
  const n = clients.length;
  return `${off}\n\nWARNING: ${n === 1 ? 'this machine still uses it and will be cut off' : `these ${n} machines still use it and will be cut off`}: ${clients.join(', ')}.`;
}
