import { useId, useState, type SubmitEvent } from 'react';
import { api } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { ChoiceField } from '../../components/ChoiceField';
import { Dialog } from '../../components/Dialog';
import { Field, INPUT } from '../../components/Field';
import { TextArea } from '../../components/TextArea';
import { attempt, unreachable } from '../../setup/failure';
import {
  endpointPlaceholders, formValues, protocolLabels, requestOf, type Destination, type FormValues, type Protocol,
} from './destinations';

const stored = 'Stored; leave empty to keep';

const auditHelp = "Audit only sends the appliance's audit records and ILM's audit records. ILM's audit records need ILM's audit " +
  'log output set to console; ILM does not print the audit records of its scheduled jobs. Keycloak events are not included.';

const protocolNotes: Record<Protocol, string> = {
  syslog: 'Connects directly, TLS always on, no proxy.',
  'otlp-grpc': "Uses the appliance's HTTP(S) proxy when one is set.",
  'otlp-http': "Uses the appliance's HTTP(S) proxy when one is set.",
};

/** The fields that show their own error; the others show it above the form. */
const inline = new Set(['name', 'protocol', 'endpoint', 'caCertificate', 'clientCertificateChain', 'clientKey', 'auth', 'token', 'username', 'password']);

type Props = Readonly<{ editing?: Destination; onSaved: () => void; onClose: () => void }>;

