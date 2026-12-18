import '@xyflow/react/dist/style.css';
import { Background, Controls, type OnNodesChange, Panel, ReactFlow, useReactFlow, type XYPosition } from '@xyflow/react';
import { useCallback, useEffect, useMemo, useState } from 'react';
import { Button } from '../../components/Button';
import { ComponentNode } from './ComponentNode';
import { ILMNode } from './ILMNode';
import { layout, type MapNode, ROW } from './layout';
import type { Deployment } from './useDeployment';

const nodeTypes = { ilm: ILMNode, component: ComponentNode };

/** Where the browser keeps the positions of the nodes the user moved. */
export const POSITIONS_KEY = 'deployment-map-positions';

export type Positions = Record<string, XYPosition>;

function savedPositions(): Positions {
  try {
    const saved: unknown = JSON.parse(localStorage.getItem(POSITIONS_KEY) ?? '{}');
    return saved && typeof saved === 'object' ? (saved as Positions) : {};
  } catch {
    return {};
  }
}

function save(positions: Positions) {
  try {
    if (Object.keys(positions).length === 0) localStorage.removeItem(POSITIONS_KEY);
    else localStorage.setItem(POSITIONS_KEY, JSON.stringify(positions));
  } catch {
    // Without storage the positions last until the page is left.
  }
}

const overlap = (a: MapNode, b: MapNode) =>
  a.position.x < b.position.x + (b.width ?? 0) && b.position.x < a.position.x + (a.width ?? 0) &&
  a.position.y < b.position.y + (b.height ?? 0) && b.position.y < a.position.y + (a.height ?? 0);

/**
 * The nodes at their saved positions; a node without one, such as a connector added since, keeps its place in the
 * layout unless a saved node covers it, and then moves down a row at a time until nothing does.
 */
export function arrange(nodes: MapNode[], saved: Positions): MapNode[] {
  const placed = nodes.filter((n) => saved[n.id]).map((n) => ({ ...n, position: saved[n.id] }));
  if (placed.length === 0) return nodes;
  return nodes.map((n) => {
    if (saved[n.id]) return placed.find((p) => p.id === n.id)!;
    const free = { ...n };
    while (placed.some((p) => overlap(p, free))) free.position = { x: free.position.x, y: free.position.y + ROW };
    placed.push(free);
    return free;
  });
}

/**
 * The positions to keep once nodes were dragged: every node's on the map, so that a refresh that reorders the layout
 * moves none, with the dragged ones at their new places. A node no longer on the map is dropped, so that when it comes
 * back it is placed clear of the others rather than where another may have been put since.
 */
export function recordMoves(current: Positions, nodes: MapNode[], dragged: { id: string; position?: XYPosition }[]): Positions {
  const next = Object.fromEntries(nodes.map((n) => [n.id, current[n.id] ?? n.position]));
  for (const c of dragged) if (c.position) next[c.id] = c.position;
  return next;
}

/** Puts every node back where the layout places it and fits the view to them. */
function ResetLayout({ onReset }: Readonly<{ onReset: () => void }>) {
  const { fitView } = useReactFlow();
  const reset = () => {
    onReset();
    requestAnimationFrame(() => void fitView());
  };
  return (
    <Panel position="top-right">
      <Button variant="secondary" className="!h-8 !px-3 !text-[13px]" onClick={reset}>Reset layout</Button>
    </Panel>
  );
}

/**
 * The components on a computed map that can be panned, zoomed and rearranged. Once a node is dragged, every node keeps
 * its place in this browser until Reset layout, so that a refresh that reorders the layout moves none onto another. The
 * links inside the nodes are what takes focus, so each node is one tab stop and Enter opens its details.
 */
export function DeploymentMap({ deployment }: Readonly<{ deployment: Deployment }>) {
  const laidOut = useMemo(() => layout(deployment.nodes, deployment.edges), [deployment]);
  const [moved, setMoved] = useState(savedPositions);
  const nodes = useMemo(() => arrange(laidOut.nodes, moved), [laidOut, moved]);

  useEffect(() => save(moved), [moved]);

  const onNodesChange: OnNodesChange<MapNode> = useCallback((changes) => {
    const dragged = changes.getByType('position').filter((c) => c.position);
    if (dragged.length === 0) return;
    setMoved((current) => recordMoves(current, nodes, dragged));
  }, [nodes]);
  const reset = useCallback(() => setMoved({}), []);

  return (
    <div className="deployment-map h-[36rem] rounded-xl border border-border bg-surface-sunken">
      <ReactFlow
        nodes={nodes}
        edges={laidOut.edges}
        nodeTypes={nodeTypes}
        onNodesChange={onNodesChange}
        nodesConnectable={false}
        nodesFocusable={false}
        edgesFocusable={false}
        elementsSelectable={false}
        proOptions={{ hideAttribution: true }}
        fitView
      >
        <Background gap={20} size={1} color="var(--color-border)" />
        <Controls showInteractive={false} />
        {Object.keys(moved).length > 0 && <ResetLayout onReset={reset} />}
      </ReactFlow>
    </div>
  );
}
