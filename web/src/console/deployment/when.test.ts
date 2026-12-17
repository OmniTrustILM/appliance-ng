import { afterEach, describe, expect, it, vi } from 'vitest';
import { timeOfDay } from '../logging/debug';
import { when } from './when';

afterEach(() => {
  vi.useRealTimers();
});

describe('when', () => {
  it('gives only the time of day for a time today', () => {
    const now = new Date();
    expect(when(now.toISOString())).toBe(timeOfDay(now.toISOString()));
  });

  it('gives the date as well for an earlier day', () => {
    vi.useFakeTimers({ now: new Date('2026-12-17T12:00:00') });
    const earlier = new Date('2026-12-10T09:30:00');
    expect(when(earlier.toISOString())).toBe(earlier.toLocaleString([], { dateStyle: 'short', timeStyle: 'short' }));
  });
});
