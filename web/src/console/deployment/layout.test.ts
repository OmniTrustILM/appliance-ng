import { describe, expect, it } from 'vitest';
import { COLUMN, layout, ROW } from './layout';
import type { DeploymentEdge, DeploymentNode } from './useDeployment';

const node = (id: string, kind: DeploymentNode['kind'], state: DeploymentNode['state'] = 'ready', extra: Partial<DeploymentNode> = {}): DeploymentNode => ({
  id,
  displayName: id,
  kind,
  state,
  external: false,
  ...extra,
});

const nodes: DeploymentNode[] = [
  node('traefik', 'edge'),
  node('ilm', 'ilm', 'failed'),
  node('ilm-core', 'ilm', 'failed', { group: 'ilm', problem: 'the service keeps restarting' }),
  node('ilm-auth', 'ilm', 'ready', { group: 'ilm' }),
  node('postgresql', 'service', 'failed', { problem: 'cannot be reached' }),
  node('rabbitmq', 'service'),
  node('keycloak', 'service', 'waiting', { blockedBy: 'postgresql' }),
  node('ilm-operator', 'operator'),
  node('zeta', 'connector'),
  node('alpha', 'connector'),
  node('waiter', 'connector', 'waiting'),
  node('mid', 'connector', 'degraded'),
  node('broken', 'connector', 'failed'),
];

const edges: DeploymentEdge[] = [
  { from: 'traefik', to: 'ilm' },
  { from: 'ilm', to: 'postgresql' },
  { from: 'ilm', to: 'rabbitmq' },
  { from: 'keycloak', to: 'postgresql' },
  { from: 'alpha', to: 'ilm' },
];

const placed = layout(nodes, edges);
const at = (id: string) => placed.nodes.find((n) => n.id === id)!;

describe('layout', () => {
  it('puts connectors, edge, core and services in four columns', () => {
    expect(at('alpha').position.x).toBe(0);
    expect(at('traefik').position.x).toBe(COLUMN);
    expect(at('ilm').position.x).toBe(2 * COLUMN);
    expect(['postgresql', 'rabbitmq', 'keycloak'].map((id) => at(id).position)).toEqual([
      { x: 3 * COLUMN, y: 0 },
      { x: 3 * COLUMN, y: ROW },
      { x: 3 * COLUMN, y: 2 * ROW },
    ]);
  });

  it('keeps the ILM rows inside the ILM box rather than as nodes of their own', () => {
    expect(placed.nodes.map((n) => n.id)).not.toContain('ilm-core');
    expect(at('ilm').type).toBe('ilm');
    expect(at('ilm').data.rows.map((r) => r.node.id)).toEqual(['ilm-core', 'ilm-auth']);
    expect(at('ilm').data.rows.map((r) => r.problem)).toEqual(['the service keeps restarting', '']);
  });

  it('sets the operator apart, under the ILM box', () => {
    const ilm = at('ilm');
    expect(at('ilm-operator').position.x).toBe(2 * COLUMN);
    expect(at('ilm-operator').position.y).toBeGreaterThan(ilm.position.y + ilm.height!);
  });

  it('stacks the connectors failed, waiting, degraded, ready, then by name', () => {
    const connectors = placed.nodes.filter((n) => n.data.node.kind === 'connector').sort((a, b) => a.position.y - b.position.y);
    expect(connectors.map((n) => n.id)).toEqual(['broken', 'waiter', 'mid', 'alpha', 'zeta']);
    expect(connectors.map((n) => n.position.y)).toEqual([0, ROW, 2 * ROW, 3 * ROW, 4 * ROW]);
  });

  it('gives every node a fixed size, so that it is placed before it is measured', () => {
    for (const n of placed.nodes) {
      expect(n.width).toBeGreaterThan(0);
      expect(n.height).toBeGreaterThan(0);
    }
  });

  it('names the failed node a waiting one waits for', () => {
    expect(at('keycloak').data.problem).toBe('waiting for postgresql');
    expect(at('postgresql').data.problem).toBe('cannot be reached');
    expect(at('rabbitmq').data.problem).toBe('');
  });

  it('colours an edge by the state of the node it leads to and moves it unless that node failed', () => {
    const edge = (from: string, to: string) => placed.edges.find((e) => e.source === from && e.target === to)!;
    expect(edge('ilm', 'postgresql').style?.stroke).toBe('var(--color-danger)');
    expect(edge('ilm', 'postgresql').animated).toBe(false);
    expect(edge('traefik', 'ilm').style?.stroke).toBe('var(--color-danger)');
    expect(edge('ilm', 'rabbitmq').style?.stroke).toBe('var(--color-brand)');
    expect(edge('ilm', 'rabbitmq').animated).toBe(true);
    expect(placed.edges).toHaveLength(5);
  });

  it('moves an edge into a degraded node in the warning colour', () => {
    const [edge] = layout([node('alpha', 'connector'), node('rabbitmq', 'service', 'degraded')], [{ from: 'alpha', to: 'rabbitmq' }]).edges;
    expect(edge.style?.stroke).toBe('var(--color-warning)');
    expect(edge.animated).toBe(true);
  });

  it('runs an edge within a column from the top of the lower node to the bottom of the upper one', () => {
    const within = placed.edges.find((e) => e.source === 'keycloak')!;
    expect([within.sourceHandle, within.targetHandle]).toEqual(['top', 'bottom']);
    const across = placed.edges.find((e) => e.source === 'alpha')!;
    expect([across.sourceHandle, across.targetHandle]).toEqual(['out', 'in']);
  });

  it('leaves out an edge to a node it does not know', () => {
    expect(layout(nodes, [{ from: 'ilm', to: 'ilm-core' }]).edges).toEqual([]);
  });
});
