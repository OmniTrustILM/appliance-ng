import type { components } from '../../api/schema';
import { Alert } from '../../components/Alert';
import { ConfirmDialog } from '../../components/ConfirmDialog';
import { nodeStepText, systemStepOrder, systemStepText, updateFailureText } from './reasons';

type Bundle = components['schemas']['UpdateBundle'];
type Progress = components['schemas']['UpdateProgress'];
type NodeProgress = components['schemas']['NodeUpdateProgress'];

/** The step after which the way back is a restore onto a fresh appliance. */
const pointOfNoReturnStep = 'kubernetes';

const freshAppliance = 'restore the backup taken first onto a fresh appliance of the previous release';

/** The steps of a system update: those done, the one it is at, and the point of no return. */
function Steps({ update }: Readonly<{ update: Progress }>) {
  const at = update.step === 'done' ? systemStepOrder.length : systemStepOrder.indexOf(update.step as (typeof systemStepOrder)[number]);
  return (
    <ol aria-label="Steps of the system update" className="mb-3 mt-0 list-none p-0 text-content-muted">
      {systemStepOrder.map((step, i) => (
        <li key={step} aria-current={i === at ? 'step' : undefined} className={i === at ? 'font-semibold text-content' : undefined}>
          {i < at ? '✓ ' : ''}{systemStepText(step)}
          {step === pointOfNoReturnStep && ' (point of no return)'}
        </li>
      ))}
    </ol>
  );
}

/** The progress of a system update on each node of a cluster, in the order it updates them. */
function Nodes({ nodes }: Readonly<{ nodes?: NodeProgress[] }>) {
  if (!nodes?.length) return null;
  return (
    <ul aria-label="Nodes of the system update" className="mb-3 mt-0 list-none p-0 text-content-muted">
      {nodes.map((node) => (
        <li key={node.name}>
          {node.done ? '✓ ' : ''}{node.name}: {nodeStepText(node.step, node.done)}
        </li>
      ))}
    </ul>
  );
}

/** The way back once an update is past the point of no return. */
function PointOfNoReturn({ update }: Readonly<{ update: Progress }>) {
  if (!update.pointOfNoReturn) return null;
  return (
    <Alert tone="warning">
      The update is past the point of no return: it can no longer be undone. The way back is to {freshAppliance}; data changed since that backup is lost then.
    </Alert>
  );
}

/** The step a system update failed at. A failure that rolled Talos back is recorded at the rollback it led to: a
 * failed health check names the health check, any other failure of a node of a cluster the Talos step. */
function failedStep(update: Progress) {
  if (update.message === 'healthCheckFailed') return 'health';
  const rollbackFailures = ['talosRollbackFailed', 'rollbackMajorityAtRisk', 'rollbackClusterNotReady', 'rollbackDrainFailed'];
  if (update.step === 'rolledBack' && !rollbackFailures.includes(update.message ?? '')) return 'talos';
  return update.step;
}

/** The latest system update: the steps and the one it is at, how it completed, or why it failed. */
export function SystemStatus({ update }: Readonly<{ update: Progress }>) {
  const backup = update.backup ? ` The backup ${update.backup} was taken before it.` : '';
  if (update.step === 'done') return <Alert tone="success">The system was updated to {update.to}.</Alert>;
  if (update.message) {
    const step = failedStep(update);
    return (
      <>
        <Alert tone="error">
          The update to {update.to} failed while {systemStepText(step)}. {updateFailureText(update.message)}{backup}
        </Alert>
        <Nodes nodes={update.nodes} />
        <PointOfNoReturn update={update} />
      </>
    );
  }
  return (
    <>
      <Alert tone="info" busy>
        Updating the system from {update.from} to {update.to}: {systemStepText(update.step)}…{backup}
      </Alert>
      <Steps update={update} />
      <Nodes nodes={update.nodes} />
      <PointOfNoReturn update={update} />
    </>
  );
}

/** What a system update interrupts, by the number of voting nodes: nothing of ILM with three or more, which are updated
 * one at a time; with two, the cluster while each voting node reboots; on one node, about ten minutes of everything. */
function Downtime({ votingNodes = 1 }: Readonly<{ votingNodes?: number }>) {
  if (votingNodes >= 3) {
    return (
      <p className="m-0 mb-2">
        ILM stays available: the nodes are updated one at a time, about 3 to 4 minutes each, the node the manager leads from last. The console is
        interrupted briefly while the manager moves to another node; this page then asks you to sign in again.
      </p>
    );
  }
  if (votingNodes === 2) {
    return (
      <Alert tone="warning">
        The cluster has two voting nodes: while each of them reboots, etcd stops, and with it the cluster, ILM and the console, as on a single node.
        The nodes are updated one at a time, about 3 to 4 minutes each. This page waits for the appliance and asks you to sign in again once it is back.
      </Alert>
    );
  }
  return (
    <p className="m-0 mb-2">
      Expect about 10 minutes of downtime: the manager restarts, then the node reboots. The console is back 2 to 3 minutes after the reboot; the
      add-ons and ILM need 3 to 5 minutes more. This page waits for the appliance and asks you to sign in again once it is back.
    </p>
  );
}

type SystemConfirmProps = Readonly<{ bundle: Bundle; votingNodes?: number; onConfirm: () => void; onCancel: () => void }>;

/** What undoes a system update, and when it no longer can: on a cluster, once every node passed its check. */
function Undo({ votingNodes = 1 }: Readonly<{ votingNodes?: number }>) {
  const noUndo = `there is no undo: the way back is to ${freshAppliance}, and data changed after the backup is lost then.`;
  if (votingNodes > 1) {
    return (
      <p className="m-0">
        If a node does not come back healthy on the new Talos, it and the nodes updated before it are rolled back, and the appliance runs the previous
        release. Once every node is healthy on the new Talos, the point of no return, {noUndo}
      </p>
    );
  }
  return (
    <p className="m-0">
      If the node does not come back healthy on the new Talos, Talos is rolled back and the appliance runs the previous release. Once the node is
      healthy on the new Talos, the point of no return, {noUndo}
    </p>
  );
}

/** Asks before a system update, saying what it interrupts. */
export function SystemConfirm({ bundle, votingNodes, onConfirm, onCancel }: SystemConfirmProps) {
  return (
    <ConfirmDialog title={`Install system ${bundle.version}?`} confirmLabel="Install and restart" onConfirm={onConfirm} onCancel={onCancel}>
      <Downtime votingNodes={votingNodes} />
      <p className="m-0 mb-2">
        The appliance takes a backup to every backup target first; the update starts only once it has completed, and stops if the backup fails.
      </p>
      <Undo votingNodes={votingNodes} />
    </ConfirmDialog>
  );
}
