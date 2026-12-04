import { useState } from 'react';
import { api, slowRequestTimeoutMs, timeoutSignal } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Dialog } from '../../components/Dialog';
import { Loading } from '../../components/Spinner';
import { StepIndicator } from '../../components/StepIndicator';
import { attempt, unreachable } from '../../setup/failure';
import { splitList } from '../../setup/validate';
import { JoinProgress } from './JoinProgress';
import { ConfirmStep, DetailsStep, ReachStep, type Entry, type Reached } from './NodeSteps';
import type { Cluster, NodePrefill } from './useCluster';

/** The most nodes a cluster has. */
export const maxNodes = 7;

const steps = ['Reach the node', 'Confirm the fingerprint', 'Node details', 'Progress'];
type Step = 'reach' | 'confirm' | 'details' | 'progress';
const stepIndex: Record<Step, number> = { reach: 0, confirm: 1, details: 2, progress: 3 };

type AddNodeDialogProps = Readonly<{
  cluster: Cluster;
  prefill?: NodePrefill;
  onStarted: () => void;
  onSetAddress: () => void;
  onClose: () => void;
}>;

/**
 * The request body of the nodes entered. The setup codes leave the browser only in this request and the probes, both
 * after the fingerprint was confirmed.
 */
function nodesBody(entries: readonly Entry[]) {
  return {
    nodes: entries.map((e) => ({
      address: e.address, code: e.code, fingerprint: e.probe.fingerprint, hostName: e.hostName.trim(),
      ...(e.staticAddress.trim() && { staticAddress: e.staticAddress.trim() }),
      ...(e.gateway.trim() && { gateway: e.gateway.trim() }),
      tags: splitList(e.tags),
    })),
  };
}

/** The first node entered takes the details of the node it replaces over what it reports itself. */
function withPrefill(entry: Entry, prefill: NodePrefill): Entry {
  return {
    ...entry, hostName: prefill.hostName, staticAddress: prefill.staticAddress || entry.staticAddress,
    gateway: prefill.gateway || entry.gateway, tags: prefill.tags,
  };
}

/** The progress of the addition that started with the first of hosts, once the cluster shows it in lower case. */
function Progress({ cluster, hosts, onClose }: Readonly<{ cluster: Cluster; hosts: string[]; onClose: () => void }>) {
  const join = cluster.join?.nodes[0]?.hostName === hosts[0]?.toLowerCase() ? cluster.join : undefined;
  return (
    <div>
      <p className="mb-4 text-sm text-content-muted">
        The nodes join one after the other. You can close this dialog: the Cluster page shows the progress too.
      </p>
      {join ? <JoinProgress join={join} release={cluster.release} /> : <Loading />}
      <div className="flex justify-end">
        <Button variant="secondary" onClick={onClose}>Close</Button>
      </div>
    </div>
  );
}

/**
 * Adds nodes: each is reached, its fingerprint confirmed before its setup code is sent, and its details entered;
 * several can be entered before they are added, then the dialog follows their joining. A node that replaces another
 * starts with the details of the replaced one.
 */
export function AddNodeDialog({ cluster, prefill, onStarted, onSetAddress, onClose }: AddNodeDialogProps) {
  const [entries, setEntries] = useState<Entry[]>([]);
  const [reached, setReached] = useState<Reached>();
  const [draft, setDraft] = useState<Entry>();
  const [step, setStep] = useState<Step>('reach');
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<string>();
  const addressInUse = cluster.addressChange?.step === 'done';
  const voting = cluster.nodes.filter((n) => n.role === 'voting').length;

  async function add(all: Entry[]) {
    setFailure(undefined);
    setBusy(true);
    const result = await attempt(() => api.POST('/cluster/nodes', { body: nodesBody(all), signal: timeoutSignal(slowRequestTimeoutMs) }));
    setBusy(false);
    if (!result) return setFailure(unreachable);
    if (!result.response.ok) return setFailure(result.error?.message ?? 'The nodes could not be added.');
    setEntries(all);
    setStep('progress');
    onStarted();
  }

  function another(entry: Entry) {
    setEntries([...entries, entry]);
    setDraft(undefined);
    setStep('reach');
  }

  if (!addressInUse) {
    return (
      <Dialog title="Add nodes" wide onCancel={onClose}>
        <Alert tone="warning">Set the cluster address before adding nodes: the nodes share it, and clients reach the cluster by it.</Alert>
        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
          <Button variant="secondary" onClick={onClose}>Cancel</Button>
          <Button onClick={onSetAddress}>Set the cluster address</Button>
        </div>
      </Dialog>
    );
  }

  return (
    <Dialog title="Add nodes" wide onCancel={onClose}>
      <StepIndicator steps={steps} current={stepIndex[step]} />
      {entries.length > 0 && step !== 'progress' && (
        <p className="mb-4 text-sm">Nodes to add: {entries.map((e) => e.hostName).join(', ')}</p>
      )}
      {failure && <Alert tone="error">{failure}</Alert>}
      {step === 'reach' && <ReachStep release={cluster.release} onCancel={onClose} onReached={(node) => { setReached(node); setStep('confirm'); }} />}
      {step === 'confirm' && reached && (
        <ConfirmStep reached={reached} onConfirmed={(entry) => { setDraft(prefill && entries.length === 0 ? withPrefill(entry, prefill) : entry); setStep('details'); }} onBack={() => setStep('reach')} />
      )}
      {step === 'details' && draft && (
        <DetailsStep entry={draft} nodes={cluster.nodes} votingBefore={voting + entries.length} count={entries.length + 1} busy={busy}
          canAddAnother={cluster.nodes.length + entries.length + 1 < maxNodes}
          onChange={setDraft} onAnother={() => another(draft)} onAdd={() => void add([...entries, draft])} onCancel={onClose} />
      )}
      {step === 'progress' && <Progress cluster={cluster} hosts={entries.map((e) => e.hostName.trim())} onClose={onClose} />}
    </Dialog>
  );
}
