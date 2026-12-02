import { useEffect, useState } from 'react';
import { Link } from 'react-router';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Card } from '../../components/Card';
import { PageHeading } from '../../components/PageHeading';
import { PageWidth } from '../../components/PageWidth';
import { Loading } from '../../components/Spinner';
import { AddNodeDialog, maxNodes } from './AddNodeDialog';
import { AddressCard, focusAddressField } from './AddressCard';
import { JoinProgress } from './JoinProgress';
import { NodeTable } from './NodeTable';
import { addressChanging, joinRunning, useCluster, type Cluster } from './useCluster';

const LINK = 'text-brand hover:underline';

/** The problems of the nodes, each with the host names it concerns. */
function problems(cluster: Cluster) {
  const named = (text: string, hosts: string[]) => (hosts.length > 0 ? [`${text}: ${hosts.join(', ')}`] : []);
  const hosts = (test: (n: Cluster['nodes'][number]) => boolean) => cluster.nodes.filter(test).map((n) => n.hostName);
  return [
    ...named('not ready', hosts((n) => !n.ready)),
    ...named('etcd member not healthy', hosts((n) => n.role === 'voting' && !n.etcdHealthy)),
    ...named('copies behind', hosts((n) => n.copyBehind)),
    ...named('configuration pending', hosts((n) => n.configPending)),
  ];
}

/** The health of the cluster, the two-voting-node stopover and the recovery kit to issue again. */
function ClusterWarnings({ cluster }: Readonly<{ cluster: Cluster }>) {
  const found = cluster.health?.status === 'False' ? problems(cluster) : [];
  const voting = cluster.nodes.filter((n) => n.role === 'voting').length;
  return (
    <>
      {found.length > 0 && (
        <Alert tone="warning" title="The cluster is not healthy">
          <span className="block">{found.join('; ')}.</span>
        </Alert>
      )}
      {voting === 2 && (
        <Alert tone="warning">The cluster has two voting nodes: losing either one stops the cluster until it is back. Add a third voting node.</Alert>
      )}
      {cluster.kitReissueRecommended && (
        <Alert tone="warning">
          The cluster address or the voting nodes changed since the recovery kit was issued, so its break-glass access points elsewhere.
          Issue the recovery kit again. <Link className={LINK} to="/recovery-kit">Open the recovery kit page</Link>
        </Alert>
      )}
    </>
  );
}

/** The nodes of the cluster, the address it is reached at, and the addition of nodes, refreshed every few seconds. */
export function ClusterPage() {
  const { cluster, error, refresh } = useCluster();
  const [adding, setAdding] = useState(false);
  const [toAddress, setToAddress] = useState(0);
  // A leader change moves the console to another node: the appliance not answering is expected then.
  const moving = !!error && (joinRunning(cluster?.join) || addressChanging(cluster?.addressChange));
  const busy = joinRunning(cluster?.join) || addressChanging(cluster?.addressChange);

  // Runs after the dialog closed and gave focus back to its opener.
  useEffect(() => {
    if (toAddress > 0) focusAddressField();
  }, [toAddress]);

  function setAddress() {
    setAdding(false);
    setToAddress((n) => n + 1);
  }

  const addButton = cluster && (
    <Button onClick={() => setAdding(true)} disabled={busy || cluster.nodes.length >= maxNodes}>Add node</Button>
  );

  return (
    <PageWidth wide>
      <Card actions={addButton}>
        <PageHeading title="Cluster" lead="The nodes of the appliance and the roles they hold. Refreshed every five seconds." />
        {moving && (
          <Alert tone="info" busy>
            The console is reconnecting: the manager may be moving to another node. This page waits until it is back, then asks you to sign in again.
          </Alert>
        )}
        {error && !moving && <Alert tone="error">{error}</Alert>}
        {!cluster && !error && <Loading />}
        {cluster && (
          <>
            <ClusterWarnings cluster={cluster} />
            <NodeTable cluster={cluster} />
          </>
        )}
      </Card>
      {cluster?.join && !adding && (
        <section aria-label="Adding nodes" className="mt-6">
          <Card>
            <h2 className="mb-3 text-lg font-semibold">Adding nodes</h2>
            <JoinProgress join={cluster.join} release={cluster.release} />
          </Card>
        </section>
      )}
      {cluster && (
        <div className="mt-6">
          <AddressCard cluster={cluster} onChanged={refresh} />
        </div>
      )}
      {adding && cluster && <AddNodeDialog cluster={cluster} onStarted={refresh} onSetAddress={setAddress} onClose={() => setAdding(false)} />}
    </PageWidth>
  );
}
