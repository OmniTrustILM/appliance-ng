import { useId, useState, type SubmitEvent } from 'react';
import { api } from '../../api/client';
import type { components } from '../../api/schema';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { ChoiceField } from '../../components/ChoiceField';
import { Field, INPUT } from '../../components/Field';
import { attempt, unreachable } from '../../setup/failure';
import { preflightText, type HsmProfile } from './hsmText';
import { encodeFile, fileKeys, isVendorProfile, vendorDefinitions, type NetworkVendor, type VendorDefinition } from './hsmVendors';
import { VendorFields, type ChosenFiles } from './VendorFields';

type Kind = HsmProfile['kind'];
type FieldName = 'name' | 'kind' | 'node' | 'nodeTag' | 'pin';

const fields: ReadonlySet<string> = new Set(['name', 'kind', 'node', 'nodeTag', 'pin']);

/** The profile as the API takes it back, without a PIN: an unchanged profile keeps its stored one. */
export function toUpdate({ name, kind, vendor, node, nodeTag, image, settings }: HsmProfile): components['schemas']['HsmProfileUpdate'] {
  return { name, kind, vendor, ...(node && { node }), ...(nodeTag && { nodeTag }), ...(image && { image }), ...(settings && { settings }) };
}

/** The server names a refused field as `items[<index>].<field>`; the index is that of the profile in the list sent. */
function refusedField(field?: string) {
  const match = /^items\[(\d+)\]\.(\w+)$/.exec(field ?? '');
  return match && fields.has(match[2]) ? { index: Number(match[1]), name: match[2] as FieldName } : undefined;
}

/** A SoftHSM token lives in its pod: moving or changing the profile recreates the pod and loses the token's keys. */
function losesTokenKeys(editing: HsmProfile | undefined, kind: Kind, vendor: HsmProfile['vendor'], nodeTag: string) {
  return editing?.vendor === 'softhsm' && (kind !== editing.kind || vendor !== editing.vendor || nodeTag !== (editing.nodeTag ?? ''));
}

const sortedEntries = (settings: Record<string, string>) => Object.entries(settings).sort(([a], [b]) => a.localeCompare(b));

const sameSettings = (a: Record<string, string> = {}, b: Record<string, string> = {}) => JSON.stringify(sortedEntries(a)) === JSON.stringify(sortedEntries(b));

const yubiHelp = 'The PIN of a YubiHSM is the four-hex-digit authentication key ID followed by its password, such as 0001password.';

/** The values the form opens with: those of the edited profile, or the defaults of a new one. */
function initialValues(editing: HsmProfile | undefined) {
  return {
    name: editing?.name ?? '',
    kind: editing?.kind ?? ('usb' as Kind),
    networkVendor: (editing?.kind === 'network' ? editing.vendor : 'softhsm') as NetworkVendor,
    image: editing?.image ?? '',
    settings: editing?.settings ?? {},
    node: editing?.node ?? '',
    nodeTag: editing?.nodeTag ?? '',
  };
}

/** The tags of the nodes, with the chosen one kept even when no node carries it any more. */
function tagChoices(nodes: readonly { tags: string[] }[], nodeTag: string) {
  const tags = new Set(nodes.flatMap((n) => n.tags));
  if (nodeTag) tags.add(nodeTag);
  return [...tags].sort((a, b) => a.localeCompare(b));
}

type VendorInput = {
  definition: VendorDefinition;
  editing: HsmProfile | undefined;
  vendor: HsmProfile['vendor'];
  image: string;
  settings: Record<string, string>;
  chosen: ChosenFiles;
};

/** Whether a Utimaco or nShield profile still lacks its image, a required setting or a required file. */
function lacksVendorInput({ definition, editing, vendor, image, settings, chosen }: VendorInput) {
  const anyFile = definition.files.some((spec) => (chosen[spec.name]?.length ?? 0) > 0);
  // Choosing any file replaces the stored ones, so then every required file is needed again.
  const filesNeeded = editing?.vendor !== vendor || anyFile;
  const missingFile = definition.files.some((spec) => spec.required && !chosen[spec.name]?.length);
  const missingSetting = definition.settings.some((setting) => setting.required && !settings[setting.key]?.trim());
  return !image.trim() || missingSetting || (filesNeeded && missingFile);
}

