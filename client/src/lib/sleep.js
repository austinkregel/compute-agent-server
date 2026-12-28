/** The `sleep` block of a machine's stats. */

function duration(us) {
  const minutes = Math.floor(us / 60e6);
  if (minutes < 1) return 'under a minute';
  const h = Math.floor(minutes / 60);
  return h ? `${h}h ${minutes % 60}m` : `${minutes}m`;
}

/** One line about the last sleep, or '' if there is nothing to say. */
export function lastSleepLine(sleep) {
  const slept = sleep?.lastSleptUs;
  const deep = sleep?.lastHardwareSleepUs;
  if (!(slept > 0) || typeof deep !== 'number') return '';
  // The two come from different clocks, so deep sleep can read a little long.
  const share = Math.min(100, Math.round((deep / slept) * 100));
  return `Last sleep ${duration(slept)}, ${share}% of it deep sleep`;
}
