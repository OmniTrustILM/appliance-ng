import { useCallback, useEffect, useRef, useState } from 'react';
import { api, timeoutSignal } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Badge } from '../../components/Badge';
import { Button } from '../../components/Button';
import { Card } from '../../components/Card';
import { ConfirmDialog } from '../../components/ConfirmDialog';
import { PageHeading } from '../../components/PageHeading';
import { PageWidth } from '../../components/PageWidth';
import { Loading } from '../../components/Spinner';
import { ItemRow } from '../shared/ItemRow';
import { useLoaded } from '../shared/useLoaded';
import { useRemoval } from '../shared/useRemoval';
import { HsmForm, toUpdate } from './HsmForm';
import { HsmTest } from './HsmTest';
import { placementText, stateBadge, vendorName, unavailableText, type HsmProfile } from './hsmText';

const saved = 'The change is saved. The connectors follow within a minute.';

/** How often the page reads the profiles' state again: the manager checks each profile every 30 s. */
export const refreshMs = 15_000;
const loadCluster = () => api.GET('/cluster');

type HsmList = { items: HsmProfile[]; version: string };
/** A profile to remove, with the list the administrator saw when asking. */
type Removal = { profile: HsmProfile; list: HsmList };

const removeProfile = ({ profile, list }: Removal) => api.PUT('/hsm', {
  body: { items: list.items.filter((p) => p.name !== profile.name).map(toUpdate), version: list.version },
});

/** Lists the HSM profiles with their state, adds, changes, tests and removes them; a PIN is never shown. */
/** What removing a profile does to its keys: a SoftHSM token loses them, nShield key data stays on its node. */
function removalText(profile: HsmProfile) {
  if (profile.vendor === 'softhsm') return 'The SoftHSM test token is deleted with its connector, and every key on it is lost.';
  if (profile.vendor === 'nshield') {
    return `The nShield key data stays on the claim hsm-${profile.name}-kmdata on its node, not on the HSM. Backups do not include it, and removing or replacing that node loses it for good.`;
  }
  return `Keys on the ${vendorName(profile.vendor)} stay on it, but ILM can no longer use them.`;
}

