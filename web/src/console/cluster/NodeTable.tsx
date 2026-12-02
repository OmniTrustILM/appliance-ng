import { Badge } from '../../components/Badge';
import { formatBytes } from '../shared/format';
import type { Cluster, ClusterNode } from './useCluster';

const CELL = 'px-3 py-2.5 align-top';
const NOTE = 'mt-1 text-[13px] text-content-muted';

/** The shared roles a node holds. */
function markers(cluster: Cluster, node: ClusterNode) {
  return [
    cluster.holder === node.hostName && 'Virtual address',
    cluster.leader === node.hostName && 'Manager leader',
    cluster.databasePrimary === node.hostName && 'Database primary',
  ].filter((m): m is string => !!m);
}

function NodeState({ node }: Readonly<{ node: ClusterNode }>) {
  const problems = [
    node.role === 'voting' && !node.etcdHealthy && 'etcd not healthy',
    node.copyBehind && 'Copies behind',
    node.configPending && 'Configuration pending',
  ].filter((p): p is string => !!p);
  return (
    <>
      <Badge tone={node.ready ? 'ok' : 'bad'}>{node.ready ? 'Ready' : 'Not ready'}</Badge>
      {problems.map((p) => <div key={p} className={NOTE}>{p}</div>)}
    </>
  );
}

function NodeRow({ cluster, node }: Readonly<{ cluster: Cluster; node: ClusterNode }>) {
  return (
    <tr className="border-t border-divider">
      <td className={`${CELL} [overflow-wrap:anywhere]`}>
        <div className="font-medium">{node.hostName}</div>
        {node.address && <div className="font-mono text-[13px] text-content-muted">{node.address}</div>}
        {markers(cluster, node).map((m) => <div key={m} className="mt-1"><Badge tone="muted">{m}</Badge></div>)}
      </td>
      <td className={CELL}>{node.role === 'voting' ? 'Voting' : 'Worker'}</td>
      <td className={CELL}><NodeState node={node} /></td>
      <td className={`${CELL} whitespace-nowrap text-[13px]`}>
        {node.talos || node.kubernetes ? (
          <>
            {node.talos && <div>Talos {node.talos}</div>}
            {node.kubernetes && <div>Kubernetes {node.kubernetes}</div>}
          </>
        ) : 'Unknown'}
      </td>
      <td className={`${CELL} whitespace-nowrap text-[13px]`}>
        {node.cpus !== undefined && <div>{node.cpus} CPUs</div>}
        {node.memoryBytes !== undefined && <div>{formatBytes(node.memoryBytes)}</div>}
      </td>
      <td className={`${CELL} text-[13px]`}>
        {node.dataVolume ? `${formatBytes(node.dataVolume.freeBytes)} free of ${formatBytes(node.dataVolume.sizeBytes)}` : 'Unknown'}
      </td>
      <td className={`${CELL} font-mono text-[13px]`}>{node.tags.length > 0 ? node.tags.join(', ') : '—'}</td>
    </tr>
  );
}

/** The nodes of the cluster with their role, status, versions, size, free space, tags and the roles they hold. */
export function NodeTable({ cluster }: Readonly<{ cluster: Cluster }>) {
  return (
    <div className="-mx-5 overflow-x-auto sm:mx-0">
      <table className="w-full min-w-[760px] border-collapse text-left text-sm">
        <thead className="text-xs uppercase tracking-[0.06em] text-content-subtle">
          <tr>
            {['Node', 'Role', 'Status', 'Versions', 'Size', 'Data volume', 'Tags'].map((h) => (
              <th key={h} scope="col" className={`${CELL} font-semibold`}>{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {cluster.nodes.map((node) => <NodeRow key={node.hostName} cluster={cluster} node={node} />)}
        </tbody>
      </table>
    </div>
  );
}
