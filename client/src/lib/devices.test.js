import { describe, it, expect, vi, afterEach } from 'vitest';
import {
  DeviceApiError, allowedScopes, approveDevice, approveMany, changedKeys, countdown, defaultScope, errorText,
  listDevices, pairCommand, pruneSelection, removeDevice, selectAll, sourceText, splitDevices, toggleSelected,
  turnOffSecretQuestion,
} from './devices.js';

const device = (clientId, more = {}) => ({
  clientId, state: 'pending', source: 'migrated', scope: 'full', maxScope: 'full', fingerprint: `fp-${clientId}`, createdAt: 1, ...more,
});
const answer = (status, body) => ({ ok: status < 300, status, json: async () => body });

afterEach(() => vi.unstubAllGlobals());

describe('requests', () => {
  it('sends the fingerprint that was shown, with the name escaped', async () => {
    const fetch = vi.fn(async () => answer(200, {}));
    vi.stubGlobal('fetch', fetch);
    await approveDevice('lab box/1', 'full', 'abc');
    const [url, options] = fetch.mock.calls[0];
    expect(url).toBe('/api/devices/lab%20box%2F1/approve');
    expect(JSON.parse(options.body)).toEqual({ scope: 'full', fingerprint: 'abc' });
  });

  it('takes a 204 with no body', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => ({ ok: true, status: 204 })));
    await expect(removeDevice('a')).resolves.toBeNull();
  });

  it('keeps the reason and status of a refusal', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => answer(409, { error: 'key_changed' })));
    await expect(listDevices()).rejects.toMatchObject({ code: 'key_changed', status: 409 });
  });

  it('reports an unreachable server and an unreadable answer', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('offline'); }));
    await expect(listDevices()).rejects.toMatchObject({ code: 'unreachable' });
    vi.stubGlobal('fetch', vi.fn(async () => ({ ok: true, status: 200, json: async () => { throw new SyntaxError(); } })));
    await expect(listDevices()).rejects.toMatchObject({ code: 'bad_response' });
  });
});

describe('errorText', () => {
  it('has a sentence for every error of the API', () => {
    for (const [code, status] of [['too_many_codes', 429], ['key_changed', 409], ['scope_too_wide', 400]]) {
      const text = errorText(new DeviceApiError(code, status));
      expect(text).not.toContain('_');
      expect(text).not.toContain('status');
    }
    expect(errorText(new DeviceApiError('forbidden', 403))).toMatch(/administrator/);
    expect(errorText(new DeviceApiError('', 401))).toMatch(/sign in/);
    expect(errorText(new DeviceApiError('not_found', 404))).toMatch(/no longer knows/);
  });

  it('still says what an unknown refusal was', () => {
    expect(errorText(new DeviceApiError('database_down', 500))).toBe('The server refused the request (status 500: database down).');
  });
});

describe('scope limits', () => {
  it('offers only what maxScope allows', () => {
    expect(allowedScopes(device('a'))).toEqual(['reporting', 'full']);
    expect(allowedScopes(device('a', { maxScope: 'reporting' }))).toEqual(['reporting']);
  });

  it('preselects full only for a migrated machine that may have it', () => {
    expect(defaultScope(device('a'))).toBe('full');
    expect(defaultScope(device('a', { maxScope: 'reporting' }))).toBe('reporting');
    expect(defaultScope(device('a', { source: 'code' }))).toBe('reporting');
    expect(defaultScope(device('a', { source: 'self' }))).toBe('reporting');
  });

  it('starts an approved or revoked machine at what it has', () => {
    expect(defaultScope(device('a', { state: 'approved', source: 'code' }))).toBe('full');
    expect(defaultScope(device('a', { state: 'revoked', scope: 'reporting' }))).toBe('reporting');
  });
});

it('says where a machine came from', () => {
  expect(sourceText({ source: 'code', owner: 'Sam' })).toBe('Paired with a code by Sam');
  expect(sourceText({ source: 'self', owner: 'Sam' })).toBe('Sunday device signed in by Sam');
  expect(sourceText({ source: 'code', owner: '' })).toBe('Paired with a code');
  expect(sourceText({ source: 'migrated', owner: '' })).toMatch(/Existing machine/);
});

it('splits the list, new machines newest first', () => {
  const groups = splitDevices([
    device('z'), device('b'),
    device('old', { source: 'code', createdAt: 1 }), device('new', { source: 'self', createdAt: 2 }),
    device('r', { state: 'revoked' }), device('c', { state: 'approved' }),
  ]);
  expect(groups.newMachines.map((d) => d.clientId)).toEqual(['new', 'old']);
  expect(groups.migrated.map((d) => d.clientId)).toEqual(['b', 'z']);
  expect(groups.others.map((d) => d.clientId)).toEqual(['c', 'r']);
});

describe('selection', () => {
  const list = [device('a'), device('b')];

  it('toggles and selects all', () => {
    const one = toggleSelected({}, list[0]);
    expect(one).toEqual({ a: 'fp-a' });
    expect(toggleSelected(one, list[0])).toEqual({});
    expect(selectAll(list)).toEqual({ a: 'fp-a', b: 'fp-b' });
  });

  it('drops what left the list or changed its key', () => {
    expect(pruneSelection(selectAll(list), [device('a', { fingerprint: 'other' })])).toEqual({});
    expect(pruneSelection(selectAll(list), [list[1]])).toEqual({ b: 'fp-b' });
  });

  it('notices a key that changed under the page', () => {
    const seen = {};
    expect(changedKeys(seen, list)).toEqual([]);
    expect(changedKeys(seen, [device('a', { fingerprint: 'other' }), list[1]])).toEqual(['a']);
  });
});

it('approves each with its own request and returns every failure', async () => {
  const approve = vi.fn(async (id) => {
    if (id === 'b') throw new DeviceApiError('key_changed', 409);
    if (id === 'c') throw new DeviceApiError('unreachable', 0);
  });
  const items = ['a', 'b', 'c', 'd'].map((id) => ({ clientId: id, scope: 'full', fingerprint: `fp-${id}` }));
  const result = await approveMany(items, approve);
  expect(approve.mock.calls).toEqual(items.map((i) => [i.clientId, i.scope, i.fingerprint]));
  expect(result.approved).toEqual(['a', 'd']);
  expect(result.failed.map((f) => f.clientId)).toEqual(['b', 'c']);
  expect(result.failed[0].message).toMatch(/different key/);
});

it('counts down to expiry', () => {
  expect(countdown(600_000, 0)).toEqual({ expired: false, text: '10:00' });
  expect(countdown(600_000, 535_500)).toEqual({ expired: false, text: '1:05' });
  expect(countdown(600_000, 600_000)).toEqual({ expired: true, text: '0:00' });
  expect(countdown(600_000, 700_000).expired).toBe(true);
});

it('writes the command and the warning by name', () => {
  expect(pairCommand('https://panel.example', 'ABCDE-FGHJK')).toBe('compute-agent pair https://panel.example ABCDE-FGHJK');
  expect(turnOffSecretQuestion(['alpha', 'beta'])).toMatch(/WARNING.*alpha, beta/);
  expect(turnOffSecretQuestion([])).not.toMatch(/WARNING/);
});
