import { useState, type SubmitEvent } from 'react';
import { api, timeoutSignal } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Card } from '../../components/Card';
import { ChoiceField } from '../../components/ChoiceField';
import { Field } from '../../components/Field';
import { attempt, unreachable } from '../../setup/failure';
import { addressFailureText, addressStepText } from './reasons';
import { addressChanging, joinRunning, type AddressChange, type Cluster } from './useCluster';

type Kind = 'virtual' | 'external';
type Field = 'virtual' | 'console' | 'external' | 'externalAddress';
type Errors = Partial<Record<Field | 'form', string>>;
const fields: string[] = ['virtual', 'console', 'external', 'externalAddress'] satisfies Field[];

const host = (a?: Cluster['address']) => a?.virtual ?? a?.external ?? '';

function ChangeState({ change }: Readonly<{ change: AddressChange }>) {
  const to = host(change.address);
  if (change.failure) {
    return <Alert tone="error">Setting the cluster address to {to} failed while {addressStepText(change.step)}. {addressFailureText(change.failure)}</Alert>;
  }
  if (change.step === 'done') return null;
  return (
    <Alert tone="info" busy>
      {`Setting the cluster address to ${to}: ${addressStepText(change.step)}… The change restarts the API servers once, for about 40 seconds.`}
    </Alert>
  );
}

const held = (holder?: string) => (holder ? `, held by ${holder}.` : ', which no node holds right now.');

/** The addresses in use, the nodes that hold virtual ones and where DNS should point. */
function InUse({ cluster }: Readonly<{ cluster: Cluster }>) {
  const change = cluster.addressChange;
  const address = change?.step === 'done' ? host(change.address) : '';
  if (!address) {
    return <p className="mb-5 text-content-muted">No cluster address is set: clients reach the first node at its own address. Set one before adding nodes.</p>;
  }
  const consoleAt = change?.address.console;
  if (!change?.address.virtual) {
    return (
      <>
        <p className="mb-1 text-sm">The cluster is reached at <span className="font-mono">{address}</span>, an external name.</p>
        <p className="mb-5 text-sm text-content-muted">
          Point the ILM host name at {address} in DNS; the console is the same name on port 8443. {address} must reach the voting nodes only.
          The nodes&apos; own addresses keep answering.
        </p>
      </>
    );
  }
  return (
    <>
      <p className="mb-1 text-sm">
        The cluster is reached at <span className="font-mono">{address}</span>, a virtual address{held(cluster.holder)}
        {consoleAt && <> The console is reached at <span className="font-mono">{consoleAt}</span>{held(cluster.consoleHolder)}</>}
      </p>
      <p className="mb-5 text-sm text-content-muted">
        {consoleAt
          ? `Point ILM's host name at ${address} and the console's own host name at ${consoleAt} in DNS. ILM and the console cannot share one host name.`
          : `Point the ILM host name at ${address} in DNS.`}
        {' '}The nodes&apos; own addresses keep answering.
      </p>
    </>
  );
}

type AddressCardProps = Readonly<{ cluster: Cluster; onChanged: () => void }>;

/** Moves focus to the first address field of the card. */
export function focusAddressField() {
  document.querySelector<HTMLInputElement>('section[aria-label="Cluster address"] input:not([type=radio])')?.focus();
}

/** Sets or changes the address the cluster is reached at: a virtual address the voting nodes share, or an external name. */
export function AddressCard({ cluster, onChanged }: AddressCardProps) {
  const [kind, setKind] = useState<Kind>(cluster.address?.external ? 'external' : 'virtual');
  const [virtual, setVirtual] = useState('');
  const [consoleAddress, setConsoleAddress] = useState('');
  const [external, setExternal] = useState('');
  const [externalAddress, setExternalAddress] = useState('');
  const [errors, setErrors] = useState<Errors>({});
  const [busy, setBusy] = useState(false);
  const blocked = addressChanging(cluster.addressChange) || joinRunning(cluster.join);
  const set = !!cluster.address;

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    setErrors({});
    const body = kind === 'virtual'
      ? { virtual: virtual.trim(), console: consoleAddress.trim() }
      : { external: external.trim(), ...(externalAddress.trim() && { externalAddress: externalAddress.trim() }) };
    setBusy(true);
    const result = await attempt(() => api.PUT('/cluster/address', { body, signal: timeoutSignal() }));
    setBusy(false);
    if (!result) return setErrors({ form: unreachable });
    if (result.response.ok) return onChanged();
    // The API answers a missing address at the virtual address, which the external-name choice does not show.
    const field = kind === 'external' && result.error?.field === 'virtual' ? 'external' : result.error?.field;
    const message = result.error?.message ?? 'The cluster address could not be set.';
    if (field && fields.includes(field)) return setErrors({ [field]: message });
    setErrors({ form: message });
  }

  return (
    <section aria-label="Cluster address">
      <form onSubmit={(event) => void submit(event)} noValidate>
        <Card actions={<Button type="submit" busy={busy} disabled={blocked}>{set ? 'Change the cluster address' : 'Set the cluster address'}</Button>}>
          <h2 className="mb-1.5 text-lg font-semibold">Cluster address</h2>
          <InUse cluster={cluster} />
          {cluster.addressChange && <ChangeState change={cluster.addressChange} />}
          {errors.form && <Alert tone="error">{errors.form}</Alert>}
          <div className="mb-[18px]">
            <ChoiceField type="radio" name="kind" label="Virtual address" checked={kind === 'virtual'} onChange={() => setKind('virtual')}
              description="Two free IPv4 addresses in the voting nodes' network, one for ILM and one for the console, each announced by the node that holds it." />
            <ChoiceField type="radio" name="kind" label="External name" checked={kind === 'external'} onChange={() => setKind('external')}
              description="A DNS name of your load balancer or round-robin DNS that points at the voting nodes only, on ports 443, 8443 and 6443: the other nodes serve none of them." />
          </div>
          {kind === 'virtual' ? (
            <>
              <Field label="Virtual address" name="virtual" value={virtual} placeholder="192.0.2.100" error={errors.virtual}
                hint="ILM and the API servers are reached here." onChange={(e) => setVirtual(e.target.value)} />
              <Field label="Console address" name="console" value={consoleAddress} placeholder="192.0.2.101" error={errors.console}
                hint="The console is reached here." onChange={(e) => setConsoleAddress(e.target.value)} />
            </>
          ) : (
            <>
              <Field label="External name" name="external" value={external} placeholder="cluster.example.com" error={errors.external}
                onChange={(e) => setExternal(e.target.value)} />
              <Field label="Address of the external name (optional)" name="externalAddress" value={externalAddress} error={errors.externalAddress}
                hint="The nodes resolve the name to this address; leave it empty to leave the name to DNS." onChange={(e) => setExternalAddress(e.target.value)} />
            </>
          )}
        </Card>
      </form>
    </section>
  );
}
