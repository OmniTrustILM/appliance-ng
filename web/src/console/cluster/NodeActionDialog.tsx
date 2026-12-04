import { useState } from 'react';
import { api, slowRequestTimeoutMs, timeoutSignal } from '../../api/client';
import { Alert } from '../../components/Alert';
import { ConfirmDialog } from '../../components/ConfirmDialog';
import { attempt, unreachable } from '../../setup/failure';
import { actionRefusalText } from './reasons';
import type { Cluster, ClusterNode } from './useCluster';

export type NodeActionName = 'drain' | 'undrain' | 'reboot' | 'shutdown' | 'remove' | 'replace';

/** An action the administrator asked for: on a node, or on the whole cluster when there is none. */
export type Ask = { action: NodeActionName; node: ClusterNode } | { action: 'shutdownCluster'; node?: undefined };

type Wording = { title: string; button: string; text: string };

/** The wording of each action's confirmation; a voting node is drained before it is rebooted or shut down. */
function wording(ask: Ask): Wording {
  const host = ask.node?.hostName;
  const voting = ask.node?.role === 'voting';
  const drained = voting ? 'The node is drained first. ' : '';
  switch (ask.action) {
    case 'drain':
      return {
        title: `Drain ${host}?`, button: 'Drain',
        text: 'The pods on the node are evicted and it takes no new ones. If the node runs the database primary, the manager moves the database primary to a replica first. Pods that a PodDisruptionBudget protects can hold the drain for up to 10 minutes.',
      };
    case 'undrain':
      return { title: `Undrain ${host}?`, button: 'Undrain', text: 'The node takes pods again.' };
    case 'reboot':
      return { title: `Reboot ${host}?`, button: 'Reboot', text: `${drained}The node is unavailable until it is back, which takes a few minutes.` };
    case 'shutdown':
      return { title: `Shut ${host} down?`, button: 'Shut down', text: `${drained}The node stays down until someone starts it.` };
    case 'remove':
      return {
        title: `Remove ${host}?`, button: 'Remove',
        text: 'The node is drained, the platform copies on it move away and its etcd member is removed. Then Talos resets the node, which wipes its disks and returns it to setup. This cannot be undone.',
      };
    case 'replace':
      return {
        title: `Replace ${host}?`, button: 'Replace',
        text: 'For a node that is down and will not come back. Its etcd member and Kubernetes node are removed without reaching it and its platform copies are deleted. Then Add node opens with its details, to add the new node.',
      };
    default:
      return {
        title: 'Shut the cluster down?', button: 'Shut down cluster',
        text: 'Stops the workers first, then the voting nodes. ILM and the console stay unavailable until someone starts the nodes again.',
      };
  }
}

/** The warning for removing or replacing a voting node that leaves two voting nodes or fewer. */
function toleranceWarning(ask: Ask, cluster: Cluster) {
  if ((ask.action !== 'remove' && ask.action !== 'replace') || ask.node?.role !== 'voting') return undefined;
  const left = cluster.nodes.filter((n) => n.role === 'voting').length - 1;
  if (left < 1 || left > 2) return undefined;
  return `The cluster will have ${left} voting node${left === 1 ? '' : 's'} left and will not be fault tolerant: losing a voting node stops the cluster until it is back.`;
}

/** The announcement for removing a voting node that takes the cluster below three voting nodes, which shrinks the platform. */
function shrinkNotice(ask: Ask, cluster: Cluster) {
  if (ask.action !== 'remove' || ask.node.role !== 'voting') return undefined;
  if (cluster.nodes.filter((n) => n.role === 'voting').length !== 3) return undefined;
  return 'The cluster drops below three voting nodes, so the platform shrinks: ILM is interrupted for a few minutes.';
}

function post(ask: Ask) {
  const signal = timeoutSignal(slowRequestTimeoutMs);
  if (!ask.node) return api.POST('/cluster/shutdown', { body: { confirm: true }, signal });
  return api.POST('/cluster/nodes/{name}/{action}', {
    params: { path: { name: ask.node.hostName, action: ask.action } }, body: { confirm: true }, signal,
  });
}

type DialogProps = Readonly<{
  ask: Ask;
  cluster: Cluster;
  onStarted: () => void;
  onFailed: (message: string) => void;
  onCancel: () => void;
}>;

/** Asks to confirm a node action, then starts it; the page shows its progress. */
export function NodeActionDialog({ ask, cluster, onStarted, onFailed, onCancel }: DialogProps) {
  const [busy, setBusy] = useState(false);
  const { title, button, text } = wording(ask);
  const warning = toleranceWarning(ask, cluster);
  const shrink = shrinkNotice(ask, cluster);

  async function confirm() {
    if (busy) return;
    setBusy(true);
    // Closes before the answer, which would otherwise close a confirmation opened meanwhile.
    onCancel();
    const result = await attempt(() => post(ask));
    if (!result) return onFailed(unreachable);
    if (!result.response.ok) return onFailed(actionRefusalText(result.error?.code, result.error?.message));
    onStarted();
  }

  return (
    <ConfirmDialog title={title} confirmLabel={button} onConfirm={() => void confirm()} onCancel={onCancel}>
      <p>{text}</p>
      {warning && <div className="mt-3"><Alert tone="warning">{warning}</Alert></div>}
      {shrink && <div className="mt-3"><Alert tone="warning">{shrink}</Alert></div>}
    </ConfirmDialog>
  );
}
