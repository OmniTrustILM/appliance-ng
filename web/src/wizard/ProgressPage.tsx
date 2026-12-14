import { useEffect } from 'react';
import type { components } from '../api/schema';
import { Alert } from '../components/Alert';
import { Button } from '../components/Button';
import { Card } from '../components/Card';
import { PageHeading } from '../components/PageHeading';
import { StepList, stateOf, type StepState } from '../components/StepList';
import { ConditionList } from '../console/dashboard/ConditionList';
import { useStatus } from '../console/dashboard/useStatus';
import { RootCaLink } from './RootCaLink';

const platformStep = 'ILM platform';
type Condition = components['schemas']['Condition'];

/** The add-on steps in order, then the platform: those before the current add-on are done. */
function installSteps(addonSteps: string[], addonStep: string | undefined, addons?: Condition, platform?: Condition) {
  const platformDone = platform?.status === 'True';
  const addonsDone = addons?.status === 'True' || platformDone;
  const at = addonsDone ? addonSteps.length : addonSteps.indexOf(addonStep ?? '');
  const steps: { label: string; state: StepState; note?: string }[] = addonSteps.map((label, index) => ({
    label,
    state: stateOf(index, at),
  }));
  const platformState: StepState = platformDone ? 'done' : stateOf(addonSteps.length, at);
  steps.push({ label: platformStep, state: platformState, note: platformState === 'current' ? platform?.message : undefined });
  return steps;
}

/** Follows the installation of the platform; it finishes by itself when the setup is complete. */
export function ProgressPage({ onBack, onComplete }: Readonly<{ onBack: () => void; onComplete: () => void }>) {
  const { status, error } = useStatus();
  const complete = status?.setup === 'complete';
  const conditions = status?.conditions ?? [];
  const addonSteps = status?.addonSteps ?? [];
  const steps = installSteps(
    addonSteps,
    status?.addonStep,
    conditions.find(({ type }) => type === 'AddonsReady'),
    conditions.find(({ type }) => type === 'PlatformReady'),
  );
  const done = steps.filter(({ state }) => state === 'done').length;
  // An add-on that is not ready keeps its reason and message here, whatever step it names.
  const details = conditions.filter(({ type, status: state }) => type === 'AddonsReady' ? state !== 'True' : type !== 'PlatformReady');
  const certificateIssued = conditions.some(({ type, status: state }) => type === 'CertificateReady' && state === 'True');

  useEffect(() => {
    if (complete) onComplete();
  }, [complete, onComplete]);

  return (
    <Card back={<Button variant="secondary" onClick={onBack}>Change the answers</Button>}>
      <PageHeading
        eyebrow="Platform"
        title="Installing the platform"
        lead="This page updates by itself every few seconds. Keep it open and do not reload it. You can change the answers until the setup is complete."
      />
      {error && <Alert tone="error">{error}</Alert>}
      {error && certificateIssued && (
        <Alert tone="warning">
          If this page stopped refreshing, the setup may be complete and the console now uses the built-in certificate.
          Reload the page and accept the new certificate, or trust the root certificate first.
        </Alert>
      )}
      {status?.addonStep && <Alert tone="info" busy>Installing add-on: {status.addonStep}</Alert>}
      {status && conditions.length === 0 && <p className="text-content-muted">The platform has not reported anything yet.</p>}
      {status && (
        <>
          <progress aria-label="Installation progress" className="mb-2 h-2 w-full accent-brand" value={done} max={steps.length} />
          <StepList steps={steps} />
        </>
      )}
      {details.length > 0 && (
        <>
          <h2 className="mb-1 mt-4 text-base font-semibold">Details</h2>
          <ConditionList conditions={details} markers />
        </>
      )}
      {certificateIssued && (
        <div className="mt-4">
          <Alert tone="info">
            When the setup completes, the console switches from its self-signed certificate to the built-in
            certificate. Your browser will warn about the new certificate; download the root certificate and trust it
            first to avoid that.
          </Alert>
          <p><RootCaLink /></p>
        </div>
      )}
    </Card>
  );
}
