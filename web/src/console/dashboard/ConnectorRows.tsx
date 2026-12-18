import { Link } from 'react-router';
import { StateMark } from '../deployment/StateMark';
import type { Status } from './useStatus';

/**
 * The connectors that failed or are still starting, each with its problem and a link to its details on the deployment map.
 * An older leader's status lists none.
 */
export function ConnectorRows({ connectors }: Readonly<{ connectors?: Status['connectors'] }>) {
  const unready = (connectors ?? []).filter((c) => c.state !== 'ready');
  if (unready.length === 0) return null;
  return (
    <ul aria-label="Connectors that need attention" className="m-0 mt-4 list-none divide-y divide-divider p-0">
      {unready.map(({ name, displayName, state, problem }) => (
        <li key={name} className="grid grid-cols-[1fr_auto_auto] items-center gap-x-3 gap-y-0.5 py-3 text-sm">
          <strong className="min-w-0 font-medium [overflow-wrap:anywhere]">{displayName}</strong>
          <StateMark state={state} />
          <Link className="text-brand hover:underline" to={`/deployment/${name}`}>Details</Link>
          {problem && <p className="col-span-3 min-w-0 text-[13px] text-content-muted [overflow-wrap:anywhere]">{problem}</p>}
        </li>
      ))}
    </ul>
  );
}
