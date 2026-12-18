import { type RefObject, useCallback, useEffect, useRef } from 'react';
import { Link } from 'react-router';
import { api, slowRequestTimeoutMs, timeoutSignal } from '../../api/client';
import type { components } from '../../api/schema';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Loading } from '../../components/Spinner';
import { useLoaded } from '../shared/useLoaded';
import { ComponentLog } from './ComponentLog';
import { Events, Ilm, Pods, ProbeResult, Section, Steps } from './ComponentSections';
import { problemText } from './DeploymentList';
import { Replicas, StateMark } from './StateMark';
import type { DeploymentNode } from './useDeployment';
import { when } from './when';

type Details = components['schemas']['ComponentDetails'];

const LINK = 'text-brand hover:underline';
const SMALL = '!h-8 !px-3 !text-[13px]';

/** The panel of an external service: its probe, run again on each read, and where its settings are changed. */
function ExternalPanel({ details, onRunAgain }: Readonly<{ details: Details; onRunAgain: () => void }>) {
  return (
    <Section title="Check">
      {details.probe && <ProbeResult probe={details.probe} />}
      <div className="mt-3 flex flex-wrap items-center gap-3">
        <Button variant="secondary" className={SMALL} onClick={onRunAgain}>Run again</Button>
        <Link className={`${LINK} text-sm`} to="/platform">Change the settings on the Components page</Link>
      </div>
    </Section>
  );
}

function InClusterPanel({ id, details }: Readonly<{ id: string; details: Details }>) {
  return (
    <>
      {details.steps.length > 0 && <Section title="Steps"><Steps steps={details.steps} /></Section>}
      {details.ilm && <Section title="ILM"><Ilm ilm={details.ilm} /></Section>}
      <Section title="Pods"><Pods pods={details.pods} truncated={details.podsTruncated} /></Section>
      <Section title="Events"><Events events={details.events} truncated={details.eventsTruncated} /></Section>
      <Section title="Log"><ComponentLog id={id} pods={details.pods} /></Section>
    </>
  );
}

/** The widths at which the panel, at most 560 px wide, covers the whole page. */
const FULL_WIDTH = '(max-width: 560px)';

/** Makes inert every element beside el and beside each of its ancestors, and returns those it made inert. */
function inertAround(el: HTMLElement): Element[] {
  const made: Element[] = [];
  for (let node: HTMLElement | null = el; node && node !== document.body; node = node.parentElement) {
    for (const sibling of node.parentElement?.children ?? []) {
      if (sibling !== node && !sibling.hasAttribute('inert')) {
        sibling.setAttribute('inert', '');
        made.push(sibling);
      }
    }
  }
  return made;
}

/** The ancestors of el up to and including <body>: those whose children inertAround makes inert. */
function ancestorsOf(el: HTMLElement): HTMLElement[] {
  const out: HTMLElement[] = [];
  for (let node = el.parentElement; node && node !== document.documentElement; node = node.parentElement) out.push(node);
  return out;
}

/**
 * Keeps the page behind the panel inert while the panel covers it, so that Tab stays within the panel. What the page
 * shows beside the panel after it opened is made inert too.
 */
function useInertBehind(panel: RefObject<HTMLElement | null>) {
  useEffect(() => {
    const media = window.matchMedia(FULL_WIDTH);
    let made: Element[] = [];
    const extend = () => {
      if (panel.current) made.push(...inertAround(panel.current));
    };
    const added = new MutationObserver(extend);
    const release = () => {
      added.disconnect();
      made.forEach((e) => e.removeAttribute('inert'));
      made = [];
    };
    const apply = () => {
      release();
      if (!media.matches || !panel.current) return;
      extend();
      ancestorsOf(panel.current).forEach((a) => added.observe(a, { childList: true }));
    };
    apply();
    media.addEventListener('change', apply);
    return () => {
      media.removeEventListener('change', apply);
      release();
    };
  }, [panel]);
}

type DrawerProps = Readonly<{
  id: string;
  /** The node as the map shows it, until the details are read. */
  node?: DeploymentNode;
  nameOf: (id: string) => string;
  onClose: () => void;
}>;

/**
 * The details of one component in a panel on the right, beside the page, read when it opens and on Refresh.
 * Escape, Close or a press outside it closes it, and the focus goes back to what opened it. Where it covers the page, the page is inert.
 */
export function ComponentDrawer({ id, node: mapNode, nameOf, onClose }: DrawerProps) {
  // The details of an external service wait for its check, which the appliance gives up within minutes.
  const load = useCallback(
    () => api.GET('/deployment/components/{id}', { params: { path: { id } }, signal: timeoutSignal(slowRequestTimeoutMs) }),
    [id],
  );
  const { data: details, error, reload } = useLoaded(load);
  const panel = useRef<HTMLDialogElement>(null);
  const node = details?.node ?? mapNode;
  const titleId = `component-${id}-title`;
  // Before the focus goes back to what opened the panel, the page around it is no longer inert.
  useInertBehind(panel);

  useEffect(() => {
    const opener = document.activeElement;
    panel.current?.focus();
    return () => {
      if (opener instanceof HTMLElement) opener.focus();
    };
  }, []);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    // A press outside the panel closes it. A link navigates by itself: a component's link opens its details in place
    // of these, in one step of the history.
    const onPress = (e: PointerEvent) => {
      if (!(e.target instanceof Element) || panel.current?.contains(e.target) || e.target.closest('a')) return;
      onClose();
    };
    document.addEventListener('keydown', onKey);
    document.addEventListener('pointerdown', onPress);
    return () => {
      document.removeEventListener('keydown', onKey);
      document.removeEventListener('pointerdown', onPress);
    };
  }, [onClose]);

  const problem = node && problemText(node, nameOf);

  return (
    <dialog
      open
      ref={panel}
      aria-labelledby={titleId}
      tabIndex={-1}
      className="fixed inset-y-0 right-0 left-auto z-20 m-0 h-full w-full max-w-[560px] overflow-y-auto border-l border-divider bg-surface-raised p-5 text-content shadow-card outline-none sm:p-6"
    >
      <div className="flex items-start justify-between gap-3">
        <div>
          <h2 id={titleId} className="text-lg font-semibold">{node?.displayName ?? id}</h2>
          {node && (
            <p className="mt-1 flex flex-wrap items-center gap-2 text-sm text-content-muted">
              <StateMark state={node.state} />
              <Replicas ready={node.ready} desired={node.desired} />
              {node.external && 'external'}
              {node.since && <span>since {when(node.since)}</span>}
            </p>
          )}
        </div>
        <div className="flex gap-2">
          {!node?.external && <Button variant="secondary" className={SMALL} onClick={reload}>Refresh</Button>}
          <Button variant="ghost" className={SMALL} onClick={onClose}>Close</Button>
        </div>
      </div>
      {problem && <p className="mt-3 text-sm"><span className="font-semibold">Problem:</span> {problem}</p>}
      {error && <div className="mt-3"><Alert tone="error">{error}</Alert></div>}
      {!details && !error && <Loading />}
      {details && (details.node.external
        ? <ExternalPanel details={details} onRunAgain={reload} />
        : <InClusterPanel id={id} details={details} />)}
      <p className="mt-6 border-t border-divider pt-3 text-sm text-content-muted">
        Need more? <Link className={LINK} to="/system#support-bundle">Create a support bundle</Link>
      </p>
    </dialog>
  );
}
