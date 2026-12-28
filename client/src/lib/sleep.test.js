import { it, expect } from 'vitest';
import { lastSleepLine } from './sleep.js';

it('says how long the last sleep was and how deep', () => {
  expect(lastSleepLine({ lastSleptUs: 7.2 * 3600e6, lastHardwareSleepUs: 6.912 * 3600e6 })).toBe('Last sleep 7h 12m, 96% of it deep sleep');
  expect(lastSleepLine({ lastSleptUs: 30e6, lastHardwareSleepUs: 0 })).toBe('Last sleep under a minute, 0% of it deep sleep');
  expect(lastSleepLine({ lastSleptUs: 60e6, lastHardwareSleepUs: 61e6 })).toBe('Last sleep 1m, 100% of it deep sleep');
});

it('says nothing without a sleep to speak of', () => {
  expect(lastSleepLine(undefined)).toBe('');
  expect(lastSleepLine({ count: 0, lastSleptUs: 0, lastHardwareSleepUs: 0 })).toBe('');
  expect(lastSleepLine({ lastSleptUs: 60e6 })).toBe('');
});
