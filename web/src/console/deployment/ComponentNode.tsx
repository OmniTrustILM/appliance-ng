import { Handle, Position, type NodeProps } from '@xyflow/react';
import { Link } from 'react-router';
import { Badge } from '../../components/Badge';
import { cx } from '../../components/cx';
import type { MapNode } from './layout';
import { StateMark } from './StateMark';

const hidden = { opacity: 0 };

/** A link inside a node; `nopan` keeps a press on it from starting to pan the map. */
export const NODE_LINK = 'nopan hover:bg-surface-hover focus-visible:outline-2 focus-visible:outline-brand';

/** The points edges attach to: in on the left, out on the right, and top and bottom for an edge within a column. */
export function Handles() {
  return (
    <>
      <Handle id="in" type="target" position={Position.Left} isConnectable={false} style={hidden} />
      <Handle id="out" type="source" position={Position.Right} isConnectable={false} style={hidden} />
      <Handle id="top" type="source" position={Position.Top} isConnectable={false} style={hidden} />
      <Handle id="bottom" type="target" position={Position.Bottom} isConnectable={false} style={hidden} />
    </>
  );
}

/** A component on the map: its name, state and problem in one line; a click or Enter opens its details. */
export function ComponentNode({ data: { node, problem } }: NodeProps<MapNode>) {
  return (
    <>
      <Handles />
      <Link
        to={`/deployment/${node.id}`}
        className={cx(NODE_LINK, 'flex size-full flex-col justify-center gap-1 rounded-lg border border-border bg-surface-raised px-3 text-sm shadow-sm')}
      >
        <span className="flex items-center justify-between gap-2">
          <span className="truncate font-medium">{node.displayName}</span>
          <StateMark state={node.state} />
        </span>
        {node.external && <Badge tone="muted">external</Badge>}
        {node.kind === 'operator' && <span className="truncate text-xs text-content-subtle">deploys the platform and the connectors</span>}
        {problem && <span className="truncate text-xs text-content-muted" title={problem}>{problem}</span>}
      </Link>
    </>
  );
}
