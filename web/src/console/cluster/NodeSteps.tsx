import { useState, type SubmitEvent } from 'react';
import { api, slowRequestTimeoutMs, timeoutSignal } from '../../api/client';
import type { components } from '../../api/schema';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { ChoiceField } from '../../components/ChoiceField';
import { Field } from '../../components/Field';
import { attempt, unreachable } from '../../setup/failure';
import { isFqdn, isIpv4, isIpv4Cidr } from '../../setup/validate';
import { formatBytes } from '../shared/format';
import type { ClusterNode } from './useCluster';

export type Probe = components['schemas']['NodeProbeResult'];

/** A node reached at its setup address: the fingerprint of the certificate it presents, not yet confirmed. */
export type Reached = { address: string; fingerprint: string };

/** A node entered in the dialog: where it was reached, its setup code, what it reported and its details. */
export type Entry = {
  address: string;
  code: string;
  probe: Probe;
  hostName: string;
  staticAddress: string;
  gateway: string;
  tags: string;
};

const BUTTONS = 'flex flex-col-reverse gap-2 sm:flex-row sm:justify-end';

type ReachProps = Readonly<{ release?: string; onReached: (reached: Reached) => void; onCancel: () => void }>;

/** Reaches a fresh appliance at the setup address on its console and reads its certificate fingerprint. */
export function ReachStep({ release, onReached, onCancel }: ReachProps) {
  const [address, setAddress] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    setError(undefined);
    setBusy(true);
    const body = { address: address.trim() };
    const result = await attempt(() => api.POST('/cluster/nodes/fingerprint', { body, signal: timeoutSignal(slowRequestTimeoutMs) }));
    setBusy(false);
    if (!result) return setError(unreachable);
    if (!result.data) return setError(result.error?.message ?? 'The node could not be reached.');
    onReached({ address: body.address, fingerprint: result.data.fingerprint });
  }

  return (
    <form onSubmit={(event) => void submit(event)} noValidate>
      <p className="mb-4 text-sm text-content-muted">
        Boot a fresh appliance on the same network{release && <> from release {release} (ISO or disk image)</>}. Its console shows its setup address.
      </p>
      {error && <Alert tone="error">{error}</Alert>}
      <Field label="Setup address" name="setupAddress" value={address} placeholder="192.0.2.50" onChange={(e) => setAddress(e.target.value)} />
      <div className={BUTTONS}>
        <Button variant="secondary" onClick={onCancel}>Cancel</Button>
        <Button type="submit" busy={busy} disabled={!address.trim()}>Reach the node</Button>
      </div>
    </form>
  );
}

/** The smallest CPU count, memory and data volume among the voting nodes that report them. */
function smallestVoting(nodes: readonly ClusterNode[]) {
  const voting = nodes.filter((n) => n.role === 'voting');
  const least = (values: (number | undefined)[]) => {
    const known = values.filter((v): v is number => v !== undefined);
    return known.length > 0 ? Math.min(...known) : undefined;
  };
  return {
    cpus: least(voting.map((n) => n.cpus)),
    memoryBytes: least(voting.map((n) => n.memoryBytes)),
    dataBytes: least(voting.map((n) => n.dataVolume?.sizeBytes)),
  };
}

/** Whether the node is smaller than least, the smallest voting node, in CPUs, memory or data disk. */
function smaller(info: Probe['info'], least: ReturnType<typeof smallestVoting>) {
  const data = info.disks.find((d) => d.data)?.sizeBytes;
  return (least.cpus !== undefined && info.cpus < least.cpus) ||
    (least.memoryBytes !== undefined && info.memoryBytes < least.memoryBytes) ||
    (least.dataBytes !== undefined && data !== undefined && data < least.dataBytes);
}

type ConfirmProps = Readonly<{ reached: Reached; onConfirmed: (entry: Entry) => void; onBack: () => void }>;

/**
 * Shows the fingerprint the node presents; once the administrator confirmed it matches its console, signs in at the
 * node with its setup code over connections pinned to that fingerprint.
 */
export function ConfirmStep({ reached, onConfirmed, onBack }: ConfirmProps) {
  const [matches, setMatches] = useState(false);
  const [code, setCode] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    setError(undefined);
    setBusy(true);
    const body = { address: reached.address, code: code.trim(), fingerprint: reached.fingerprint };
    const result = await attempt(() => api.POST('/cluster/nodes/probe', { body, signal: timeoutSignal(slowRequestTimeoutMs) }));
    setBusy(false);
    if (!result) return setError(unreachable);
    if (!result.data) return setError(result.error?.message ?? 'The node could not be reached.');
    const network = result.data.info.network;
    onConfirmed({
      address: body.address, code: body.code, probe: result.data, hostName: network.hostName ?? '', staticAddress: network.address ?? '',
      gateway: network.gateway ?? '', tags: '',
    });
  }

  return (
    <form onSubmit={(event) => void submit(event)} noValidate>
      <p className="mb-2 text-sm">The node at {reached.address} presents the certificate fingerprint</p>
      <p className="mb-2 break-all rounded-md bg-surface-sunken px-3 py-2 font-mono text-[13px]">{reached.fingerprint}</p>
      <p className="mb-4 text-sm text-content-muted">Compare it with the fingerprint the node&apos;s console shows before you continue.</p>
      {error && <Alert tone="error">{error}</Alert>}
      <ChoiceField type="checkbox" label="The fingerprint matches the one on the node's console" checked={matches}
        onChange={(e) => setMatches(e.target.checked)} />
      <Field label="Setup code" name="setupCode" value={code} autoComplete="off" onChange={(e) => setCode(e.target.value)}
        hint="Sent to the node only after you confirmed its fingerprint." />
      <div className={`mt-4 ${BUTTONS}`}>
        <Button variant="secondary" onClick={onBack}>Back</Button>
        <Button type="submit" busy={busy} disabled={!matches || !code.trim()}>Continue</Button>
      </div>
    </form>
  );
}

