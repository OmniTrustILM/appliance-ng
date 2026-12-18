import { Link } from 'react-router';
import { Alert } from '../../components/Alert';
import { Badge } from '../../components/Badge';
import { Card } from '../../components/Card';
import { PageHeading } from '../../components/PageHeading';
import { PageWidth } from '../../components/PageWidth';
import { Loading } from '../../components/Spinner';
import { expiryNotice, warnWithinMs } from '../certificate/expiry';
import { componentLabels, timeOfDay } from '../logging/debug';
import { formatBytes } from '../shared/format';
import { BackupCard, BackupWarnings } from './BackupSummary';
import { ConditionAreas } from './ConditionAreas';
import { UpdateNotice } from './UpdateNotice';
import { useStatus, type Status } from './useStatus';

const LINK = 'text-brand hover:underline';

const versionLabels: ReadonlyArray<readonly [keyof Status['versions'], string]> = [
  ['appliance', 'Appliance'],
  ['talos', 'Talos'],
  ['kubernetes', 'Kubernetes'],
  ['operator', 'ILM operator'],
  ['ilm', 'ILM'],
];

/**
 * The warning about the recovery kit once setup is complete: an expired talosconfig first, then out of date after a node
 * joined, not confirmed, or a talosconfig near its expiry.
 */
function recoveryKitNotice(status: Status, now: number) {
  const kit = status.recoveryKit;
  if (!kit || status.setup !== 'complete') return undefined;
  const notAfter = kit.talosconfigNotAfter ? new Date(kit.talosconfigNotAfter).getTime() : Infinity;
  if (notAfter <= now) return 'The talosconfig in the recovery kit has expired. Issue the kit again now.';
  if (kit.outOfDate) {
    return 'Recovery kit out of date: a node joined the cluster or replaced another since the kit was confirmed. Issue the kit again and confirm it.';
  }
  if (!kit.confirmed) return 'The recovery kit is not confirmed. Issue and store it before you rely on backups.';
  if (notAfter - now <= warnWithinMs) {
    return 'The talosconfig in the recovery kit expires within 30 days. Issue the kit again before then.';
  }
  if (kit.reissueRecommended) {
    return 'The cluster address or the voting nodes changed since the recovery kit was issued. Issue the kit again.';
  }
  return undefined;
}

/** The cluster in one line: the nodes ready of all, and whether it is healthy. */
function ClusterSummary({ status }: Readonly<{ status: Status }>) {
  const { cluster } = status;
  if (!cluster) return null;
  const unhealthy = status.conditions.some((c) => c.type === 'ClusterHealthy' && c.status === 'False');
  return (
    <p className="mt-3 text-sm text-content-muted">
      Cluster: {cluster.ready} of {cluster.nodes} {cluster.nodes === 1 ? 'node' : 'nodes'} ready{unhealthy ? ', not healthy' : ''}.{' '}
      <Link className={LINK} to="/cluster">Open the cluster page</Link>
    </p>
  );
}

/** The notice of the components that log at debug level, the one that ends first first; undefined when none does. */
function debugNotice(status: Status) {
  const debug = status.debugLogging ?? [];
  if (debug.length === 0) return undefined;
  const names = debug.map((d) => `${componentLabels[d.component]} until ${timeOfDay(d.until)}`);
  return `Debug logging is on for ${names.join(', ')}.`;
}

/**
 * The warnings that ask the administrator to act: a renewed ILM administrator credential, a certificate near its expiry,
 * the recovery kit, a data volume running low, a cluster of two voting nodes, the backups and a pending restart. Expiry dates are judged against now, the time of the last status read.
 */
