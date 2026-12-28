import { it, expect, vi, afterEach } from 'vitest';
import { __testInjectMessage } from './sharedWS.js';
import { devices, pendingCount, loadError, watchDevices, forgetDevices } from './devicesStore.js';

const listing = (...states) => ({
  ok: true, status: 200,
  json: async () => ({ devices: states.map((state, i) => ({ clientId: `m${i}`, state })), sharedSecret: null }),
});
const settle = () => new Promise((resolve) => setTimeout(resolve, 0));

afterEach(() => { forgetDevices(); vi.unstubAllGlobals(); });

it('loads, reloads on devices_changed, and stops once forgotten', async () => {
  const fetch = vi.fn(async () => listing('pending', 'approved'));
  vi.stubGlobal('fetch', fetch);
  watchDevices();
  await settle();
  expect(pendingCount.value).toBe(1);

  fetch.mockImplementation(async () => listing('pending', 'pending'));
  __testInjectMessage({ type: 'devices_changed' });
  await settle();
  expect(pendingCount.value).toBe(2);

  forgetDevices();
  fetch.mockClear();
  __testInjectMessage({ type: 'devices_changed' });
  expect(fetch).not.toHaveBeenCalled();
  expect(devices.value).toEqual([]);
});

it('ignores an older answer that arrives last, and says when loading fails', async () => {
  let first;
  const fetch = vi.fn()
    .mockImplementationOnce(() => new Promise((resolve) => { first = resolve; }))
    .mockImplementationOnce(async () => listing('approved'));
  vi.stubGlobal('fetch', fetch);
  watchDevices();
  __testInjectMessage({ type: 'devices_changed' });
  await settle();
  first(listing('pending'));
  await settle();
  expect(pendingCount.value).toBe(0);

  fetch.mockImplementation(async () => ({ ok: false, status: 403, json: async () => ({ error: 'forbidden' }) }));
  __testInjectMessage({ type: 'devices_changed' });
  await settle();
  expect(loadError.value).toMatch(/administrator/);
});
