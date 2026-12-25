import { afterEach, describe, expect, it, vi } from 'vitest';
import { gzipSync } from 'node:zlib';
import { chunk, listReports, matchLines, readReport, splitSections } from './deviceReports.js';

const REPORT = [
  'sunday-report 2026-01-01T00:00:00+00:00, for Home to send',
  '',
  '',
  '######## summary ########',
  '',
  '===== uname -a',
  'Linux den',
  '',
  '######## bluetooth ########',
  'Bluetooth: hci0: hardware error',
  'Bluetooth: hci0: resetting',
  '',
].join('\n');

const respond = (body, init) => vi.stubGlobal('fetch', vi.fn(async () => new Response(body, init)));

afterEach(() => vi.unstubAllGlobals());

describe('readReport', () => {
  it('decompresses what the server keeps', async () => {
    const text = `${REPORT}é✓\n`.repeat(5000);
    respond(gzipSync(text));
    expect(await readReport('report-1.txt.gz')).toBe(text);
    expect(fetch).toHaveBeenCalledWith('/api/device-reports/report-1.txt.gz', { credentials: 'include' });
  });

  it('stops at a report that is too large to show', async () => {
    respond(gzipSync('a'.repeat(100000)));
    await expect(readReport('r', 50000)).rejects.toThrow('too large');
  });

  it('fails when it is damaged', async () => {
    respond(gzipSync(REPORT).subarray(0, 40));
    await expect(readReport('r')).rejects.toThrow();
  });
});

describe('listReports', () => {
  it("passes on the server's reason", async () => {
    respond(JSON.stringify({ error: 'forbidden' }), { status: 403 });
    await expect(listReports()).rejects.toThrow('forbidden');
  });
});

describe('splitSections', () => {
  it('splits at the headings and keeps the line numbers', () => {
    const sections = splitSections(REPORT);
    expect(sections.map((s) => [s.name, s.first])).toEqual([['about', 1], ['summary', 5], ['bluetooth', 10]]);
    const lines = REPORT.split('\n');
    for (const s of sections) s.lines.forEach((line, i) => expect(line).toBe(lines[s.first - 1 + i]));
  });

  it('shows text without headings as one section', () => {
    expect(splitSections('one\ntwo\n')).toEqual([{ name: 'about', first: 1, lines: ['one', 'two'] }]);
    expect(splitSections('')).toEqual([]);
  });
});

describe('matchLines', () => {
  it('finds lines whatever their case, with their numbers', () => {
    expect(matchLines(splitSections(REPORT), ' HARDWARE ')).toEqual([{ number: 10, text: 'Bluetooth: hci0: hardware error' }]);
    expect(matchLines(splitSections(REPORT))).toHaveLength(9);
  });
});

describe('chunk', () => {
  it('leaves nothing out', () => {
    expect(chunk([1, 2, 3, 4, 5], 2)).toEqual([[1, 2], [3, 4], [5]]);
  });
});