export function HsmPage() {
  const background = useRef(false);
  const pending = useRef(false);
  // Marked as a background refresh, a read the page makes on its own does not keep the session from going idle.
  const loadProfiles = useCallback(async () => {
    pending.current = true;
    try {
      // Bounded, so a read that never answers cannot hold off every later refresh.
      const signal = timeoutSignal();
      return await api.GET('/hsm', background.current ? { params: { header: { 'X-Background-Refresh': '1' } }, signal } : { signal });
    } finally {
      pending.current = false;
    }
  }, []);
  const { data, error, reload: load } = useLoaded(loadProfiles);
  const items: HsmProfile[] | undefined = data?.items;
  const cluster = useLoaded(loadCluster);
  const [editing, setEditing] = useState<HsmProfile>();
  const [notice, setNotice] = useState(false);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [saves, setSaves] = useState(0);
  // The list shown when this page changed the profiles: the form opens anew on the list read after the change.
  const changedFrom = useRef<HsmList | undefined>(undefined);
  const removal = useRemoval(removeProfile, removed);

  const reload = useCallback(() => {
    background.current = false;
    load();
  }, [load]);

  useEffect(() => {
    const timer = setInterval(() => {
      // A new read would discard a slow one still pending, and the list would then never load.
      if (pending.current) return;
      background.current = true;
      load();
    }, refreshMs);
    return () => clearInterval(timer);
  }, [load]);

  useEffect(() => {
    if (changedFrom.current === undefined || data === changedFrom.current) return;
    changedFrom.current = undefined;
    // An open edit takes the profile as now listed, so its save compares with what another administrator changed.
    setEditing((open) => open && data?.items.find((profile) => profile.name === open.name));
    setSaves((count) => count + 1);
  }, [data]);

  function changed(checkWarnings: string[] = []) {
    setNotice(true);
    setWarnings(checkWarnings);
    changedFrom.current = data;
    reload();
  }

  function removed({ profile }: Removal) {
    if (editing?.name === profile.name) setEditing(undefined);
    changed();
  }

  function formSaved(checkWarnings: string[]) {
    setEditing(undefined);
    changed(checkWarnings);
  }

  return (
    <PageWidth>
      <Card>
        <PageHeading eyebrow="Platform" title="HSM" lead="The hardware security modules and test tokens ILM keeps keys on." />
        {notice && <Alert tone="success">{saved}</Alert>}
        {warnings.map((warning) => <Alert key={warning} tone="warning">{warning}</Alert>)}
        {error && <Alert tone="error">{error}</Alert>}
        {removal.error && <Alert tone="error">{removal.error}</Alert>}
        {!items && !error && <Loading />}
        {items?.length === 0 && <p className="text-content-muted">No HSM profiles are set up.</p>}
        {items && items.length > 0 && (
          <ul className="m-0 list-none p-0">
            {items.map((profile) => (
              <ItemRow
                key={profile.name}
                actions={(
                  <>
                    <Button variant="secondary" aria-label={`Edit ${profile.name}`} onClick={() => setEditing(profile)}>Edit</Button>
                    <Button variant="secondary" aria-label={`Remove ${profile.name}`} onClick={() => data && removal.ask({ profile, list: data })}>Remove</Button>
                  </>
                )}
              >
                <p className="m-0 font-medium">{profile.name}</p>
                <p className="m-0 text-content-muted">{placementText(profile)}</p>
                <p className="m-0 mt-1 flex flex-wrap gap-2">
                  <Badge tone={stateBadge(profile).tone}>{stateBadge(profile).label}</Badge>
                  <Badge tone={profile.pinSet ? 'ok' : 'muted'}>{profile.pinSet ? 'PIN set' : 'No PIN'}</Badge>
                </p>
                {profile.status && !profile.status.available && (
                  <p className="m-0 mt-1 text-danger">{unavailableText(profile.status.reason)}</p>
                )}
                {profile.status?.devicePresent !== undefined && (
                  <p className="m-0 text-content-muted">Device present: {profile.status.devicePresent ? 'yes' : 'no'}</p>
                )}
                {profile.status?.token && <p className="m-0 text-content-muted">Token: {profile.status.token}</p>}
                {profile.status?.lastRecovery && (
                  <p className="m-0 text-content-muted">Last recovery: {new Date(profile.status.lastRecovery).toLocaleString()}</p>
                )}
                {/* A result holds for the profiles it was tested with: any change of them clears it. */}
                <HsmTest key={`${data?.version} ${saves}`} profile={profile} />
              </ItemRow>
            ))}
          </ul>
        )}
      </Card>

      {data && (
        <div className="mt-6">
          <Card>
            <h2 className="mb-1.5 text-lg font-semibold">{editing ? `Edit ${editing.name}` : 'Add an HSM profile'}</h2>
            <p className="mb-5 text-content-muted">
              {editing
                ? 'Change where the profile runs, its vendor settings or its files, or set a new PIN. The PIN and the files cannot be shown.'
                : 'A USB device is plugged into one node of the cluster. A network profile runs a SoftHSM test token, or your Utimaco or nShield client image, on any node or on the nodes with a tag.'}
            </p>
            {cluster.error && <Alert tone="error">{cluster.error}</Alert>}
            <HsmForm
              key={editing ? `edit ${editing.name} ${saves}` : `add ${saves}`}
              profiles={data.items}
              version={data.version}
              editing={editing}
              nodes={cluster.data?.nodes ?? []}
              onSaved={formSaved}
              onCancel={() => setEditing(undefined)}
            />
          </Card>
        </div>
      )}

      {removal.asking && (
        <ConfirmDialog title="Remove this HSM profile?" confirmLabel="Remove" onConfirm={removal.confirm} onCancel={removal.cancel}>
          The profile {removal.asking.profile.name}, its connector and its stored PIN are deleted.{' '}
          {removalText(removal.asking.profile)}
        </ConfirmDialog>
      )}
    </PageWidth>
  );
}
