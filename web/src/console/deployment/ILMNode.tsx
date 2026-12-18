import type { NodeProps } from '@xyflow/react';
import { Link } from 'react-router';
import { cx } from '../../components/cx';
import { Handles, MapStateMark, NODE_LINK, stateBorder } from './ComponentNode';
import { Replicas } from './StateMark';
import { ILM_HEADER, ILM_ROW, type MapNode } from './layout';

/**
 * The ILM box: an inert header with the worst state of its programs, and one row per program, with its problem, opening
 * its details.
 */
export function ILMNode({ data: { node, rows } }: NodeProps<MapNode>) {
  return (
    <>
      <Handles />
      <div className={cx(stateBorder[node.state], 'size-full overflow-hidden rounded-lg border bg-surface-raised text-sm shadow-sm transition-[border-color,box-shadow] hover:shadow-md')}>
        <div className="flex items-center justify-between border-b border-divider px-3" style={{ height: ILM_HEADER }}>
          <span className="font-semibold">{node.displayName}</span>
          <MapStateMark state={node.state} />
        </div>
        {rows.map(({ node: row, problem }) => (
          <Link
            key={row.id}
            to={`/deployment/${row.id}`}
            className={cx(NODE_LINK, 'flex flex-col justify-center px-3')}
            style={{ height: ILM_ROW }}
          >
            <span className="flex items-center justify-between gap-2">
              <span className="truncate">{row.displayName}</span>
              <MapStateMark state={row.state} />
            </span>
            <span className="flex min-w-0 gap-2">
              <Replicas ready={row.ready} desired={row.desired} />
              {problem && <span className="truncate text-xs text-content-muted" title={problem}>{problem}</span>}
            </span>
          </Link>
        ))}
      </div>
    </>
  );
}