/** The hint under the PIN: how a YubiHSM PIN is formed, and that an empty one keeps the stored PIN. */
function pinHint(usb: boolean, keepsPin: boolean) {
  if (!usb && !keepsPin) return undefined;
  return (
    <>
      {usb && <span className="block">{yubiHelp}</span>}
      {keepsPin && <span className="block">Leave empty to keep the current PIN.</span>}
    </>
  );
}

type HsmFormProps = Readonly<{
  profiles: readonly HsmProfile[];
  /** The version of `profiles`, which a save sends back. */
  version: string;
  editing?: HsmProfile;
  nodes: readonly { hostName: string; tags: string[] }[];
  /** Called after a save, with the warnings of the pre-flight check. */
  onSaved: (warnings: string[]) => void;
  onCancel: () => void;
}>;

/** Whether an edit keeps the stored PIN, and whether that PIN cannot change: a SoftHSM test token keeps the PIN it was created with. */
function pinRules(editing: HsmProfile | undefined, kind: Kind, vendor: HsmProfile['vendor']) {
  const keepsPin = Boolean(editing?.pinSet) && kind === editing?.kind && vendor === editing?.vendor;
  return { keepsPin, fixedPin: keepsPin && vendor === 'softhsm' };
}

/** Adds an HSM profile or, when `editing`, changes one; the PIN is never shown, and an empty one keeps the stored PIN. */
export function HsmForm({ profiles: shown, version: shownVersion, editing, nodes, onSaved, onCancel }: HsmFormProps) {
  // The list the form was opened on: a save over a list changed since is refused, not merged.
  const [{ profiles, version }] = useState({ profiles: shown, version: shownVersion });
  const ids = { kind: useId(), vendor: useId(), node: useId(), tag: useId() };
  const [initial] = useState(() => initialValues(editing));
  const [name, setName] = useState(initial.name);
  const [kind, setKind] = useState<Kind>(initial.kind);
  const [networkVendor, setNetworkVendor] = useState<NetworkVendor>(initial.networkVendor);
  const [image, setImage] = useState(initial.image);
  const [settings, setSettings] = useState<Record<string, string>>(initial.settings);
  const [chosen, setChosen] = useState<ChosenFiles>({});
  const [node, setNode] = useState(initial.node);
  const [nodeTag, setNodeTag] = useState(initial.nodeTag);
  const [pin, setPin] = useState('');
  const [keysLost, setKeysLost] = useState(false);
  const [busy, setBusy] = useState(false);
  const [fieldErrors, setFieldErrors] = useState<Partial<Record<FieldName, string>>>({});
  const [error, setError] = useState<string>();

  const usb = kind === 'usb';
  const nodeNames = nodes.map((n) => n.hostName);
  const missingNode = node && !nodeNames.includes(node);
  const tags = tagChoices(nodes, nodeTag);
  const vendor: HsmProfile['vendor'] = usb ? 'yubihsm' : networkVendor;
  const { keepsPin, fixedPin } = pinRules(editing, kind, vendor);
  const needsPin = !keepsPin;
  const losesKeys = losesTokenKeys(editing, kind, vendor, nodeTag);
  const vendorProfile = isVendorProfile(vendor);
  const definition = vendorProfile ? vendorDefinitions[vendor] : undefined;
  const needsVendorInput = definition !== undefined && lacksVendorInput({ definition, editing, vendor, image, settings, chosen });

  function filledSettings() {
    const keys = definition?.settings.map((setting) => setting.key) ?? [];
    return Object.fromEntries(keys.filter((key) => settings[key]?.trim()).map((key) => [key, settings[key].trim()]));
  }

  /** The chosen files by the name they are stored under, base64 encoded; none when nothing was chosen. */
  async function readFiles() {
    const entries = await Promise.all((definition?.files ?? []).flatMap((spec) => {
      const chosenFiles = chosen[spec.name] ?? [];
      const keys = fileKeys(spec, chosenFiles);
      return chosenFiles.map(async (file, index) => [keys[index], await encodeFile(file)] as const);
    }));
    return entries.length ? Object.fromEntries(entries) : undefined;
  }

  /** A new profile, one whose image, settings or placement changed, or one with new files is checked before it is saved. */
  function needsPreflight(profile: HsmProfile, withFiles: boolean) {
    return withFiles || profile.vendor !== editing?.vendor || profile.image !== editing.image
      || (profile.nodeTag ?? '') !== (editing.nodeTag ?? '') || !sameSettings(profile.settings, editing.settings);
  }

  /** Runs the pre-flight check; gives its warnings, or undefined after showing why the save is blocked. */
  async function preflight(item: components['schemas']['HsmProfileUpdate']) {
    // The check needs no PIN.
    const withoutPin = { ...item };
    delete withoutPin.pin;
    const checked = await attempt(() => api.POST('/hsm/preflight', { body: withoutPin }));
    if (!checked) {
      setError(unreachable);
    } else if (!checked.data) {
      setError(checked.error?.message ?? 'The appliance could not process the request.');
    } else if (checked.data.ok) {
      return checked.data.warnings;
    } else {
      setError(preflightText(checked.data));
    }
    return undefined;
  }

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    setBusy(true);
    setError(undefined);
    setFieldErrors({});
    const profile = {
      name: name.trim(),
      kind,
      vendor,
      ...(usb && node && { node }),
      ...(!usb && nodeTag && { nodeTag }),
      ...(vendorProfile && { image: image.trim(), settings: filledSettings() }),
    } as HsmProfile;
    let files: Awaited<ReturnType<typeof readFiles>>;
    try {
      files = vendorProfile ? await readFiles() : undefined;
    } catch {
      setBusy(false);
      return setError('A chosen file could not be read. Choose it again.');
    }
    const changed = { ...toUpdate(profile), ...(pin && !fixedPin && { pin }), ...(files && { files }) };
    const warnings = vendorProfile && needsPreflight(profile, Boolean(files)) ? await preflight(changed) : [];
    if (!warnings) return setBusy(false);
    const items = editing
      ? profiles.map((p) => (p.name === editing.name ? changed : toUpdate(p)))
      : [...profiles.map(toUpdate), changed];
    const result = await attempt(() => api.PUT('/hsm', { body: { items, version } }));
    setBusy(false);
    if (!result) return setError(unreachable);
    if (result.response.ok) return onSaved(warnings);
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
          <option value="network">Network</option>
        </select>
      </div>
      {!usb && (
        <div className="mb-[18px]">
          <label htmlFor={ids.vendor} className="mb-1.5 block text-sm font-medium">Vendor</label>
          <select id={ids.vendor} name="vendor" value={networkVendor} className={INPUT}
            onChange={(event) => setNetworkVendor(event.target.value as NetworkVendor)}>
            <option value="softhsm">SoftHSM (test token)</option>
            <option value="utimaco">Utimaco</option>
            <option value="nshield">nShield</option>
          </select>
          {networkVendor === 'softhsm' && <p className="mt-1 text-[13px] text-content-subtle">SoftHSM is a test token: its keys are software, not hardware.</p>}
        </div>
      )}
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
      {vendorProfile && (
        <VendorFields vendor={vendor} image={image} settings={settings} chosen={chosen} stored={editing?.vendor === vendor ? editing.files : undefined}
          onImage={setImage} onSetting={(key, value) => setSettings((current) => ({ ...current, [key]: value }))}
          onFiles={(file, files) => setChosen((current) => ({ ...current, [file]: files }))} />
      )}
      {fixedPin ? (
        <p className="mb-[18px] text-[13px] text-content-subtle">
          The PIN of a SoftHSM test token cannot change. To use another PIN, remove the profile and add it again; its token is created anew, without its keys.
        </p>
      ) : (
        <Field label="PIN" name="pin" type="password" value={pin} onChange={(event) => setPin(event.target.value)}
          error={fieldErrors.pin} autoComplete="new-password"
          hint={pinHint(usb, keepsPin)} />
      )}
      {losesKeys && (
        <ChoiceField type="checkbox" label="Delete the test token's keys"
          description="The change recreates the SoftHSM test token, and every key on it is lost."
          checked={keysLost} onChange={(event) => setKeysLost(event.target.checked)} />
      )}
      <div className="flex flex-col gap-2 sm:flex-row">
        <Button type="submit" busy={busy} disabled={!name.trim() || (usb && !node) || (needsPin && !pin) || needsVendorInput || (losesKeys && !keysLost)}>
          {editing ? 'Save the profile' : 'Add the profile'}
        </Button>
        {editing && <Button variant="secondary" onClick={onCancel}>Cancel</Button>}
      </div>
    </form>
  );
}
