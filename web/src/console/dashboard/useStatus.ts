import { api } from '../../api/client';
import type { components } from '../../api/schema';
import { usePolled } from '../shared/usePolled';

export type Status = components['schemas']['Status'];

// Marked as a background refresh, the poll does not keep an unattended session from going idle.
const readStatus = (signal: AbortSignal) => api.GET('/status', { params: { header: { 'X-Background-Refresh': '1' } }, signal });

/**
 * Reads the appliance status now and again after each interval; the last good status stays while a read fails.
 * checkedAt is when the last read ended, the time against which the status's expiry dates are judged.
 */
export function useStatus(intervalMs = 5000) {
  const { data: status, error, readAt: checkedAt } = usePolled(readStatus, intervalMs);
  return { status, error, checkedAt };
}