function Warnings({ status, now }: Readonly<{ status: Status; now: number }>) {
  const lowSpace = status.dataVolume?.lowSpace;
  const certificate = status.certificate && expiryNotice(new Date(status.certificate.notAfter), now);
  const recoveryKit = recoveryKitNotice(status, now);
  return (
    <>
      {status.adminCredentialRenewed && (
        <Alert tone="warning">
          The ILM administrator certificate was renewed. The credential downloaded before no longer signs in to the
          ILM. <Link className={LINK} to="/wizard/done">Download the new credential</Link>
        </Alert>
      )}
      {recoveryKit && (
        <Alert tone="warning">
          {recoveryKit} <Link className={LINK} to="/recovery-kit">Open the recovery kit page</Link>
        </Alert>
      )}
      {certificate && (
        <Alert tone="warning">
          {certificate} <Link className={LINK} to="/certificate">Open the certificate page</Link>
        </Alert>
      )}
      {debugNotice(status) && (
        <Alert tone="warning">
          {debugNotice(status)} <Link className={LINK} to="/logging">Open the logging page</Link>
        </Alert>
      )}
      {lowSpace && (
        <Alert tone="warning">The data volume's free space is running low.</Alert>
      )}
      {status.cluster?.voting === 2 && (
        <Alert tone="warning">
          The cluster has two voting nodes: losing either one stops the cluster until it is back. Add a third voting node.
        </Alert>
      )}
      <BackupWarnings status={status} now={now} />
      {status.rebootRequired && (
        <Alert tone="warning">
          The node needs to restart to apply a change. <Link className={LINK} to="/system">Open the system page</Link>
        </Alert>
      )}
    </>
  );
}

/** The console's start page: the state of the appliance, refreshed every five seconds. */
export function DashboardPage() {
  const { status, error, checkedAt } = useStatus();
  const complete = status?.setup === 'complete';
  const ready = status?.conditions.filter((c) => c.status === 'True').length ?? 0;

  return (
    <PageWidth wide>
      <div className="flex items-start justify-between gap-3">
        <div>
          <PageHeading
            title="Appliance"
            lead={
              <>
                {status?.nodeAddress && <><span className="font-mono">{status.nodeAddress}</span> · </>}
                Refreshed every five seconds
              </>
            }
          />
        </div>
        {status && <Badge tone={complete ? 'ok' : 'wait'}>{complete ? 'Setup complete' : 'Setup in progress'}</Badge>}
      </div>
      {error && <Alert tone="error">{error}</Alert>}
      {!status && !error && <Loading />}
      {status && (
        <>
          <Warnings status={status} now={checkedAt} />
          <UpdateNotice />
          <div className="grid gap-4 sm:grid-cols-2">
            <Card>
              <h2 className="mb-3 text-base font-semibold">Setup</h2>
              <p>{complete ? 'Setup is complete.' : 'Setup is not complete.'}</p>
              <p className="mt-1 text-sm">
                {complete
                  ? <Link className={LINK} to="/wizard/done">ILM address and administrator credential</Link>
                  : <Link className={LINK} to="/wizard/">Continue the setup</Link>}
              </p>
              {status.addonStep && <p className="mt-3 text-sm text-content-muted">Installing add-on: {status.addonStep}</p>}
              <ClusterSummary status={status} />
              {status.dataVolume && (
                <p className="mt-3 text-sm text-content-muted">
                  Data volume: {formatBytes(status.dataVolume.freeBytes)} free of {formatBytes(status.dataVolume.sizeBytes)}
                </p>
              )}
              {status.certificate && (
                <p className="mt-3 text-sm text-content-muted">
                  Certificate valid until <span>{new Date(status.certificate.notAfter).toLocaleDateString()}</span>
                </p>
              )}
            </Card>
            <Card>
              <h2 className="mb-3 text-base font-semibold">Versions</h2>
              <dl className="m-0">
                {versionLabels.filter(([key]) => status.versions[key]).map(([key, label]) => (
                  <div key={key} className="flex justify-between gap-3 border-b border-divider py-2 text-sm last:border-b-0">
                    <dt className="text-content-muted">{label}</dt>
                    <dd className="m-0 font-mono text-[13px]">{status.versions[key]}</dd>
                  </div>
                ))}
              </dl>
            </Card>
            {status.backup && (
              <div className="sm:col-span-2">
                <BackupCard backup={status.backup} />
              </div>
            )}
            <div className="sm:col-span-2">
              <Card>
                <div className="mb-3 flex items-baseline justify-between">
                  <h2 className="text-base font-semibold">Conditions</h2>
                  <small className="text-xs text-content-muted">{ready} of {status.conditions.length} ready</small>
                </div>
                <ConditionAreas conditions={status.conditions} connectors={status.connectors} />
              </Card>
            </div>
          </div>
        </>
      )}
    </PageWidth>
  );
}
