import '@xyflow/react/dist/style.css';
import { Background, Controls, type OnNodesChange, Panel, ReactFlow, useReactFlow, type XYPosition } from '@xyflow/react';
import { useCallback, useEffect, useMemo, useState } from 'react';
import { Button } from '../../components/Button';
import { ComponentNode } from './ComponentNode';
import { ILMNode } from './ILMNode';
import { layout, type MapNode } from './layout';
import type { Deployment } from './useDeployment';

const nodeTypes = { ilm: ILMNode, component: ComponentNode };

/** Where the browser keeps the positions of the nodes the user moved. */
export const POSITIONS_KEY = 'deployment-map-positions';

type Positions = Record<string, XYPosition>;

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
 * its place in this browser until Reset layout, so that a refresh that reorders the layout moves none onto another. The links inside the nodes are what takes focus, so each node is one tab stop and
 * Enter opens its details.
 */
export function DeploymentMap({ deployment }: Readonly<{ deployment: Deployment }>) {
  const laidOut = useMemo(() => layout(deployment.nodes, deployment.edges), [deployment]);
  const [moved, setMoved] = useState(savedPositions);
  const nodes = useMemo(
    () => laidOut.nodes.map((n) => (moved[n.id] ? { ...n, position: moved[n.id] } : n)),
    [laidOut, moved],
  );

  useEffect(() => save(moved), [moved]);

  const onNodesChange: OnNodesChange<MapNode> = useCallback((changes) => {
    const dragged = changes.getByType('position').filter((c) => c.position);
    if (dragged.length === 0) return;
    setMoved((current) => {
      const next = { ...Object.fromEntries(nodes.map((n) => [n.id, n.position])), ...current };
      for (const c of dragged) if (c.position) next[c.id] = c.position;
      return next;
    });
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
