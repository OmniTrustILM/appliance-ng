import { Alert } from '../../components/Alert';
import { joinFailureText, joinStepText } from './reasons';
import type { Join } from './useCluster';

type JoiningNode = Join['nodes'][number];

function roleText(role?: string) {
  if (!role) return '';
  return ` (${role === 'voting' ? 'voting node' : 'worker'})`;
}

function NodeLine({ node, stopped, release }: Readonly<{ node: JoiningNode; stopped: boolean; release?: string }>) {
  const role = roleText(node.role);
  const name = <strong>{node.hostName}</strong>;
  if (node.failure) {
    return <Alert tone="error">{name}{role} failed while {joinStepText(node.step ?? 'configure')}. {joinFailureText(node.failure, release)}</Alert>;
  }
  if (node.step === 'done') return <Alert tone="success">{name}{role} joined the cluster.</Alert>;
  if (!node.step) return <Alert tone="info">{name}{role} {stopped ? 'was not added.' : 'waits for its turn.'}</Alert>;
  return <Alert tone="info" busy>{name}{role}: {joinStepText(node.step)}…</Alert>;
}

/** The latest addition of nodes: each node's step, the ones done and why one failed. Nodes join one after the other. */
export function JoinProgress({ join, release }: Readonly<{ join: Join; release?: string }>) {
  const failed = join.nodes.some((n) => n.failure);
  return (
    <div>
      {join.nodes.map((node) => <NodeLine key={node.hostName} node={node} stopped={failed} release={release} />)}
    </div>
  );
}
