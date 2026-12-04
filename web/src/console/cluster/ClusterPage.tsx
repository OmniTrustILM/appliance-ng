import { useEffect, useRef, useState } from 'react';
import { Link } from 'react-router';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Card } from '../../components/Card';
import { PageHeading } from '../../components/PageHeading';
import { PageWidth } from '../../components/PageWidth';
import { Loading } from '../../components/Spinner';
import { AddNodeDialog, maxNodes } from './AddNodeDialog';
import { AddressCard, focusAddressField } from './AddressCard';
import { ActionProgress } from './ActionProgress';
import { JoinProgress } from './JoinProgress';
import { NodeActionDialog, type Ask } from './NodeActionDialog';
import { NodeTable } from './NodeTable';
import { TagsDialog } from './TagsDialog';
import { actionRunning, addressChanging, joinRunning, replacedNode, useCluster, type Cluster, type ClusterNode } from './useCluster';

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

/** The nodes of the cluster, the address it is reached at, the addition of nodes and the actions on them, refreshed every few seconds. */
export function ClusterPage() {
  const { cluster, error, refresh } = useCluster();
  // Add node for a new node, or for the one that takes a replaced node's place, prefilled with its details.
  const [adding, setAdding] = useState<'node' | 'replacement'>();
  const [tagging, setTagging] = useState<ClusterNode>();
  const [toAddress, setToAddress] = useState(0);
  // A leader change moves the console to another node: the appliance not answering is expected then.
  const [asking, setAsking] = useState<Ask>();
  const [refused, setRefused] = useState<string>();
  const acting = actionRunning(cluster?.action);
  const moving = !!error && (joinRunning(cluster?.join) || addressChanging(cluster?.addressChange) || acting);
  const busy = joinRunning(cluster?.join) || addressChanging(cluster?.addressChange) || acting;
  const replaced = cluster && replacedNode(cluster);
  const wasActing = useRef(false);
  // A replace submitted on this page counts as running until the page reads the cluster again, as it can finish first.
  const replaceSubmitted = useRef(false);
  const actionBox = useRef<HTMLElement>(null);
  // The button of a started action is off while it runs, so the focus moves on to its progress.
  const [toAction, setToAction] = useState(false);

  // The replace that finished while the page watched leads on to the node that takes the replaced one's place.
  useEffect(() => {
    if ((wasActing.current || replaceSubmitted.current) && !acting && replaced) setAdding('replacement');
    if (cluster) {
      wasActing.current = acting;
      replaceSubmitted.current = false;
    }
  }, [cluster, acting, replaced]);

  // Runs after the dialog closed and gave focus back to its opener, once the action shows.
  useEffect(() => {
    if (!toAction || !actionBox.current) return;
    actionBox.current.focus();
    setToAction(false);
  }, [toAction, cluster]);

  function started() {
    replaceSubmitted.current = asking?.action === 'replace';
    setToAction(true);
    refresh();
  }

  // Runs after the dialog closed and gave focus back to its opener.
  useEffect(() => {
    if (toAddress > 0) focusAddressField();
  }, [toAddress]);

  function setAddress() {
    setAdding(undefined);
    setToAddress((n) => n + 1);
  }

  function ask(next: Ask) {
    setRefused(undefined);
    setAsking(next);
  }

  const buttons = cluster && (
    <div className="flex gap-2">
      <Button variant="secondary" onClick={() => ask({ action: 'shutdownCluster' })} disabled={busy}>Shut down cluster</Button>
      <Button onClick={() => setAdding('node')} disabled={busy || cluster.nodes.length >= maxNodes}>Add node</Button>
    </div>
  );

  return (
    <PageWidth wide>
      <Card actions={buttons}>
        <PageHeading title="Cluster" lead="The nodes of the appliance and the roles they hold. Refreshed every five seconds." />
        {moving && (
          <Alert tone="info" busy>
            The console is reconnecting: the manager may be moving to another node. This page waits until it is back, then asks you to sign in again.
          </Alert>
        )}
        {error && !moving && <Alert tone="error">{error}</Alert>}
        {refused && <Alert tone="error">{refused}</Alert>}
        {!cluster && !error && <Loading />}
        {cluster && (
          <>
            <ClusterWarnings cluster={cluster} />
            <NodeTable cluster={cluster} locked={busy} onAsk={ask} onEditTags={setTagging} />
          </>
        )}
      </Card>
      {cluster?.action && (
        <section ref={actionBox} tabIndex={-1} aria-label="Node action" className="mt-6 outline-none">
          <Card>
            <h2 className="mb-3 text-lg font-semibold">Node action</h2>
            <ActionProgress action={cluster.action} onAddNode={replaced ? () => setAdding('replacement') : undefined} />
          </Card>
        </section>
      )}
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
      {asking && cluster && (
        <NodeActionDialog ask={asking} cluster={cluster} onStarted={started} onFailed={setRefused} onCancel={() => setAsking(undefined)} />
      )}
      {adding && cluster && (
        <AddNodeDialog cluster={cluster} prefill={adding === 'replacement' ? replaced : undefined} onStarted={refresh} onSetAddress={setAddress}
          onClose={() => setAdding(undefined)} />
      )}
      {tagging && <TagsDialog node={tagging} onSaved={refresh} onClose={() => setTagging(undefined)} />}
    </PageWidth>
  );
}
