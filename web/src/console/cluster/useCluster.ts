import { useCallback, useEffect, useRef } from 'react';
import { api, timeoutSignal } from '../../api/client';
import type { components } from '../../api/schema';
import { useLoaded } from '../shared/useLoaded';

export type Cluster = components['schemas']['ClusterState'];
export type ClusterNode = components['schemas']['ClusterNodeState'];
export type Join = components['schemas']['NodeJoin'];
export type AddressChange = components['schemas']['ClusterAddressChange'];

/** How often the page reads the cluster again. */
export const refreshMs = 5000;
/** The longest the page waits between reads while the appliance does not answer. */
export const maxBackoffMs = 30_000;

/** Whether an addition of nodes runs: no node failed and not every node is done. */
export function joinRunning(join?: Join) {
  if (!join || join.nodes.some((n) => n.failure)) return false;
  return join.nodes.some((n) => n.step !== 'done');
}

/** Whether a change of the cluster address runs. */
export function addressChanging(change?: AddressChange) {
  return !!change && change.step !== 'done' && !change.failure;
}

/**
 * Reads the cluster now and again every few seconds, waiting longer after each failed read; the last good state
 * stays while a read fails. The reads the page makes on its own do not keep the session from going idle.
 */
export function useCluster() {
  const background = useRef(false);
  const load = useCallback(
    () => api.GET('/cluster', {
      ...(background.current ? { params: { header: { 'X-Background-Refresh': '1' } } } : {}),
      signal: timeoutSignal(),
    }),
    [],
  );
  const { data, error, reload, settled } = useLoaded(load);
  const failedReads = useRef(0);

  useEffect(() => {
    failedReads.current = error ? failedReads.current + 1 : 0;
    const delay = Math.min(refreshMs * 2 ** failedReads.current, maxBackoffMs);
    const timer = setTimeout(() => {
      background.current = true;
      reload();
    }, delay);
    return () => clearTimeout(timer);
  }, [settled, error, reload]);

  const refresh = useCallback(() => {
    background.current = false;
    reload();
  }, [reload]);
  return { cluster: data, error, refresh };
}
