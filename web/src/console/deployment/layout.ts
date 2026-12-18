import { MarkerType, type Edge, type Node } from '@xyflow/react';
import { problemText } from './DeploymentList';
import type { DeploymentEdge, DeploymentNode } from './useDeployment';

/** The horizontal distance between two columns. */
export const COLUMN = 300;
/** The vertical distance between two nodes of a column. */
export const ROW = 96;

export const NODE_WIDTH = 220;
export const NODE_HEIGHT = 72;
export const ILM_HEADER = 40;
/** The height of an ILM row: its name and state, and its problem under them. */
export const ILM_ROW = 48;

export type MapRow = { node: DeploymentNode; problem: string };
export type MapNodeData = { node: DeploymentNode; problem: string; rows: MapRow[] };
export type MapNode = Node<MapNodeData, 'ilm' | 'component'>;

const columns: Record<DeploymentNode['kind'], number> = { connector: 0, edge: 1, ilm: 2, operator: 2, service: 3 };
const stateOrder: Record<DeploymentNode['state'], number> = { failed: 0, waiting: 1, degraded: 2, ready: 3 };
/** The colour of an edge by the state of the node it leads to. */
const edgeColour: Record<DeploymentNode['state'], string> = {
  ready: 'var(--color-brand)',
  degraded: 'var(--color-warning)',
  waiting: 'var(--color-warning)',
  failed: 'var(--color-danger)',
};

const byStateThenName = (a: DeploymentNode, b: DeploymentNode) =>
  stateOrder[a.state] - stateOrder[b.state] || a.displayName.localeCompare(b.displayName);

function edgeOf(edge: DeploymentEdge, placed: Map<string, MapNode>): Edge | undefined {
  const source = placed.get(edge.from);
  const target = placed.get(edge.to);
  if (!source || !target) return undefined;
  // Within a column the lower node points up; across columns an edge runs left to right.
  const upward = source.position.x === target.position.x && target.position.y < source.position.y;
  const { state } = target.data.node;
  const stroke = edgeColour[state];
  return {
    id: `${edge.from}->${edge.to}`,
    source: edge.from,
    target: edge.to,
    sourceHandle: upward ? 'top' : 'out',
    targetHandle: upward ? 'bottom' : 'in',
    // Traffic flows into a node that runs or is starting; the edge into a failed node stands still.
    animated: state !== 'failed',
    markerEnd: { type: MarkerType.ArrowClosed, color: stroke },
    style: { stroke, strokeWidth: 1.5 },
  };
}

/**
 * Places the components in fixed columns: connectors, edge, core with the operator apart under it, and services.
 * The ILM programs are rows of the ILM box, not nodes; an edge takes the colour of the state of the node it leads to and
 * moves unless that node failed.
 */
export function layout(nodes: DeploymentNode[], edges: DeploymentEdge[]): { nodes: MapNode[]; edges: Edge[] } {
  const nameOf = (id: string) => nodes.find((n) => n.id === id)?.displayName ?? id;
  const rows = nodes.filter((n) => n.group === 'ilm');
  const ilmHeight = ILM_HEADER + rows.length * ILM_ROW;
  const shown = nodes.filter((n) => n.group !== 'ilm');
  const connectors = shown.filter((n) => n.kind === 'connector').sort(byStateThenName);
  const others = shown.filter((n) => n.kind !== 'connector');

  const nextY = [0, 0, 0, 0];
  const place = (node: DeploymentNode): MapNode => {
    const column = columns[node.kind];
    const isIlm = node.id === 'ilm';
    const y = node.kind === 'operator' ? ilmHeight + ROW / 2 : nextY[column];
    if (node.kind !== 'operator') nextY[column] += isIlm ? ilmHeight + ROW - NODE_HEIGHT : ROW;
    return {
      id: node.id,
      type: isIlm ? 'ilm' : 'component',
      position: { x: column * COLUMN, y },
      width: NODE_WIDTH,
      height: isIlm ? ilmHeight : NODE_HEIGHT,
      data: {
        node,
        problem: problemText(node, nameOf),
        rows: isIlm ? rows.map((row) => ({ node: row, problem: problemText(row, nameOf) })) : [],
      },
    };
  };
  const placed = [...connectors, ...others].map(place);

  const byId = new Map(placed.map((n) => [n.id, n]));
  return { nodes: placed, edges: edges.map((e) => edgeOf(e, byId)).filter((e) => e !== undefined) };
}
