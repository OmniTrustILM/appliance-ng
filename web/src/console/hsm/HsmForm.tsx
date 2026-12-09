import { useId, useState, type SubmitEvent } from 'react';
import { api } from '../../api/client';
import type { components } from '../../api/schema';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { ChoiceField } from '../../components/ChoiceField';
import { Field, INPUT } from '../../components/Field';
import { attempt, unreachable } from '../../setup/failure';
import type { HsmProfile } from './hsmText';

type Kind = HsmProfile['kind'];
type FieldName = 'name' | 'kind' | 'node' | 'nodeTag' | 'pin';

const fields: ReadonlySet<string> = new Set(['name', 'kind', 'node', 'nodeTag', 'pin']);

/** The profile as the API takes it back, without a PIN: an unchanged profile keeps its stored one. */
export function toUpdate({ name, kind, vendor, node, nodeTag }: HsmProfile): components['schemas']['HsmProfileUpdate'] {
  return { name, kind, vendor, ...(node && { node }), ...(nodeTag && { nodeTag }) };
}

/** The server names a refused field as `items[<index>].<field>`; the index is that of the profile in the list sent. */
function refusedField(field?: string) {
  const match = /^items\[(\d+)\]\.(\w+)$/.exec(field ?? '');
  return match && fields.has(match[2]) ? { index: Number(match[1]), name: match[2] as FieldName } : undefined;
}

/** A SoftHSM token lives in its pod: moving or changing the profile recreates the pod and loses the token's keys. */
function losesTokenKeys(editing: HsmProfile | undefined, kind: Kind, nodeTag: string) {
  return editing?.vendor === 'softhsm' && (kind !== editing.kind || nodeTag !== (editing.nodeTag ?? ''));
}

const yubiHelp = 'The PIN of a YubiHSM is the four-hex-digit authentication key ID followed by its password, such as 0001password.';

type HsmFormProps = Readonly<{
  profiles: readonly HsmProfile[];
  /** The version of `profiles`, which a save sends back. */
  version: string;
  editing?: HsmProfile;
  nodes: readonly { hostName: string; tags: string[] }[];
  onSaved: () => void;
  onCancel: () => void;
}>;

