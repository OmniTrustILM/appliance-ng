import type { components } from '../../api/schema';

type Schemas = components['schemas'];

export const API = '/appliance/api/v1/deployment';

export const nodes: Schemas['DeploymentNode'][] = [
  { id: 'traefik', displayName: 'Traefik', kind: 'edge', state: 'ready', external: false },
  { id: 'ilm', displayName: 'ILM', kind: 'ilm', state: 'waiting', external: false },
  { id: 'postgresql', displayName: 'PostgreSQL', kind: 'service', state: 'failed', problem: 'cannot be reached', external: true },
  { id: 'keystore', displayName: 'Keystore', kind: 'connector', state: 'failed', problem: 'ILM refused the registration', external: false, since: '2026-12-17T14:02:00Z' },
  { id: 'ilm-core', displayName: 'core', kind: 'ilm', state: 'waiting', blockedBy: 'postgresql', external: false, group: 'ilm' },
];

export const deployment: Schemas['Deployment'] = { nodes, edges: [{ from: 'ilm', to: 'postgresql' }] };

export const pod: Schemas['ComponentPod'] = {
  name: 'keystore-7f9c',
  node: 'node-2',
  phase: 'Running',
  restarts: 0,
  containers: [{ name: 'connector', ready: true, restarts: 0 }],
};

export const keystore: Schemas['ComponentDetails'] = {
  node: nodes[3],
  steps: [
    { name: 'scheduled', result: 'done', time: '2026-12-17T14:01:00Z' },
    { name: 'registered', result: 'failed', time: '2026-12-17T14:02:00Z' },
    { name: 'approved', result: 'notReached' },
  ],
  pods: [pod],
  podsTruncated: false,
  events: [{ time: '2026-12-17T14:02:00Z', type: 'Warning', reason: 'Unhealthy', message: 'Readiness probe failed', count: 3 }],
  eventsTruncated: false,
  ilm: {
    status: 'notListed',
    refusal: { time: '2026-12-17T14:05:00Z', httpStatus: 422, reason: 'ILM refused the registration', answer: 'Connector with the same URL already exists', answerTruncated: false },
  },
};

export const postgresql: Schemas['ComponentDetails'] = {
  node: nodes[2],
  probe: { host: 'db.example.com:5432', result: 'failed', reason: 'unreachable', time: '2026-12-17T14:10:00Z' },
  steps: [],
  pods: [],
  podsTruncated: false,
  events: [],
  eventsTruncated: false,
};

export const log: Schemas['ComponentLog'] = { pod: pod.name, container: 'connector', previous: false, lines: ['started', 'listening'], truncated: false };
