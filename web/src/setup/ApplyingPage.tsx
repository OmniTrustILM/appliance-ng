import { useEffect, useState } from 'react';
import { api, timeoutSignal } from '../api/client';
import { basePath } from '../base';
import { buttonClass } from '../components/Button';
import { Card } from '../components/Card';
import { PageHeading } from '../components/PageHeading';
import { StepList, stateOf } from '../components/StepList';
import { attempt } from './failure';

const pollMs = 5000;

const steps = ['Applying the settings', 'Installing and restarting', 'Starting Kubernetes', 'Starting the console'] as const;
const stageIndex = { applying: 0, installing: 1, bootstrapping: 2, handover: 3 } as const;

type Progress = { ready: boolean; stage?: keyof typeof stageIndex; startedAt?: string };

/** Where the appliance stands, or undefined while nothing answers, as when the node restarts. */
async function readProgress(): Promise<Progress | undefined> {
  const readiness = await attempt(() => api.GET('/readiness', { signal: timeoutSignal() }));
  if (!readiness?.data) return undefined;
  const { signIn, stage, startedAt } = readiness.data;
  return { ready: signIn, stage, startedAt };
}

function elapsedText(seconds: number) {
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`;
}

function stageSteps(current: number) {
  return steps.map((label, index) => ({ label, state: stateOf(index, current) }));
}

/**
 * The node installs and reboots. On the address the browser used, the page follows the appliance until the console
 * accepts a sign-in and then opens it. On another address the browser cannot ask the appliance across origins, so
 * the page links to the new address and shows how long the install has run. When the page does not know the address,
 * as after a reload, it also points to the address the appliance console shows.
 */
export function ApplyingPage({ address }: Readonly<{ address?: string }>) {
  const sameHost = !address || address === window.location.hostname;
  const [current, setCurrent] = useState(0);
  const [answering, setAnswering] = useState(true);
  const [opened] = useState(() => Date.now());
  const [startedAt, setStartedAt] = useState<number>();
  const [now, setNow] = useState(opened);
  const seconds = Math.max(0, Math.floor((now - (startedAt ?? opened)) / 1000));

  useEffect(() => {
    const clock = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(clock);
  }, []);

  useEffect(() => {
    if (!sameHost) return;
    let active = true;
    let timer: ReturnType<typeof setTimeout>;
    // The next poll waits until this one settled, so a slow answer never lands after a newer one.
    const poll = async () => {
      const next = await readProgress();
      if (!active) return;
      if (next?.ready) {
        window.location.assign(`${basePath}/`);
        return;
      }
      setAnswering(next !== undefined);
      if (next === undefined) {
        // A restart shows no stage: the last one stays, and a page that never saw one assumes the install.
        setCurrent((last) => Math.max(last, stageIndex.installing));
      } else {
        if (next.stage) setCurrent(stageIndex[next.stage]);
        const started = Date.parse(next.startedAt ?? '');
        if (!Number.isNaN(started)) setStartedAt(started);
      }
      timer = setTimeout(() => void poll(), pollMs);
    };
    void poll();
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [sameHost]);

  const url = `https://${encodeURIComponent(address ?? '')}:8443/`;
  return (
    <Card>
      <PageHeading eyebrow="Setup" title="Installing" />
      {sameHost ? (
        <>
          <output className="sr-only">{steps[current]}</output>
          <StepList steps={stageSteps(current)} />
          {!answering && <p className="mb-2 text-content-muted">The appliance is restarting or not answering yet.</p>}
          <p className="mb-2 text-content-muted">This page updates by itself. Keep it open; the appliance restarts once.</p>
          {!address && (
            <p className="mb-2 text-content-muted">
              If the address changed, open the console at the address shown on the appliance console.
            </p>
          )}
        </>
      ) : (
        <>
          <p className="mb-2">The node installs and restarts now. When it is ready, open the console at</p>
          <p className="mb-4">
            <span className="break-all font-mono">{address}</span>
          </p>
          <a href={url} className={buttonClass('primary')}>Open the console</a>
        </>
      )}
      <p className="mt-4 text-content-muted">Elapsed time <span className="font-mono">{elapsedText(seconds)}</span></p>
    </Card>
  );
}
