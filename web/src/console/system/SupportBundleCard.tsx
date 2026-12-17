import { useCallback, useEffect, useRef, useState } from 'react';
import { api, timeoutSignal } from '../../api/client';
import type { components } from '../../api/schema';
import { apiBase } from '../../base';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Card } from '../../components/Card';
import { ChoiceField } from '../../components/ChoiceField';
import { INPUT } from '../../components/Field';
import { Loading } from '../../components/Spinner';
import { attempt, unreachable } from '../../setup/failure';
import { formatBytes } from '../shared/format';

type BundleStatus = components['schemas']['SupportBundleStatus'];
type Window = NonNullable<BundleStatus['window']>;
type Step = NonNullable<BundleStatus['step']>;

const pollMs = 2000;
const bundleFile = `${apiBase}/support/bundle/file`;
const goneMessage = 'The bundle is no longer available (another one replaced it, it expired or the active manager changed).';

const windows: { value: Window; label: string }[] = [
  { value: '1h', label: 'Last hour' },
  { value: '6h', label: 'Last 6 hours' },
  { value: '24h', label: 'Last 24 hours' },
  { value: 'all', label: 'Everything still kept' },
];

const stepLabels: Record<Step, string> = {
  appliance: 'Appliance state',
  audit: 'Audit log',
  kubernetes: 'Kubernetes objects',
  logs: 'Container logs',
  talos: 'Talos nodes',
};

async function readBundle() {
  // Marked as a background refresh, the read does not keep an unattended session from going idle.
  const result = await attempt(() => api.GET('/support/bundle', { params: { header: { 'X-Background-Refresh': '1' } }, signal: timeoutSignal() }));
  if (result?.data) return { bundle: result.data };
  return { error: result ? (result.error?.message ?? 'The support bundle could not be read.') : unreachable, notFound: result?.response.status === 404 };
}

function startDownload() {
  const link = document.createElement('a');
  link.href = bundleFile;
  link.download = '';
  link.click();
}

