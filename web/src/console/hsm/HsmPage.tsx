import { useCallback, useEffect, useState } from 'react';
import { api } from '../../api/client';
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
import { placementText, unavailableText, type HsmProfile } from './hsmText';

const saved = 'The change is saved. The connectors follow within a minute.';

const loadProfiles = () => api.GET('/hsm');

/** How often the page reads the profiles' state again: the manager checks each profile every 30 s. */
export const refreshMs = 15_000;
const loadCluster = () => api.GET('/cluster');

/** Lists the HSM profiles with their state, adds, changes, tests and removes them; a PIN is never shown. */
export function HsmPage() {
  const { data, error, reload } = useLoaded(loadProfiles);
  const items: HsmProfile[] | undefined = data?.items;
  const cluster = useLoaded(loadCluster);
  const [editing, setEditing] = useState<HsmProfile>();
  const [notice, setNotice] = useState(false);
  const [saves, setSaves] = useState(0);
  const removeProfile = useCallback(
    (profile: HsmProfile) => api.PUT('/hsm', {
      body: { items: (data?.items ?? []).filter((p) => p.name !== profile.name).map(toUpdate), version: data?.version ?? '' },
    }),
    [data],
  );
  const removal = useRemoval(removeProfile, removed);

  useEffect(() => {
    const timer = setInterval(reload, refreshMs);
    return () => clearInterval(timer);
  }, [reload]);

  function changed() {
    setNotice(true);
    setSaves((count) => count + 1);
    reload();
  }

  function removed(profile: HsmProfile) {
    if (editing?.name === profile.name) setEditing(undefined);
    changed();
  }

  function formSaved() {
    setEditing(undefined);
    changed();
  }

  return (
    <PageWidth>
      <Card>
        <PageHeading eyebrow="Platform" title="HSM" lead="The hardware security modules and test tokens ILM keeps keys on." />
        {notice && <Alert tone="success">{saved}</Alert>}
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
                    <Button variant="secondary" aria-label={`Remove ${profile.name}`} onClick={() => removal.ask(profile)}>Remove</Button>
                  </>
                )}
              >
                <p className="m-0 font-medium">{profile.name}</p>
                <p className="m-0 text-content-muted">{placementText(profile)}</p>
                <p className="m-0 mt-1 flex flex-wrap gap-2">
                  <Badge tone={profile.status ? (profile.status.available ? 'ok' : 'bad') : 'muted'}>
                    {profile.status ? (profile.status.available ? 'Available' : 'Unavailable') : 'Not checked yet'}
                  </Badge>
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
                <HsmTest profile={profile} />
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
                ? 'Change where the profile runs or set a new PIN. The PIN cannot be shown.'
                : 'A USB device is plugged into one node of the cluster. A network profile runs a SoftHSM test token on any node, or on the nodes with a tag.'}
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
          The profile {removal.asking.name}, its connector and its stored PIN are deleted.{' '}
          {removal.asking.vendor === 'softhsm'
            ? 'The SoftHSM test token is deleted with its connector, and every key on it is lost.'
            : 'Keys on the YubiHSM stay on it, but ILM can no longer use them.'}
        </ConfirmDialog>
      )}
    </PageWidth>
  );
}
