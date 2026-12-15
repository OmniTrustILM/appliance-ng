import { useState } from 'react';
import { api } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { ConfirmDialog } from '../../components/ConfirmDialog';
import { attempt, unreachable } from '../../setup/failure';
import { cx } from '../../components/cx';
import { ItemRow } from '../shared/ItemRow';
import { DestinationForm } from './DestinationForm';
import { contentLabels, maxDestinations, protocolLabels, statusLines, type Destination } from './destinations';

const tones = { muted: 'text-content-muted', danger: 'text-danger', warning: 'text-warning' };

type RowProps = Readonly<{ item: Destination; onEdit: () => void; onDelete: () => void; onTested: () => void }>;

function DestinationRow({ item, onEdit, onDelete, onTested }: RowProps) {
  const [testing, setTesting] = useState(false);
  const [error, setError] = useState<string>();

  async function test() {
    setTesting(true);
    setError(undefined);
    const result = await attempt(() => api.POST('/logging/destinations/{name}/test', { params: { path: { name: item.name } } }));
    setTesting(false);
    if (!result) return setError(unreachable);
    if (!result.response.ok) return setError(result.error?.message ?? 'The appliance could not send the test record.');
    onTested();
  }

  return (
    <ItemRow
      actions={(
        <>
          <Button variant="secondary" aria-label={`Edit ${item.name}`} onClick={onEdit}>Edit</Button>
          <Button variant="secondary" busy={testing} aria-label={`Test ${item.name}`} onClick={() => void test()}>Test</Button>
          <Button variant="secondary" aria-label={`Delete ${item.name}`} onClick={onDelete}>Delete</Button>
        </>
      )}
    >
      <p className="m-0 font-medium">
        {item.name} <span className="text-xs text-content-subtle">{protocolLabels[item.protocol]}</span>
      </p>
      <p className="m-0 font-mono text-[13px] text-content-muted">{item.endpoint}</p>
      <p className="m-0 text-content-muted">{contentLabels[item.content]}</p>
      {statusLines(item).map((line) => <p key={line.text} className={cx('m-0', tones[line.tone])}>{line.text}</p>)}
      {error && <div className="mt-2"><Alert tone="error">{error}</Alert></div>}
    </ItemRow>
  );
}

type Editing = { destination?: Destination };

/** The destinations the appliance forwards its logs to, with their delivery state; at most maxDestinations. */
export function LogForwarding({ destinations, onChanged }: Readonly<{ destinations: Destination[]; onChanged: () => void }>) {
  const [editing, setEditing] = useState<Editing>();
  const [deleting, setDeleting] = useState<Destination>();
  const [error, setError] = useState<string>();

  async function remove(item: Destination) {
    setDeleting(undefined);
    setError(undefined);
    const result = await attempt(() => api.DELETE('/logging/destinations/{name}', { params: { path: { name: item.name } } }));
    if (!result) return setError(unreachable);
    if (!result.response.ok) return setError(result.error?.message ?? 'The appliance could not delete the destination.');
    onChanged();
  }

  return (
    <>
      <h2 className="mb-2 text-base font-semibold">Log forwarding</h2>
      <p className="mb-3 text-sm text-content-muted">
        The appliance forwards its logs to at most {maxDestinations} destinations, over TLS.
      </p>
      {error && <Alert tone="error">{error}</Alert>}
      {destinations.length > 0 && (
        <ul className="mb-3">
          {destinations.map((item) => (
            <DestinationRow key={item.name} item={item} onEdit={() => setEditing({ destination: item })}
              onDelete={() => setDeleting(item)} onTested={onChanged} />
          ))}
        </ul>
      )}
      {destinations.length < maxDestinations && (
        <Button variant="secondary" onClick={() => setEditing({})}>Add destination</Button>
      )}
      {editing && (
        <DestinationForm editing={editing.destination} onSaved={onChanged} onClose={() => setEditing(undefined)} />
      )}
      {deleting && (
        <ConfirmDialog title={`Delete ${deleting.name}?`} confirmLabel="Delete" onConfirm={() => void remove(deleting)}
          onCancel={() => setDeleting(undefined)}>
          Records still buffered for this destination are dropped.
        </ConfirmDialog>
      )}
    </>
  );
}
