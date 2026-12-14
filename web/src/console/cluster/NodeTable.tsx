import { useState, type ReactNode } from 'react';
import { Badge } from '../../components/Badge';
import { formatBytes } from '../shared/format';
import { Button } from '../../components/Button';
import type { Ask } from './NodeActionDialog';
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

/** Security findings worth seeing without opening the details; Secure Boot only counts as one on a node that booted a Secure Boot-capable image. */
function securityLines(node: ClusterNode) {
  return [
    node.secureBoot === 'disabled' && node.pcrKeyFingerprint && 'Secure Boot disabled',
    node.encryption === 'node-key' && 'Volumes protected by a node key',
    node.encryption === 'none' && 'Unencrypted',
  ].filter((l): l is string => !!l);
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
      {node.maintenance && <div className="mt-1"><Badge tone="wait">Maintenance</Badge></div>}
      {problems.map((p) => <div key={p} className={NOTE}>{p}</div>)}
      {securityLines(node).map((l) => <div key={l} className="mt-1 text-[13px] text-warning">{l}</div>)}
    </>
  );
}

/** Secure Boot as the node reports it; only an enforcing node reads "Enabled", and one that is not is flagged. */
function SecureBoot({ node }: Readonly<{ node: ClusterNode }>) {
  switch (node.secureBoot) {
    case 'enabled':
      return <Badge tone="ok">Enabled</Badge>;
    case 'disabled':
      return (
        <>
          <Badge tone="wait">Disabled</Badge>
          {/* Only Secure Boot media carry a PCR key, so it marks the image the node booted. */}
          {node.pcrKeyFingerprint
            ? <div className="mt-1 text-[13px] text-warning">Secure Boot-capable image running with Secure Boot disabled</div>
            : <div className={NOTE}>Secure Boot is not enforced on this node.</div>}
        </>
      );
    default:
      return <Badge tone="muted">Unknown</Badge>;
  }
}

/** How the node's volumes are protected; a node-key node is flagged, as a copy of its virtual disk opens them. */
function Encryption({ node }: Readonly<{ node: ClusterNode }>) {
  switch (node.encryption) {
    case 'tpm':
      return <Badge tone="ok">TPM</Badge>;
    case 'node-key':
      return (
        <>
          <Badge tone="wait">Node key</Badge>
          <div className={NOTE}>disk not protected against theft of the virtual disk</div>
        </>
      );
    case 'none':
      return <Badge tone="bad">Unencrypted</Badge>;
    default:
      return <Badge tone="muted">Unknown</Badge>;
  }
}

const SMALL = '!h-8 !px-3 !text-[13px]';

/** The actions a node offers: Replace only for a node that is down. */
function NodeActions({ node, locked, onAsk }: Readonly<{ node: ClusterNode; locked: boolean; onAsk: (ask: Ask) => void }>) {
  const offered: [string, Ask][] = [
    node.maintenance ? ['Undrain', { action: 'undrain', node }] : ['Drain', { action: 'drain', node }],
    ['Reboot', { action: 'reboot', node }],
    ['Shut down', { action: 'shutdown', node }],
    ['Remove', { action: 'remove', node }],
    ...(node.ready ? [] : [['Replace', { action: 'replace', node }] as [string, Ask]]),
  ];
  return (
    <div className="flex flex-wrap gap-1.5">
      {offered.map(([label, ask]) => (
        <Button key={label} variant="secondary" className={SMALL} disabled={locked} aria-label={`${label} ${node.hostName}`} onClick={() => onAsk(ask)}>
          {label}
        </Button>
      ))}
    </div>
  );
}

type Handlers = { onAsk: (ask: Ask) => void; onEditTags: (node: ClusterNode) => void };
type RowProps = Readonly<{ cluster: Cluster; node: ClusterNode; locked: boolean } & Handlers>;

function Entry({ term, children }: Readonly<{ term: string; children: ReactNode }>) {
  return (
    <div>
      <dt className="text-xs uppercase tracking-[0.06em] text-content-subtle">{term}</dt>
      <dd className="mt-1 text-[13px]">{children}</dd>
    </div>
  );
}

