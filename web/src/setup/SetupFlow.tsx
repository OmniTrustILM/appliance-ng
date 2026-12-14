import { useCallback, useEffect, useState } from 'react';
import { api, setCsrfToken, timeoutSignal } from '../api/client';
import { basePath } from '../base';
import { Alert } from '../components/Alert';
import { PageWidth } from '../components/PageWidth';
import { Loading } from '../components/Spinner';
import { StepIndicator } from '../components/StepIndicator';
import { AdminPage } from './AdminPage';
import { ApplyingPage } from './ApplyingPage';
import { CodePage } from './CodePage';
import { attempt, unreachable } from './failure';
import { ModePage, type Mode } from './ModePage';
import { NodePage } from './NodePage';
import { ReviewPage, type Answers } from './ReviewPage';
import { TotpPage } from './TotpPage';

type Step = 'code' | 'mode' | 'admin' | 'totp' | 'node' | 'apply' | 'applying';

const steps: { step: Step; label: string }[] = [
  { step: 'code', label: 'Code' },
  { step: 'mode', label: 'Choice' },
  { step: 'admin', label: 'Administrator' },
  { step: 'totp', label: 'Authenticator' },
  { step: 'node', label: 'Node' },
  { step: 'apply', label: 'Review' },
  { step: 'applying', label: 'Installing' },
];

/**
 * Asks the readiness when the setup state is gone: while the node installs, the setup server is closed and only the
 * readiness answers. A ready appliance gets the console and the page keeps loading until it opens.
 */
async function resumeInstall(): Promise<{ step?: Step; error?: string }> {
  const readiness = await attempt(() => api.GET('/readiness', { signal: timeoutSignal() }));
  if (!readiness?.data) return { error: unreachable };
  if (readiness.data.signIn) {
    window.location.assign(`${basePath}/`);
    return {};
  }
  return { step: 'applying' };
}

/** Wizard part 1. The server keeps the answers; this page keeps only what the summary needs, in memory. */
export function SetupFlow() {
  const [step, setStep] = useState<Step>();
  const [error, setError] = useState<string>();
  const [mode, setMode] = useState<Mode>();
  const [modeReturn, setModeReturn] = useState<'admin' | 'apply'>('admin');
  const [user, setUser] = useState<string>();
  const [node, setNode] = useState<Answers['node']>();
  const [address, setAddress] = useState<string>();

  useEffect(() => {
    let active = true;
    void (async () => {
      const result = await attempt(() => api.GET('/setup/state'));
      if (result?.data) {
        if (!active) return;
        setCsrfToken(result.data.csrfToken);
        return setStep(result.data.step);
      }
      const resumed = await resumeInstall();
      if (!active) return;
      setStep(resumed.step);
      setError(resumed.error);
    })();
    return () => {
      active = false;
    };
  }, []);

  const expired = useCallback(() => {
    setCsrfToken(undefined);
    setMode(undefined);
    setModeReturn('admin');
    setStep('code');
  }, []);

  if (error) return <PageWidth><Alert tone="error">{error}</Alert></PageWidth>;
  if (!step) return <PageWidth><Loading /></PageWidth>;

  return (
    <PageWidth>
      <StepIndicator steps={steps.map(({ label }) => label)} current={steps.findIndex((s) => s.step === step)} />
      {step === 'code' && <CodePage onDone={() => setStep('mode')} />}
      {step === 'mode' && (
        <ModePage
          initial={mode}
          onDone={(chosen) => { setMode(chosen); setStep(modeReturn); }}
          onExpired={expired}
        />
      )}
      {step === 'admin' && (
        <AdminPage
          onBack={() => { setModeReturn('admin'); setStep('mode'); }}
          onDone={(name) => { setUser(name); setStep('totp'); }}
          onExpired={expired}
        />
      )}
      {step === 'totp' && <TotpPage onDone={() => setStep('node')} onExpired={expired} />}
      {step === 'node' && (
        <NodePage
          initial={node}
          onDone={(saved, newAddress) => { setNode(saved); setAddress(newAddress); setStep('apply'); }}
          onExpired={expired}
        />
      )}
      {step === 'apply' && (
        <ReviewPage
          answers={user && node ? { user, node } : undefined}
          mode={mode}
          onChangeMode={() => { setModeReturn('apply'); setStep('mode'); }}
          onBack={() => setStep('node')}
          onDone={() => setStep('applying')}
          onExpired={expired}
        />
      )}
      {step === 'applying' && <ApplyingPage address={address} />}
    </PageWidth>
  );
}
