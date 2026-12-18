import { Handle, Position, type NodeProps } from '@xyflow/react';
import { Link } from 'react-router';
import { Badge } from '../../components/Badge';
import { cx } from '../../components/cx';
import type { MapNode } from './layout';
import { type ComponentState, Replicas, StateMark } from './StateMark';

const hidden = { opacity: 0 };

/** A link inside a node; `nopan` keeps a press on it from starting to pan the map. */
export const NODE_LINK = 'nopan hover:bg-surface-hover focus-visible:outline-2 focus-visible:outline-brand';

/** The border of a node by its state. */
export const stateBorder: Record<ComponentState, string> = {
  ready: 'border-border',
  degraded: 'border-warning',
  waiting: 'border-warning',
  failed: 'border-danger',
};

/** The state mark on the map, pulsing while the component is waiting. */
export function MapStateMark({ state }: Readonly<{ state: ComponentState }>) {
  return (
    <span className={cx('shrink-0', state === 'waiting' && 'motion-safe:animate-pulse')}>
      <StateMark state={state} />
    </span>
  );
}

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

/**
 * A component on the map: its name and state in one line, its ready replicas when it should have several, and its
 * problem; a click or Enter opens its details, and a drag moves
 * it.
 */
export function ComponentNode({ data: { node, problem } }: NodeProps<MapNode>) {
  return (
    <>
      <Handles />
      <Link
        to={`/deployment/${node.id}`}
        className={cx(NODE_LINK, stateBorder[node.state], 'flex size-full flex-col justify-center gap-1 rounded-lg border bg-surface-raised px-3 text-sm shadow-sm transition-[border-color,box-shadow] hover:shadow-md')}
      >
        <span className="flex items-center justify-between gap-2">
          <span className="truncate font-medium">{node.displayName}</span>
          <MapStateMark state={node.state} />
        </span>
        <Replicas ready={node.ready} desired={node.desired} />
        {node.external && <Badge tone="muted">external</Badge>}
        {node.kind === 'operator' && <span className="truncate text-xs text-content-subtle">deploys the platform and the connectors</span>}
        {problem && <span className="truncate text-xs text-content-muted" title={problem}>{problem}</span>}
      </Link>
    </>
  );
}