function NodeDetails({ node, locked, onAsk, onEditTags }: Readonly<{ node: ClusterNode; locked: boolean } & Handlers>) {
  return (
    <>
      <dl className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <Entry term="Versions">
          {node.talos || node.kubernetes ? (
            <>
              {node.talos && <div>Talos {node.talos}</div>}
              {node.kubernetes && <div>Kubernetes {node.kubernetes}</div>}
            </>
          ) : 'Unknown'}
        </Entry>
        <Entry term="Size">
          {node.cpus !== undefined && <div>{node.cpus} CPUs</div>}
          {node.memoryBytes !== undefined && <div>{formatBytes(node.memoryBytes)}</div>}
        </Entry>
        <Entry term="Secure Boot"><SecureBoot node={node} /></Entry>
        <Entry term="Encryption"><Encryption node={node} /></Entry>
        <Entry term="Tags">
          <div className="font-mono">{node.tags.length > 0 ? node.tags.join(', ') : '—'}</div>
          <Button variant="secondary" className={`mt-1.5 ${SMALL}`} aria-label={`Edit the tags of ${node.hostName}`} onClick={() => onEditTags(node)}>Edit</Button>
        </Entry>
      </dl>
      <div className="mt-4"><NodeActions node={node} locked={locked} onAsk={onAsk} /></div>
    </>
  );
}

function NodeRow({ cluster, node, locked, onAsk, onEditTags }: RowProps) {
  const [open, setOpen] = useState(false);
  const detailsId = `node-details-${node.hostName}`;
  return (
    <>
      <tr className="border-t border-divider">
        <td className={`${CELL} [overflow-wrap:anywhere]`}>
          <div className="font-medium">{node.hostName}</div>
          {node.address && <div className="font-mono text-[13px] text-content-muted">{node.address}</div>}
          {markers(cluster, node).map((m) => <div key={m} className="mt-1"><Badge tone="muted">{m}</Badge></div>)}
        </td>
        <td className={CELL}>{node.role === 'voting' ? 'Voting' : 'Worker'}</td>
        <td className={CELL}><NodeState node={node} /></td>
        <td className={`${CELL} text-[13px]`}>
          {node.dataVolume ? `${formatBytes(node.dataVolume.freeBytes)} free of ${formatBytes(node.dataVolume.sizeBytes)}` : 'Unknown'}
        </td>
        <td className={CELL}>
          <Button
            variant="secondary"
            className={SMALL}
            aria-expanded={open}
            aria-controls={detailsId}
            aria-label={`${open ? 'Hide' : 'Show'} details of ${node.hostName}`}
            onClick={() => setOpen(!open)}
          >
            Details <span aria-hidden="true">{open ? '▴' : '▾'}</span>
          </Button>
        </td>
      </tr>
      {open && (
        <tr id={detailsId} className="bg-surface-sunken">
          <td colSpan={5} className="px-3 py-3">
            <NodeDetails node={node} locked={locked} onAsk={onAsk} onEditTags={onEditTags} />
          </td>
        </tr>
      )}
    </>
  );
}

type TableProps = Readonly<{ cluster: Cluster; locked: boolean } & Handlers>;

/**
 * The nodes of the cluster with their role, status, free space and the roles they hold; opening a node shows its versions, size, Secure Boot state,
 * volume encryption, tags and the actions on it, which are off while locked; tags can be edited at any time.
 */
export function NodeTable({ cluster, locked, onAsk, onEditTags }: TableProps) {
  return (
    <div className="overflow-x-auto">
      <table className="w-full border-collapse text-left text-sm">
        <thead className="text-xs uppercase tracking-[0.06em] text-content-subtle">
          <tr>
            {['Node', 'Role', 'Status', 'Data volume', 'Details'].map((h) => (
              <th key={h} scope="col" className={`${CELL} font-semibold`}>{h}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {cluster.nodes.map((node) => <NodeRow key={node.hostName} cluster={cluster} node={node} locked={locked} onAsk={onAsk} onEditTags={onEditTags} />)}
        </tbody>
      </table>
    </div>
  );
}
