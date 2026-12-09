import { useState } from 'react';
import { api } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { ChoiceField } from '../../components/ChoiceField';
import { attempt, unreachable } from '../../setup/failure';
import { testResultText, type HsmProfile } from './hsmText';

type Result = { tone: 'success' | 'error'; message: string };

/** Tests the token of a profile, and with the checkbox also generates a key, signs with it and destroys it. */
export function HsmTest({ profile }: Readonly<{ profile: HsmProfile }>) {
  const [selfTest, setSelfTest] = useState(false);
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<Result>();

  async function run() {
    setBusy(true);
    setResult(undefined);
    const tested = await attempt(() => api.POST('/hsm/{name}/test', { params: { path: { name: profile.name } }, body: { selfTest } }));
    setBusy(false);
    if (!tested) return setResult({ tone: 'error', message: unreachable });
    if (tested.data) return setResult({ tone: tested.data.ok ? 'success' : 'error', message: testResultText(tested.data) });
    setResult({ tone: 'error', message: tested.error?.message ?? 'The appliance could not process the request.' });
  }

  return (
    <div className="mt-2">
      <ChoiceField type="checkbox" label="Also generate a key, sign and destroy it" checked={selfTest}
        description="Writes a throwaway key pair to the token with the stored PIN."
        onChange={(event) => setSelfTest(event.target.checked)} />
      <Button variant="secondary" busy={busy} aria-label={`Test ${profile.name}`} onClick={() => void run()}>Test</Button>
      {result && <div className="mt-2"><Alert tone={result.tone}>{result.message}</Alert></div>}
    </div>
  );
}
