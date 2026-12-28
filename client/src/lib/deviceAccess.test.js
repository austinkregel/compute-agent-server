import { describe, it, expect } from 'vitest';
import { blockedPage, deviceRestriction } from './deviceAccess.js';

describe('deviceRestriction', () => {
  it('holds nothing back from a machine on the shared secret or with full access', () => {
    expect(deviceRestriction({ clientId: 'a' })).toBeNull();
    expect(deviceRestriction(undefined)).toBeNull();
    expect(deviceRestriction({ deviceState: 'approved', deviceScope: 'full' })).toBeNull();
  });

  it('names why otherwise', () => {
    expect(deviceRestriction({ deviceState: 'pending', deviceScope: 'full' }).label).toBe('Waiting for approval');
    expect(deviceRestriction({ deviceState: 'revoked', deviceScope: 'full' }).label).toBe('Revoked');
    expect(deviceRestriction({ deviceState: 'approved', deviceScope: 'reporting' }).label).toBe('Metrics only');
    expect(deviceRestriction({ deviceState: 'approved' }).label).toBe('Unknown access');
  });

  it('replaces only the pages that are nothing but commands', () => {
    const entry = { deviceState: 'pending' };
    for (const page of ['actions', 'kiosk', 'logs']) expect(blockedPage(`/client/a/${page}`, entry)).not.toBeNull();
    for (const path of ['/client/a', '/client/a/docker', '/client/a/sms', '/admin/devices']) expect(blockedPage(path, entry)).toBeNull();
  });
});
