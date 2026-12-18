import type { ReactNode } from 'react';
import type { components } from '../../api/schema';
import { when } from './when';

type Schemas = components['schemas'];
type Step = Schemas['ComponentStep'];
type Probe = Schemas['ComponentProbe'];

const NOTE = 'mt-1 text-[13px] text-content-muted';

const stepLabels: Record<Step['name'], string> = {
  scheduled: 'Scheduled',
  imagePulled: 'Image pulled',
  running: 'Running',
  ready: 'Ready',
  registered: 'Registered in ILM',
  approved: 'Approved',
};

const stepResults: Record<Step['result'], { icon: string; word: string; tone: string }> = {
  done: { icon: '✓', word: 'done', tone: 'text-success' },
  failed: { icon: '✕', word: 'failed', tone: 'text-danger' },
  notReached: { icon: '–', word: 'not reached', tone: 'text-content-muted' },
};

const probeReasons: Record<NonNullable<Probe['reason']>, string> = {
  unreachable: 'cannot be reached',
  untrusted: 'its certificate is not trusted',
  authFailed: 'refused the saved credentials',
  notFound: 'the database, virtual host or realm does not exist',
  timeout: 'did not answer in time',
  invalid: 'answered something unexpected',
  failed: 'the check failed',
};

const ilmStatuses: Record<string, string> = {
  connected: 'connected',
  waitingForApproval: 'waiting for approval',
  offline: 'offline',
  notListed: 'not listed',
};

/** A titled part of the panel. */
export function Section({ title, children }: Readonly<{ title: string; children: ReactNode }>) {
  return (
    <section className="mt-5">
      <h3 className="mb-2 text-sm font-semibold">{title}</h3>
      {children}
    </section>
  );
}

/** The steps from scheduling to approval, each done, failed or not reached, with its time when known. */
export function Steps({ steps }: Readonly<{ steps: Step[] }>) {
  return (
    <ol className="m-0 flex list-none flex-wrap gap-x-4 gap-y-1 p-0 text-sm">
      {steps.map((step) => {
        const result = stepResults[step.result];
        return (
          <li key={step.name}>
            {stepLabels[step.name]}{' '}
            <span className={result.tone}><span aria-hidden="true">{result.icon}</span> {result.word}</span>
            {step.time && <span className="text-content-muted"> {when(step.time)}</span>}
          </li>
        );
      })}
    </ol>
  );
}

/** ILM's view of a connector: its status, its last refusal with ILM's answer, and the conditions of its resource. */
export function Ilm({ ilm }: Readonly<{ ilm: Schemas['ComponentILM'] }>) {
  const { refusal } = ilm;
  return (
    <div className="text-sm">
      <p>
        {ilmStatuses[ilm.status] ?? ilm.status}
        {ilm.statusTime && <span className="text-content-muted"> since {when(ilm.statusTime)}</span>}
      </p>
      {ilm.noAnswerSince && <p className={NOTE}>no answer recorded since {when(ilm.noAnswerSince)}</p>}
      {refusal && (
        <div className="mt-2">
          <p>Refused (HTTP {refusal.httpStatus}) at {when(refusal.time)}: {refusal.reason}</p>
          {refusal.answer && (
            <blockquote className="mt-1 border-l-2 border-divider pl-3 font-mono text-xs [overflow-wrap:anywhere]">{refusal.answer}</blockquote>
          )}
        </div>
      )}
      {ilm.conditions && ilm.conditions.length > 0 && (
        <ul className="mt-2 list-none p-0">
          {ilm.conditions.map((c) => (
            <li key={c.type} className={NOTE}>
              {c.type}: {c.status}{c.reason && ` (${c.reason})`}{c.message && ` ${c.message}`}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

/** The component's pods with their node, phase, restarts and the last termination of each container. */
export function Pods({ pods, truncated }: Readonly<{ pods: Schemas['ComponentPod'][]; truncated: boolean }>) {
  if (pods.length === 0) return <p className="text-sm text-content-muted">No pods.</p>;
  return (
    <ul className="m-0 list-none p-0 text-sm">
      {pods.map((pod) => (
        <li key={pod.name} className="border-t border-divider py-2 first:border-t-0">
          <span className="font-mono text-[13px] [overflow-wrap:anywhere]">{pod.name}</span>
          <span className="text-content-muted"> · {pod.node} · {pod.phase} · restarts {pod.restarts}</span>
          {pod.containers.filter((c) => c.lastTermination).map(({ name, lastTermination: t }) => (
            <div key={name} className={NOTE}>
              {name}: last exit {t?.reason}, code {t?.exitCode}{t && `, ${when(t.time)}`}
            </div>
          ))}
        </li>
      ))}
      {truncated && <li className={NOTE}>More pods exist than are listed.</li>}
    </ul>
  );
}

/** The events of the last hour, newest first, one line per reason and message with its count. */
export function Events({ events, truncated }: Readonly<{ events: Schemas['ComponentEvent'][]; truncated: boolean }>) {
  if (events.length === 0) return <p className="text-sm text-content-muted">No events in the last hour.</p>;
  return (
    <ul className="m-0 list-none p-0 text-sm">
      {events.map((e) => (
        <li key={`${e.time}-${e.reason}-${e.message}`} className="border-t border-divider py-2 first:border-t-0">
          <span className="text-content-muted">{when(e.time)}</span> {e.type} {e.reason}
          {e.count > 1 && <span className="text-content-muted"> ×{e.count}</span>}
          <div className="text-[13px] [overflow-wrap:anywhere]">{e.message}</div>
        </li>
      ))}
      {truncated && <li className={NOTE}>Older events are not shown.</li>}
    </ul>
  );
}

/** The check of an external service: the host, the result and when it ran. */
export function ProbeResult({ probe }: Readonly<{ probe: Probe }>) {
  return (
    <dl className="m-0 grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
      <dt className="text-content-muted">Host</dt>
      <dd className="m-0 font-mono text-[13px] [overflow-wrap:anywhere]">{probe.host}</dd>
      <dt className="text-content-muted">Result</dt>
      <dd className="m-0">{probe.result === 'ready' ? 'ready' : probeReasons[probe.reason ?? 'failed']}</dd>
      <dt className="text-content-muted">Checked</dt>
      <dd className="m-0">{when(probe.time)}</dd>
    </dl>
  );
}
