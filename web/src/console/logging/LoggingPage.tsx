import { useCallback, useEffect, useRef, useState } from 'react';
import { api } from '../../api/client';
import type { components } from '../../api/schema';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Card } from '../../components/Card';
import { ConfirmDialog } from '../../components/ConfirmDialog';
import { INPUT } from '../../components/Field';
import { PageHeading } from '../../components/PageHeading';
import { PageWidth } from '../../components/PageWidth';
import { Loading } from '../../components/Spinner';
import { attempt, unreachable } from '../../setup/failure';
import { ItemRow } from '../shared/ItemRow';
import { useLoaded } from '../shared/useLoaded';
import { componentLabels, timeOfDay } from './debug';
import { LogForwarding } from './LogForwarding';

type Component = components['schemas']['DebugComponent'];
type Name = components['schemas']['DebugComponentName'];
type Duration = components['schemas']['DebugLoggingRequest']['duration'];

/** retryMs is the pause before a failed read is tried again, and between reads while there are destinations. */
const retryMs = 10_000;

/** The warning of the components that restart to change their level. */
const restarts: Partial<Record<Name, string>> = {
  ilm: 'ILM restarts its pods, about 2 minutes.',
  keycloak: 'Keycloak restarts, about 2 minutes.',
};

const durations: { value: Duration; label: string }[] = [
  { value: '15m', label: '15 minutes' },
  { value: '1h', label: '1 hour' },
  { value: '4h', label: '4 hours' },
  { value: '24h', label: '24 hours' },
];

type Change = { name: Name; duration?: Duration };

function DebugRow({ item, busy, onChange }: Readonly<{ item: Component; busy: boolean; onChange: (c: Change) => void }>) {
  const [duration, setDuration] = useState<Duration>('1h');
  const label = componentLabels[item.component];
  const id = `debug-duration-${item.component}`;
  if (item.debugUntil) {
    return (
      <ItemRow actions={<Button variant="secondary" busy={busy} onClick={() => onChange({ name: item.component })}>Turn off now</Button>}>
        <p className="font-medium">{label}</p>
        <p className="text-content-muted">Debug until {timeOfDay(item.debugUntil)}</p>
      </ItemRow>
    );
  }
  return (
    <ItemRow
      actions={
        <>
          <label htmlFor={id} className="sr-only">Duration for {label}</label>
          <select id={id} className={INPUT} value={duration} onChange={(e) => setDuration(e.target.value as Duration)}>
            {durations.map(({ value, label: text }) => <option key={value} value={value}>{text}</option>)}
          </select>
          <Button busy={busy} onClick={() => onChange({ name: item.component, duration })}>Turn on</Button>
        </>
      }
    >
      <p className="font-medium">{label}</p>
      <p className="text-content-muted">Normal level</p>
    </ItemRow>
  );
}

/** Turns debug logging on for a while, and off, per component; ILM and Keycloak ask first, as they restart. */
export function LoggingPage() {
  const background = useRef(false);
  const load = useCallback(
    () => api.GET('/logging', background.current ? { params: { header: { 'X-Background-Refresh': '1' } } } : {}),
    [],
  );
  const { data, error: loadError, reload, settled } = useLoaded(load);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const [confirming, setConfirming] = useState<Change>();

  // The page reads the components again when the first debug time ends, so it shows the component back at its
  // normal level, and every while there are destinations, as their delivery can start failing or their buffer fill at
  // any time; a failed read is tried again after a pause. These reads do not keep the session from going idle.
  useEffect(() => {
    const ends = (data?.components ?? []).flatMap((c) => (c.debugUntil ? [Date.parse(c.debugUntil)] : []));
    const waits = ends.map((end) => Math.max(0, end - Date.now()) + (loadError ? retryMs : 1000));
    if (data?.destinations.length) waits.push(retryMs);
    if (waits.length === 0) return undefined;
    const wait = Math.min(...waits);
    const timer = setTimeout(() => {
      background.current = true;
      reload();
    }, wait);
    return () => clearTimeout(timer);
  }, [data, loadError, reload, settled]);

  const changed = useCallback(() => {
    background.current = false;
    reload();
  }, [reload]);

  async function apply(change: Change) {
    setConfirming(undefined);
    setBusy(true);
    setError(undefined);
    const path = { params: { path: { component: change.name } } };
    const result = await attempt(() =>
      change.duration
        ? api.PUT('/logging/debug/{component}', { ...path, body: { duration: change.duration } })
        : api.DELETE('/logging/debug/{component}', path),
    );
    setBusy(false);
    if (!result) return setError(unreachable);
    if (!result.response.ok) return setError(result.error?.message ?? 'The appliance could not change the level.');
    changed();
  }

  function request(change: Change) {
    if (restarts[change.name]) return setConfirming(change);
    void apply(change);
  }

  if (!data) {
    return (
      <PageWidth>
        <Card>{loadError ? <Alert tone="error">{loadError}</Alert> : <Loading />}</Card>
      </PageWidth>
    );
  }

  const available = data.components.filter((c) => c.available);
  const verb = confirming?.duration ? 'on' : 'off';
  return (
    <PageWidth>
      <Card>
        <PageHeading
          eyebrow="Platform"
          title="Logging"
          lead="Debug logging for a while; each component returns to its normal level on its own at the end, after 24 hours at most."
        />
        {error && <Alert tone="error">{error}</Alert>}
        {loadError && <Alert tone="warning">The levels could not be read again, so they may be out of date: {loadError}</Alert>}
        <h2 className="mb-2 text-base font-semibold">Debug logging</h2>
        <ul>
          {available.map((item) => <DebugRow key={item.component} item={item} busy={busy} onChange={request} />)}
        </ul>
      </Card>
      <div className="mt-6">
        <Card>
          <LogForwarding destinations={data.destinations} onChanged={changed} />
        </Card>
      </div>
      {confirming && (
        <ConfirmDialog
          title={`Turn ${verb} debug logging for ${componentLabels[confirming.name]}?`}
          confirmLabel={`Turn ${verb}`}
          onConfirm={() => void apply(confirming)}
          onCancel={() => setConfirming(undefined)}
        >
          {restarts[confirming.name]}
        </ConfirmDialog>
      )}
    </PageWidth>
  );
}
