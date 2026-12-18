import { Link } from 'react-router';
import { Badge } from '../../components/Badge';
import { Replicas, StateMark } from './StateMark';
import type { DeploymentNode } from './useDeployment';

const CELL = 'px-3 py-2.5 align-top';

const kindLabels: Record<DeploymentNode['kind'], string> = {
  edge: 'Edge',
  ilm: 'ILM',
  service: 'Service',
  operator: 'Operator',
  connector: 'Connector',
};

/** The problem of a node in one line: its fixed text when failed, the failed node it waits for when blocked. */
export function problemText(node: DeploymentNode, nameOf: (id: string) => string) {
  if (node.problem) return node.problem;
  if (node.blockedBy) return `waiting for ${nameOf(node.blockedBy)}`;
  return '';
}

/** The nodes in list order: the ILM programs right after the ILM box, which holds them. */
function ordered(nodes: DeploymentNode[]) {
  const rows = nodes.filter((n) => n.group === 'ilm');
  return nodes.filter((n) => n.group !== 'ilm').flatMap((n) => (n.id === 'ilm' ? [n, ...rows] : [n]));
}

function Name({ node }: Readonly<{ node: DeploymentNode }>) {
  // The ILM box has no details of its own: its rows do.
  if (node.id === 'ilm') return <span className="font-medium">{node.displayName}</span>;
  return (
    <Link className="font-medium text-brand hover:underline" to={`/deployment/${node.id}`}>
      {node.displayName}
    </Link>
  );
}

/** The components of the platform as a table of name, kind, state and problem; each name opens its details. */
export function DeploymentList({ nodes, nameOf }: Readonly<{ nodes: DeploymentNode[]; nameOf: (id: string) => string }>) {
  return (
    <div className="overflow-x-auto">
      <table className="w-full border-collapse text-left text-sm">
        <thead className="text-xs uppercase tracking-[0.06em] text-content-subtle">
          <tr>
            {['Name', 'Kind', 'State', 'Problem'].map((h) => (
              <th key={h} scope="col" className={`${CELL} font-semibold`}>{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {ordered(nodes).map((node) => (
            <tr key={node.id} className="border-t border-divider">
              <td className={`${CELL} ${node.group === 'ilm' ? 'pl-8' : ''}`}>
                <Name node={node} />
                {node.external && <span className="ml-2"><Badge tone="muted">external</Badge></span>}
              </td>
              <td className={CELL}>{kindLabels[node.kind]}</td>
              <td className={CELL}>
                <span className="inline-flex items-center gap-2"><StateMark state={node.state} /><Replicas ready={node.ready} desired={node.desired} /></span>
              </td>
              <td className={`${CELL} text-content-muted`}>{problemText(node, nameOf)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}
