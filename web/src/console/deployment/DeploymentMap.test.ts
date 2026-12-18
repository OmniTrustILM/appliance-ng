import { describe, expect, it } from 'vitest';
import { arrange } from './DeploymentMap';
import { type MapNode, NODE_HEIGHT, NODE_WIDTH, ROW } from './layout';

const at = (id: string, x: number, y: number) =>
  ({ id, type: 'component', position: { x, y }, width: NODE_WIDTH, height: NODE_HEIGHT, data: {} }) as unknown as MapNode;

describe('arrange', () => {
  it('keeps the layout while nothing is saved', () => {
    const nodes = [at('alpha', 0, 0)];
    expect(arrange(nodes, {})).toBe(nodes);
  });

  it('puts saved nodes at their positions and moves a new node off them, a row at a time', () => {
    const got = arrange([at('added', 0, 0), at('alpha', 0, ROW), at('beta', 300, 0)], { alpha: { x: 0, y: 0 }, beta: { x: 0, y: ROW } });
    expect(got.map((n) => [n.id, n.position])).toEqual([
      ['added', { x: 0, y: 2 * ROW }],
      ['alpha', { x: 0, y: 0 }],
      ['beta', { x: 0, y: ROW }],
    ]);
  });

  it('leaves a node without a saved position where nothing covers it', () => {
    const [, free] = arrange([at('alpha', 0, 0), at('zeta', 0, ROW)], { alpha: { x: 600, y: 0 } });
    expect(free.position).toEqual({ x: 0, y: ROW });
  });
});
