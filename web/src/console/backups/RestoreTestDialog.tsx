import { useState, type SubmitEvent } from 'react';
import { api, timeoutSignal } from '../../api/client';
import { Alert } from '../../components/Alert';
import { Button } from '../../components/Button';
import { Dialog } from '../../components/Dialog';
import { Field } from '../../components/Field';
import { attempt, unreachable } from '../../setup/failure';

/** A date in the browser's time zone as the value of a date input. */
function dateValue(date: Date) {
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

/** Records a restore test done on another appliance, dated by day and defaulting to today. */
export function RestoreTestDialog({ onRecorded, onCancel }: Readonly<{ onRecorded: () => void; onCancel: () => void }>) {
  const today = dateValue(new Date());
  const [day, setDay] = useState(today);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  async function submit(event: SubmitEvent) {
    event.preventDefault();
    const [year, month, date] = day.split('-').map(Number);
    setBusy(true);
    setError(undefined);
    const testedAt = new Date(year, month - 1, date).toISOString();
    const result = await attempt(() => api.POST('/backups/restore-test', { body: { testedAt }, signal: timeoutSignal() }));
    setBusy(false);
    if (!result) return setError(unreachable);
    if (!result.response.ok) return setError(result.error?.message ?? 'The restore test could not be recorded.');
    onRecorded();
  }

  // A request under way decides how the dialog closes.
  function cancel() {
    if (!busy) onCancel();
  }

  return (
    <Dialog title="Record a restore test" onCancel={cancel}>
      <form onSubmit={(event) => void submit(event)}>
        <p className="mb-4 text-content-muted">I restored a backup of this appliance onto another appliance and it worked.</p>
        {error && <Alert tone="error">{error}</Alert>}
        <Field label="Date of the restore test" name="testedAt" type="date" value={day} max={today} required onChange={(event) => setDay(event.target.value)} />
        <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
          <Button type="button" variant="secondary" disabled={busy} onClick={cancel}>Cancel</Button>
          <Button type="submit" busy={busy}>Record the test</Button>
        </div>
      </form>
    </Dialog>
  );
}
