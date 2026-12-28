/**
 * What the server will do for a machine in the client list, from the fields
 * `deviceState` and `deviceScope`. Both are absent for a machine on the shared
 * secret, which gets every command.
 */

const PENDING = {
  label: 'Waiting for approval',
  reason: 'This machine is waiting for an administrator to approve it. Until then the server takes its metrics and sends it no commands.',
};
const REVOKED = {
  label: 'Revoked',
  reason: 'This machine has been revoked. The server refuses its connection until an administrator approves it again.',
};
const REPORTING = {
  label: 'Metrics only',
  reason: 'This machine has “Metrics only” access, so the server sends it no commands except agent updates. An administrator can change that on the Devices page.',
};

/** null if nothing is held back, else { label, reason }. */
export function deviceRestriction(entry) {
  const state = entry?.deviceState;
  if (!state) return null;
  if (state === 'pending') return PENDING;
  if (state === 'revoked') return REVOKED;
  if (state === 'approved' && entry.deviceScope === 'full') return null;
  if (state === 'approved' && entry.deviceScope === 'reporting') return REPORTING;
  return {
    label: 'Unknown access',
    reason: `The server reports a state this page does not know (${state}, ${entry.deviceScope}), so no actions are offered. Reload the page.`,
  };
}

/* Pages that are nothing but commands to the machine. */
const COMMAND_PAGES = /^\/client\/[^/]+\/(actions|kiosk|logs)\/?$/;

/** The restriction that replaces the whole page at `path`, or null. */
export function blockedPage(path, entry) {
  return COMMAND_PAGES.test(path) ? deviceRestriction(entry) : null;
}