type FactsProps = Readonly<{ info: Probe['info']; nodes: readonly ClusterNode[] }>;

/** What the node reports of itself beside the smallest voting node, with a warning when it is smaller. */
function NodeFacts({ info, nodes }: FactsProps) {
  const data = info.disks.find((d) => d.data);
  const least = smallestVoting(nodes);
  const leastParts = [
    least.cpus !== undefined && `${least.cpus} CPUs`,
    least.memoryBytes !== undefined && `${formatBytes(least.memoryBytes)} memory`,
    least.dataBytes !== undefined && `${formatBytes(least.dataBytes)} data volume`,
  ].filter(Boolean);
  return (
    <>
      <dl className="mb-4 grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-sm">
        <dt className="text-content-subtle">Release</dt>
        <dd className="m-0">{info.release} for {info.arch}, {info.installed ? 'installed' : 'running from the ISO'}</dd>
        <dt className="text-content-subtle">Size</dt>
        <dd className="m-0">{info.cpus} CPUs, {formatBytes(info.memoryBytes)} memory{data && `, ${formatBytes(data.sizeBytes)} data disk`}</dd>
        {leastParts.length > 0 && <><dt className="text-content-subtle">Smallest voting node</dt><dd className="m-0">{leastParts.join(', ')}</dd></>}
        {info.network.address && <><dt className="text-content-subtle">Network</dt><dd className="m-0 font-mono">{info.network.address}</dd></>}
      </dl>
      {smaller(info, least) && (
        <Alert tone="warning">The node is smaller than the smallest voting node of the cluster. Nodes should have similar sizes.</Alert>
      )}
    </>
  );
}

/** What joining as the node at position votingBefore among the voting nodes means. */
function roleText(votingBefore: number) {
  if (votingBefore >= 3) return 'The node joins as a worker: it runs workloads and holds no platform data.';
  if (votingBefore === 1) {
    return 'The node joins as the second voting node. Once it has joined, the cluster depends on both voting nodes: losing either stops the cluster until it is back. Add a third voting node soon.';
  }
  if (votingBefore === 2) {
    return 'The node joins as the third voting node. Once it is ready, the platform is resized for three voting nodes, which interrupts ILM for about a minute.';
  }
  return 'The node joins as a voting node.';
}

type Errors = Partial<Record<'hostName' | 'staticAddress' | 'gateway', string>>;

function problems(entry: Entry): Errors {
  const found: Errors = {};
  if (!isFqdn(entry.hostName.trim())) found.hostName = 'Enter a fully qualified host name such as ilm2.example.com.';
  if (entry.staticAddress.trim() && !isIpv4Cidr(entry.staticAddress.trim())) {
    found.staticAddress = 'Enter the static address in CIDR notation, such as 192.0.2.12/24.';
  }
  if (entry.gateway.trim() && !isIpv4(entry.gateway.trim())) found.gateway = 'Enter the IPv4 address of the gateway.';
  return found;
}

type DetailsProps = Readonly<{
  entry: Entry;
  nodes: readonly ClusterNode[];
  votingBefore: number;
  count: number;
  canAddAnother: boolean;
  busy: boolean;
  onChange: (entry: Entry) => void;
  onAnother: () => void;
  onAdd: () => void;
  onCancel: () => void;
}>;

/**
 * What the node reports, and its host name, static address, gateway and tags; its role follows from the cluster and
 * is shown.
 */
export function DetailsStep({ entry, nodes, votingBefore, count, canAddAnother, busy, onChange, onAnother, onAdd, onCancel }: DetailsProps) {
  const [errors, setErrors] = useState<Errors>({});
  const edit = (field: keyof Entry) => (e: { target: { value: string } }) => onChange({ ...entry, [field]: e.target.value });

  function checked(next: () => void) {
    const found = problems(entry);
    setErrors(found);
    if (Object.keys(found).length === 0) next();
  }

  return (
    <div>
      <NodeFacts info={entry.probe.info} nodes={nodes} />
      <Alert tone={votingBefore === 1 ? 'warning' : 'info'}>{roleText(votingBefore)}</Alert>
      <Field label="Host name" name="hostName" value={entry.hostName} error={errors.hostName} onChange={edit('hostName')} />
      <Field label="Static address" name="staticAddress" value={entry.staticAddress} error={errors.staticAddress} onChange={edit('staticAddress')}
        hint="Prefilled from DHCP; reserve a DHCP address for the node, or enter a free one." />
      <Field label="Gateway" name="gateway" value={entry.gateway} error={errors.gateway} onChange={edit('gateway')} />
      <Field label="Tags" name="tags" value={entry.tags} onChange={edit('tags')} hint="Short names that place connectors on the node, separated by commas." />
      <div className={BUTTONS}>
        <Button variant="secondary" onClick={onCancel}>Cancel</Button>
        {canAddAnother && <Button variant="secondary" onClick={() => checked(onAnother)}>Add another node</Button>}
        <Button busy={busy} onClick={() => checked(onAdd)}>{count === 1 ? 'Add 1 node' : `Add ${count} nodes`}</Button>
      </div>
    </div>
  );
}
