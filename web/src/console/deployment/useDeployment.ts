import { api } from '../../api/client';
import type { components } from '../../api/schema';
import { usePolled } from '../shared/usePolled';

export type Deployment = components['schemas']['Deployment'];
export type DeploymentNode = components['schemas']['DeploymentNode'];
export type DeploymentEdge = components['schemas']['DeploymentEdge'];

// Marked as a background refresh, the poll does not keep an unattended session from going idle.
const readDeployment = (signal: AbortSignal) => api.GET('/deployment', { params: { header: { 'X-Background-Refresh': '1' } }, signal });

/** Reads the deployment map now and again after each interval; the last good map stays while a read fails. */
export function useDeployment(intervalMs = 5000) {
  const { data: deployment, error } = usePolled(readDeployment, intervalMs);
  return { deployment, error };
}
