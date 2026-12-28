import { afterEach, describe, expect, it, vi } from 'vitest';
import { loadCrontab, saveCrontab } from './cron.js';

const respond = (body, status = 200) => vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify(body), { status })));

afterEach(() => vi.unstubAllGlobals());

describe('saveCrontab', () => {
  it('writes to the machine that is shown, and to the server only without one', async () => {
    respond({ ok: true });
    await saveCrontab('attic pc', '# none');
    await saveCrontab('', '# none');
    expect(fetch.mock.calls.map(([url, init]) => [init.method, url, init.body])).toEqual([
      ['PUT', '/api/client/attic%20pc/cron', '{"crontab":"# none"}'],
      ['PUT', '/api/cron', '{"crontab":"# none"}'],
    ]);
  });

  it('fails when the machine could not write it', async () => {
    respond({ ok: false, error: 'crontab: not allowed' });
    await expect(saveCrontab('attic-pc', 'x')).rejects.toThrow('not allowed');
    respond({ error: 'validation_failed', details: [{ line: 1, error: 'bad' }] }, 400);
    await expect(saveCrontab('attic-pc', 'x')).rejects.toMatchObject({ details: [{ line: 1, error: 'bad' }] });
  });
});

describe('loadCrontab', () => {
  it('tells a machine without jobs from one that could not be read', async () => {
    respond({ crontab: '5 3 * * * /bin/prune\n' });
    expect(await loadCrontab('attic-pc')).toBe('5 3 * * * /bin/prune\n');
    expect(fetch).toHaveBeenCalledWith('/api/client/attic-pc/cron');
    for (const none of ['no crontab for sam\n', 'crontab: no crontab for sam']) {
      respond({ crontab: '', error: none });
      expect(await loadCrontab('attic-pc')).toBe('');
    }
    respond({ crontab: '', error: 'crontab: command not found' });
    await expect(loadCrontab('attic-pc')).rejects.toThrow('not found');
    respond({}, 504);
    await expect(loadCrontab('attic-pc')).rejects.toThrow('504');
  });
});
