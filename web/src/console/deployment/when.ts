import { timeOfDay } from '../logging/debug';

/** A time as the panel shows it: the time of day when it is today, the date and time otherwise. */
export function when(iso: string) {
  const time = new Date(iso);
  if (time.toDateString() === new Date().toDateString()) return timeOfDay(iso);
  return time.toLocaleString([], { dateStyle: 'short', timeStyle: 'short' });
}
