import { useCallback, useState } from 'react';
import { api, timeoutSignal } from '../../api/client';
import type { components } from '../../api/schema';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { cx } from '../../components/cx';
import { INPUT } from '../../components/Field';
import { Loading } from '../../components/Spinner';
import { useLoaded } from '../shared/useLoaded';

type Pod = components['schemas']['ComponentPod'];

const SMALL = '!h-8 !px-3 !text-[13px]';
export const truncationNote = 'Older lines are not shown. The support bundle has up to 10 MB per container.';

type Selection = Readonly<{ id: string; pod: string; container: string; previous: boolean }>;

/** One log, read when it is shown and again on Refresh; Copy puts its lines on the clipboard. */
function LogView({ id, pod, container, previous }: Selection) {
  const load = useCallback(
    () => api.GET('/deployment/components/{id}/log', { params: { path: { id }, query: { pod, container, previous } }, signal: timeoutSignal() }),
    [id, pod, container, previous],
  );
  const { data, error, reload } = useLoaded(load);
  const [copied, setCopied] = useState(false);

  async function copy() {
    try {
      await navigator.clipboard.writeText(data?.lines.join('\n') ?? '');
      setCopied(true);
    } catch {
      setCopied(false);
    }
  }

  return (
    <>
      <div className="mb-2 flex gap-2">
        <Button variant="secondary" className={SMALL} aria-label="Refresh log" onClick={reload}>Refresh</Button>
        <Button variant="secondary" className={SMALL} disabled={!data} onClick={() => void copy()}>{copied ? 'Copied' : 'Copy'}</Button>
      </div>
      {error && <Alert tone="error">{error}</Alert>}
      {!data && !error && <Loading />}
      {data?.truncated && <p className="mb-2 text-[13px] text-content-muted">{truncationNote}</p>}
      {data && (
        <pre aria-label="Log" className="max-h-96 overflow-auto rounded-md bg-surface-sunken p-3 font-mono text-xs whitespace-pre-wrap [overflow-wrap:anywhere]">
          {data.lines.length > 0 ? data.lines.join('\n') : 'The log is empty.'}
        </pre>
      )}
    </>
  );
}

const noContainer = <p className="text-sm text-content-muted">No container to read a log from.</p>;

/** The log of one of the component's containers: pod and container are chosen, and the previous run when it restarted. */
export function ComponentLog({ id, pods }: Readonly<{ id: string; pods: Pod[] }>) {
  const [podName, setPodName] = useState(pods[0]?.name ?? '');
  const pod = pods.find((p) => p.name === podName) ?? pods[0];
  const [containerName, setContainerName] = useState(pod?.containers[0]?.name ?? '');
  const container = pod?.containers.find((c) => c.name === containerName) ?? pod?.containers[0];
  const [previous, setPrevious] = useState(false);

  if (!pod) return noContainer;
  // The previous run is offered only for a container that restarted, which is where a crash loop's cause sits.
  const showPrevious = previous && (container?.restarts ?? 0) > 0;

  return (
    <>
      <div className="mb-2 flex flex-wrap items-end gap-2">
        <div>
          <label htmlFor="log-pod" className="mb-1 block text-xs text-content-muted">Pod</label>
          <select
            id="log-pod"
            className={cx(INPUT, '!h-8 !text-[13px]')}
            value={pod.name}
            onChange={(e) => {
              setPodName(e.target.value);
              setContainerName('');
              setPrevious(false);
            }}
          >
            {pods.map((p) => <option key={p.name} value={p.name}>{p.name}</option>)}
          </select>
        </div>
        {container && (
          <div>
            <label htmlFor="log-container" className="mb-1 block text-xs text-content-muted">Container</label>
            <select
              id="log-container"
              className={cx(INPUT, '!h-8 !text-[13px]')}
              value={container.name}
              onChange={(e) => {
                setContainerName(e.target.value);
                setPrevious(false);
              }}
            >
              {pod.containers.map((c) => <option key={c.name} value={c.name}>{c.name}</option>)}
            </select>
          </div>
        )}
        {container && container.restarts > 0 && (
          <fieldset className="flex gap-1">
            <legend className="sr-only">Run</legend>
            <Button variant={showPrevious ? 'secondary' : 'primary'} className={SMALL} aria-pressed={!showPrevious} onClick={() => setPrevious(false)}>Current</Button>
            <Button variant={showPrevious ? 'primary' : 'secondary'} className={SMALL} aria-pressed={showPrevious} onClick={() => setPrevious(true)}>Previous</Button>
          </fieldset>
        )}
      </div>
      {container
        ? (
            <LogView
              key={`${pod.name}/${container.name}/${showPrevious}`}
              id={id}
              pod={pod.name}
              container={container.name}
              previous={showPrevious}
            />
          )
        : noContainer}
    </>
  );
}
