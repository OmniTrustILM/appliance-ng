import '@xyflow/react/dist/style.css';
import { ReactFlow } from '@xyflow/react';
import { useMemo } from 'react';
import { ComponentNode } from './ComponentNode';
import { ILMNode } from './ILMNode';
import { layout } from './layout';
import type { Deployment } from './useDeployment';

const nodeTypes = { ilm: ILMNode, component: ComponentNode };

/**
 * The components on a fixed, computed map that can be panned and zoomed but not edited. The links inside the
 * nodes are what takes focus, so each node is one tab stop and Enter opens its details.
 */
export function DeploymentMap({ deployment }: Readonly<{ deployment: Deployment }>) {
  const { nodes, edges } = useMemo(() => layout(deployment.nodes, deployment.edges), [deployment]);
  return (
    <div className="h-[36rem] rounded-xl border border-border">
      <ReactFlow
        nodes={nodes}
        edges={edges}
        nodeTypes={nodeTypes}
        nodesDraggable={false}
        nodesConnectable={false}
        nodesFocusable={false}
        edgesFocusable={false}
        elementsSelectable={false}
        fitView
      />
    </div>
  );
}