/** The state of the bundle, polled while one is collected or a read fails; refresh reads it now. */
function useBundle() {
  const [bundle, setBundle] = useState<BundleStatus>();
  const [error, setError] = useState<string>();
  const [reads, setReads] = useState(0);
  // The last state read, which a failed read does not erase.
  const last = useRef<BundleStatus['state'] | undefined>(undefined);
  const refresh = useCallback(() => setReads((n) => n + 1), []);

  useEffect(() => {
    let active = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    async function poll() {
      const result = await readBundle();
      if (!active) return;
      if (result.bundle) {
        setBundle(result.bundle);
        last.current = result.bundle.state;
      }
      setError(result.error);
      // A failed read is retried: the bundle it would have shown, such as one just created, may be collected.
      if (result.error || last.current === 'running') timer = setTimeout(poll, pollMs);
    }
    void poll();
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [reads]);

  return { bundle, error, refresh };
}

function Options({ encryptAvailable, busy, onCreate }: Readonly<{ encryptAvailable: boolean; busy: boolean; onCreate: (body: components['schemas']['SupportBundleRequest']) => void }>) {
  const [window, setWindow] = useState<Window>('24h');
  const [includeIlmLogs, setIncludeIlmLogs] = useState(true);
  const [encrypt, setEncrypt] = useState(false);
  return (
    <>
      <div className="mb-[18px]">
        <label htmlFor="bundle-window" className="mb-1.5 block text-sm font-medium">Logs of the last</label>
        <select id="bundle-window" className={INPUT} value={window} onChange={(e) => setWindow(e.target.value as Window)}>
          {windows.map(({ value, label }) => <option key={value} value={value}>{label}</option>)}
        </select>
      </div>
      <ChoiceField
        type="checkbox"
        label="Include ILM application logs"
        description="All logs of the ILM namespace, including PostgreSQL, RabbitMQ and Keycloak."
        checked={includeIlmLogs}
        onChange={(e) => setIncludeIlmLogs(e.target.checked)}
      />
      {encryptAvailable && (
        <ChoiceField type="checkbox" label="Encrypt for OmniTrust support" checked={encrypt} onChange={(e) => setEncrypt(e.target.checked)} />
      )}
      <Button busy={busy} onClick={() => onCreate({ window, includeIlmLogs, encrypt: encryptAvailable && encrypt })}>Create bundle</Button>
    </>
  );
}

function Progress({ bundle }: Readonly<{ bundle: BundleStatus }>) {
  return (
    <div>
      <p className="mb-2 text-sm">Collecting: {bundle.step ? stepLabels[bundle.step] : 'starting'}</p>
      <progress
        aria-label="Collection progress"
        value={bundle.progress}
        max={100}
        className="block h-1.5 w-full appearance-none overflow-hidden rounded-full bg-divider [&::-moz-progress-bar]:rounded-full [&::-moz-progress-bar]:bg-brand [&::-webkit-progress-bar]:bg-divider [&::-webkit-progress-value]:rounded-full [&::-webkit-progress-value]:bg-brand"
      />
    </div>
  );
}

function Ready({ bundle, busy, onDownload, onDelete }: Readonly<{ bundle: BundleStatus; busy: boolean; onDownload: () => void; onDelete: () => void }>) {
  const created = bundle.created ? new Date(bundle.created).toLocaleString() : '';
  return (
    <>
      <p className="mb-4 text-sm text-content-muted">
        {formatBytes(bundle.sizeBytes ?? 0)}, created {created}. Deleted automatically after 24 hours.
      </p>
      <div className="flex flex-col gap-2 sm:flex-row">
        <Button busy={busy} onClick={onDownload}>Download</Button>
        <Button variant="secondary" busy={busy} onClick={onDelete}>Delete</Button>
      </div>
    </>
  );
}

/** "Support bundle": creates a bundle of the appliance's state and logs, follows its collection and offers it for download. */
export function SupportBundleCard() {
  const { bundle, error, refresh } = useBundle();
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<string>();
  // The creation time of the bundle a download found gone, until a new one is created.
  const [gone, setGone] = useState<string>();
  const box = useRef<HTMLDivElement>(null);

  // A link to the card, such as the one in a component's details, opens the page at the card.
  useEffect(() => {
    if (window.location.hash === '#support-bundle') box.current?.scrollIntoView();
  }, []);

  async function call(request: () => Promise<{ response: Response; error?: { message?: string } }>) {
    setBusy(true);
    setFailure(undefined);
    const result = await attempt(request);
    if (!result) setFailure(unreachable);
    else if (!result.response.ok) setFailure(result.error?.message ?? 'The appliance could not process the request.');
    refresh();
    setBusy(false);
  }

  const create = (body: components['schemas']['SupportBundleRequest']) => {
    setGone(undefined);
    return call(() => api.POST('/support/bundle', { body, signal: timeoutSignal() }));
  };
  const remove = () => call(() => api.DELETE('/support/bundle', { signal: timeoutSignal() }));

  // The bundle is kept only by the active manager and for a limited time, and another one may have replaced it, so its
  // state is read again first.
  async function download(created = '') {
    setBusy(true);
    setFailure(undefined);
    const result = await readBundle();
    setBusy(false);
    if (result.bundle?.state === 'ready' && result.bundle.created === created) {
      setGone(undefined);
      startDownload();
      return;
    }
    if (result.bundle || result.notFound) {
      setGone(created);
      refresh();
      return;
    }
    setFailure(result.error);
  }

  let content;
  if (!bundle) content = error ? null : <Loading />;
  else if (bundle.state === 'running') content = <Progress bundle={bundle} />;
  else if (bundle.state === 'ready' && bundle.created !== gone) {
    content = <Ready bundle={bundle} busy={busy} onDownload={() => void download(bundle.created)} onDelete={() => void remove()} />;
  }
  else {
    content = (
      <>
        {bundle.state === 'failed' && <Alert tone="error">{bundle.error ?? 'The support bundle could not be collected.'}</Alert>}
        <Options encryptAvailable={bundle.encryptAvailable} busy={busy} onCreate={(body) => void create(body)} />
      </>
    );
  }

  return (
    <div id="support-bundle" ref={box}>
      <Card>
        <h2 className="mb-2 text-lg font-semibold">Support bundle</h2>
        <p className="mb-4 text-sm text-content-muted">
          Collects the appliance's state and logs for OmniTrust support. Secrets are never included; passwords, keys and tokens in logs are replaced with &lt;redacted&gt;. You can open the file and read it before sending it.
        </p>
        {error && <Alert tone="error">{error}</Alert>}
        {failure && <Alert tone="error">{failure}</Alert>}
        {gone !== undefined && <Alert tone="info">{goneMessage}</Alert>}
        {content}
      </Card>
    </div>
  );
}