/** Adds a log destination or, when `editing`, changes one, then sends it a test record; secrets are never shown. */
export function DestinationForm({ editing, onSaved, onClose }: Props) {
  const [values, setValues] = useState<FormValues>(() => formValues(editing));
  const [errors, setErrors] = useState<Record<string, string>>({});
  const [error, setError] = useState<string>();
  const [busy, setBusy] = useState(false);
  // Once saved, the destination exists under its name, and a second try changes it rather than adding another.
  const [saved, setSaved] = useState(Boolean(editing));
  const protocolId = useId();
  const otlp = values.protocol !== 'syslog';
  const credentialsSet = Boolean(editing?.credentialsSet);

  const set = <K extends keyof FormValues>(key: K, value: FormValues[K]) => {
    setErrors({});
    setValues((current) => ({ ...current, [key]: value }));
  };
  const text = (key: 'name' | 'endpoint' | 'token' | 'username' | 'password', label: string, extra: Partial<Parameters<typeof Field>[0]> = {}) => (
    <Field label={label} name={key} value={values[key]} onChange={(event) => set(key, event.target.value)} autoComplete="off"
      spellCheck={false} error={errors[key]} {...extra} />
  );
  const secret = (key: 'token' | 'password', label: string) =>
    text(key, label, { type: 'password', autoComplete: 'new-password', placeholder: credentialsSet ? stored : undefined });

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    setBusy(true);
    setError(undefined);
    setErrors({});
    const path = { params: { path: { name: values.name.trim() } } };
    const put = await attempt(() => api.PUT('/logging/destinations/{name}', { ...path, body: requestOf(values) }));
    if (!put?.response.ok) {
      setBusy(false);
      if (!put) return setError(unreachable);
      const message = put.error?.message ?? 'The appliance could not process the request.';
      if (put.error?.field && inline.has(put.error.field)) return setErrors({ [put.error.field]: message });
      return setError(message);
    }
    setSaved(true);
    onSaved();
    const test = await attempt(() => api.POST('/logging/destinations/{name}/test', path));
    setBusy(false);
    if (!test) return setError(unreachable);
    if (!test.response.ok) return setError(`The destination is saved, but the test was not sent: ${test.error?.message ?? 'the appliance refused it.'}`);
    onClose();
  }

  function cancel() {
    if (!busy) onClose();
  }

  const storedCertificate = editing?.clientCertificate && !values.removeClientCertificate;
  return (
    <Dialog title={editing ? `Edit ${editing.name}` : 'Add a log destination'} wide onCancel={cancel}>
      <form onSubmit={(event) => void submit(event)} noValidate>
        {error && <Alert tone="error">{error}</Alert>}
        {text('name', 'Name', { readOnly: saved || busy, hint: 'Lowercase letters, digits and hyphens, such as siem.' })}

        <div className="mb-[18px]">
          <label htmlFor={protocolId} className="mb-1.5 block text-sm font-medium">Protocol</label>
          <select id={protocolId} name="protocol" className={INPUT} value={values.protocol}
            onChange={(event) => set('protocol', event.target.value as Protocol)}>
            {(Object.keys(protocolLabels) as Protocol[]).map((p) => <option key={p} value={p}>{protocolLabels[p]}</option>)}
          </select>
          <p className="mt-1 text-[13px] text-content-subtle">{protocolNotes[values.protocol]}</p>
          {errors.protocol && <p className="mt-1.5 text-[13px] text-danger" role="alert">{errors.protocol}</p>}
        </div>
        {text('endpoint', 'Endpoint', { placeholder: endpointPlaceholders[values.protocol] })}

        <fieldset className="mb-[18px]">
          <legend className="mb-1.5 text-sm font-medium">What to send</legend>
          <ChoiceField type="radio" name="content" label="Everything" checked={values.content === 'everything'}
            onChange={() => set('content', 'everything')} />
          <ChoiceField type="radio" name="content" label="Audit only" checked={values.content === 'audit'}
            onChange={() => set('content', 'audit')} />
          <p className="text-[13px] text-content-subtle">{auditHelp}</p>
        </fieldset>

        <fieldset className="mb-[18px]">
          <legend className="mb-1.5 text-sm font-medium">Server CA</legend>
          <ChoiceField type="radio" name="ca" label="The appliance's trusted CAs" checked={values.ca === 'appliance'}
            onChange={() => set('ca', 'appliance')} />
          <ChoiceField type="radio" name="ca" label="A CA for this destination" checked={values.ca === 'custom'}
            onChange={() => set('ca', 'custom')} />
        </fieldset>
        {values.ca === 'custom' && (
          <TextArea label="CA certificate" name="caCertificate" value={values.caCertificate} error={errors.caCertificate}
            onChange={(v) => set('caCertificate', v)}
            hint={editing?.ca === 'custom' ? 'A CA is stored; leave empty to keep it.' : 'The PEM CA certificates that issued the server certificate.'} />
        )}

        <fieldset className="mb-[18px]">
          <legend className="mb-1.5 text-sm font-medium">Client certificate (optional)</legend>
          {storedCertificate && (
            <div className="mb-2 flex items-center justify-between gap-2 text-sm">
              <span>A client certificate is stored</span>
              <Button variant="secondary" onClick={() => set('removeClientCertificate', true)}>Remove</Button>
            </div>
          )}
          {values.removeClientCertificate ? (
            <div className="flex items-center justify-between gap-2 text-sm">
              <span>The client certificate is removed on saving.</span>
              <Button variant="secondary" onClick={() => set('removeClientCertificate', false)}>Keep it</Button>
            </div>
          ) : (
            <>
              <TextArea label="Certificate chain" name="clientCertificateChain" value={values.clientCertificateChain}
                error={errors.clientCertificateChain} onChange={(v) => set('clientCertificateChain', v)}
                hint={storedCertificate ? 'Leave empty to keep the stored certificate.' : 'PEM, the client certificate first.'} />
              <TextArea label="Private key" name="clientKey" value={values.clientKey} error={errors.clientKey}
                onChange={(v) => set('clientKey', v)} hint={storedCertificate ? 'Leave empty to keep the stored key.' : 'PEM, without a passphrase.'} />
            </>
          )}
        </fieldset>

        {otlp && (
          <fieldset className="mb-[18px]">
            <legend className="mb-1.5 text-sm font-medium">Credentials</legend>
            <ChoiceField type="radio" name="auth" label="None" checked={values.auth === 'none'} onChange={() => set('auth', 'none')} />
            <ChoiceField type="radio" name="auth" label="Bearer token" checked={values.auth === 'bearer'} onChange={() => set('auth', 'bearer')} />
            <ChoiceField type="radio" name="auth" label="User name and password" checked={values.auth === 'basic'}
              onChange={() => set('auth', 'basic')} />
            {errors.auth && <p className="text-[13px] text-danger" role="alert">{errors.auth}</p>}
          </fieldset>
        )}
        {otlp && values.auth === 'bearer' && secret('token', 'Token')}
        {otlp && values.auth === 'basic' && (
          <>
            {text('username', 'User name', { placeholder: credentialsSet ? stored : undefined })}
            {secret('password', 'Password')}
          </>
        )}

        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
          <Button variant="secondary" onClick={cancel} disabled={busy}>Cancel</Button>
          <Button type="submit" busy={busy} disabled={!values.name.trim()}>Save and test</Button>
        </div>
      </form>
    </Dialog>
  );
}