/** Adds an HSM profile or, when `editing`, changes one; the PIN is never shown, and an empty one keeps the stored PIN. */
export function HsmForm({ profiles: shown, version: shownVersion, editing, nodes, onSaved, onCancel }: HsmFormProps) {
  // The list the form was opened on: a save over a list changed since is refused, not merged.
  const [{ profiles, version }] = useState({ profiles: shown, version: shownVersion });
  const ids = { kind: useId(), node: useId(), tag: useId() };
  const [name, setName] = useState(editing?.name ?? '');
  const [kind, setKind] = useState<Kind>(editing?.kind ?? 'usb');
  const [node, setNode] = useState(editing?.node ?? '');
  const [nodeTag, setNodeTag] = useState(editing?.nodeTag ?? '');
  const [pin, setPin] = useState('');
  const [keysLost, setKeysLost] = useState(false);
  const [busy, setBusy] = useState(false);
  const [fieldErrors, setFieldErrors] = useState<Partial<Record<FieldName, string>>>({});
  const [error, setError] = useState<string>();

  const usb = kind === 'usb';
  const nodeNames = nodes.map((n) => n.hostName);
  const missingNode = node && !nodeNames.includes(node);
  const tags = [...new Set([...nodes.flatMap((n) => n.tags), ...(nodeTag ? [nodeTag] : [])])].sort((a, b) => a.localeCompare(b));
  const keepsPin = Boolean(editing?.pinSet) && kind === editing?.kind;
  const needsPin = !keepsPin;
  // A SoftHSM test token keeps the PIN it was created with.
  const fixedPin = keepsPin && !usb;
  const losesKeys = losesTokenKeys(editing, kind, nodeTag);
  const pinHint = (usb || keepsPin) && (
    <>
      {usb && <span className="block">{yubiHelp}</span>}
      {keepsPin && <span className="block">Leave empty to keep the current PIN.</span>}
    </>
  );

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    setBusy(true);
    setError(undefined);
    setFieldErrors({});
    const profile = {
      name: name.trim(),
      kind,
      vendor: usb ? 'yubihsm' : 'softhsm',
      ...(usb && node && { node }),
      ...(!usb && nodeTag && { nodeTag }),
    } as HsmProfile;
    const changed = { ...toUpdate(profile), ...(pin && !fixedPin && { pin }) };
    const items = editing
      ? profiles.map((p) => (p.name === editing.name ? changed : toUpdate(p)))
      : [...profiles.map(toUpdate), changed];
    const result = await attempt(() => api.PUT('/hsm', { body: { items, version } }));
    setBusy(false);
    if (!result) return setError(unreachable);
    if (result.response.ok) return onSaved();
    const failure = result.error;
    const message = failure?.message ?? 'The appliance could not process the request.';
    const field = refusedField(failure?.field);
    const own = editing ? profiles.findIndex((p) => p.name === editing.name) : profiles.length;
    // An error of another profile in the list goes above the form: its message names that profile.
    if (field?.index === own) return setFieldErrors({ [field.name]: message });
    setError(message);
  }

  return (
    <form onSubmit={(event) => void submit(event)} noValidate>
      {error && <Alert tone="error">{error}</Alert>}
      <Field label="Name" name="name" value={name} onChange={(event) => setName(event.target.value)}
        readOnly={Boolean(editing)} error={fieldErrors.name} autoComplete="off" spellCheck={false}
        hint="Lowercase letters, digits and dashes, at most 40." />
      <div className="mb-[18px]">
        <label htmlFor={ids.kind} className="mb-1.5 block text-sm font-medium">Kind</label>
        <select id={ids.kind} name="kind" value={kind} className={INPUT} onChange={(event) => setKind(event.target.value as Kind)}>
          <option value="usb">USB device (YubiHSM)</option>
          <option value="network">Network (SoftHSM)</option>
        </select>
        {!usb && <p className="mt-1 text-[13px] text-content-subtle">SoftHSM is a test token: its keys are software, not hardware.</p>}
      </div>
      {usb ? (
        <div className="mb-[18px]">
          <label htmlFor={ids.node} className="mb-1.5 block text-sm font-medium">Node</label>
          <select id={ids.node} name="node" value={node} className={INPUT} aria-invalid={fieldErrors.node ? true : undefined}
            onChange={(event) => setNode(event.target.value)}>
            <option value="">Choose a node</option>
            {missingNode && <option value={node}>{node} (not in the cluster)</option>}
            {nodeNames.map((host) => <option key={host} value={host}>{host}</option>)}
          </select>
          <p className="mt-1 text-[13px] text-content-subtle">The node the device is plugged into.</p>
          {fieldErrors.node && <p className="mt-1.5 text-[13px] text-danger" role="alert">{fieldErrors.node}</p>}
        </div>
      ) : (
        <div className="mb-[18px]">
          <label htmlFor={ids.tag} className="mb-1.5 block text-sm font-medium">Nodes with the tag</label>
          <select id={ids.tag} name="nodeTag" value={nodeTag} className={INPUT} aria-invalid={fieldErrors.nodeTag ? true : undefined}
            onChange={(event) => setNodeTag(event.target.value)}>
            <option value="">Any node</option>
            {tags.map((tag) => <option key={tag} value={tag}>{tag}</option>)}
          </select>
          {fieldErrors.nodeTag && <p className="mt-1.5 text-[13px] text-danger" role="alert">{fieldErrors.nodeTag}</p>}
        </div>
      )}
      {fixedPin ? (
        <p className="mb-[18px] text-[13px] text-content-subtle">
          The PIN of a SoftHSM test token cannot change. To use another PIN, remove the profile and add it again; its token is created anew, without its keys.
        </p>
      ) : (
        <Field label="PIN" name="pin" type="password" value={pin} onChange={(event) => setPin(event.target.value)}
          error={fieldErrors.pin} autoComplete="new-password"
          hint={pinHint || undefined} />
      )}
      {losesKeys && (
        <ChoiceField type="checkbox" label="Delete the test token's keys"
          description="The change recreates the SoftHSM test token, and every key on it is lost."
          checked={keysLost} onChange={(event) => setKeysLost(event.target.checked)} />
      )}
      <div className="flex flex-col gap-2 sm:flex-row">
        <Button type="submit" busy={busy} disabled={!name.trim() || (usb && !node) || (needsPin && !pin) || (losesKeys && !keysLost)}>
          {editing ? 'Save the profile' : 'Add the profile'}
        </Button>
        {editing && <Button variant="secondary" onClick={onCancel}>Cancel</Button>}
      </div>
    </form>
  );
}
