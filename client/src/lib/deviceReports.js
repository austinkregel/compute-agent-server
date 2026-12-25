/**
 * Diagnostics reports that devices send (GET /api/device-reports, admin only).
 *
 * A report is plain text, sent and stored as gzip. sunday-report writes it in
 * sections, each under a line "######## name ########".
 */

const PATH = '/api/device-reports';

/** The most text the viewer takes. A small file can decompress to far more. */
export const MAX_CHARS = 200 * 1024 * 1024;

export const reportUrl = (name) => `${PATH}/${encodeURIComponent(name)}`;

async function get(url) {
  const res = await fetch(url, { credentials: 'include' });
  if (!res.ok) {
    const body = await res.json().catch(() => ({}));
    throw new Error(body.error || `request failed (${res.status})`);
  }
  return res;
}

/** Resolves to { reports, keep }, newest report first. */
export async function listReports() {
  return (await get(PATH)).json();
}

/** Resolves to a report's text. */
export async function readReport(name, maxChars = MAX_CHARS) {
  const res = await get(reportUrl(name));
  return gunzip(res.body, maxChars);
}

export async function gunzip(stream, maxChars = MAX_CHARS) {
  const reader = stream.pipeThrough(new DecompressionStream('gzip')).getReader();
  const decoder = new TextDecoder();
  const parts = [];
  let length = 0;
  for (;;) {
    const { done, value } = await reader.read();
    const part = done ? decoder.decode() : decoder.decode(value, { stream: true });
    parts.push(part);
    length += part.length;
    if (length > maxChars) {
      await reader.cancel();
      throw new Error('This report is too large to show here. Download it instead.');
    }
    if (done) return parts.join('');
  }
}

const HEADING = /^######## (.+) ########$/;

/**
 * Splits a report into [{ name, first, lines }], where `first` is the number of
 * the section's first line in the whole report. What comes before the first
 * heading is the section "about".
 */
export function splitSections(text) {
  const lines = text.split('\n');
  if (lines.at(-1) === '') lines.pop();
  const sections = [{ name: 'about', first: 1, lines: [] }];
  lines.forEach((line, i) => {
    const heading = HEADING.exec(line);
    if (heading) sections.push({ name: heading[1], first: i + 2, lines: [] });
    else sections.at(-1).lines.push(line);
  });
  return sections.filter((s) => s.lines.some((line) => line !== ''));
}

/** The lines of these sections as [{ number, text }], only those with `filter` in them. */
export function matchLines(sections, filter = '') {
  const wanted = filter.trim().toLowerCase();
  const found = [];
  for (const section of sections) {
    section.lines.forEach((text, i) => {
      if (!wanted || text.toLowerCase().includes(wanted)) found.push({ number: section.first + i, text });
    });
  }
  return found;
}

/** Groups of at most `size`, which the browser can skip while they are off the screen. */
export function chunk(items, size) {
  const chunks = [];
  for (let i = 0; i < items.length; i += size) chunks.push(items.slice(i, i + size));
  return chunks;
}

export function formatBytes(n) {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(0)} kB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}
