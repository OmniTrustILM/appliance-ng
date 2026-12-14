import { useState } from 'react';
import { Alert } from '../../components/Alert';
import { Button, buttonClass } from '../../components/Button';
import { ChoiceField } from '../../components/ChoiceField';
import { Dialog } from '../../components/Dialog';
import { Field } from '../../components/Field';
import { apiBase } from '../../base';

const DEFAULT_DAYS = 30;

type Format = 'jsonl' | 'csv';

const pad = (n: number, width = 2) => String(n).padStart(width, '0');

/** The local date, as YYYY-MM-DD, that many days from today. */
function dayFromToday(days: number): string {
  const now = new Date();
  const d = new Date(now.getFullYear(), now.getMonth(), now.getDate() + days);
  return `${pad(d.getFullYear(), 4)}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

/**
 * The start of the local day `date` plus `days`, with its offset from UTC, as the audit page's local times show it. In a
 * zone that moves its clocks at midnight the day starts later, at the first local time it has.
 */
function localMidnight(date: string, days = 0): string {
  const [y, m, d] = date.split('-').map(Number);
  const start = new Date(y, m - 1, d + days);
  const offset = -start.getTimezoneOffset();
  const sign = offset < 0 ? '-' : '+';
  const abs = Math.abs(offset);
  const day = `${pad(start.getFullYear(), 4)}-${pad(start.getMonth() + 1)}-${pad(start.getDate())}`;
  return `${day}T${pad(start.getHours())}:${pad(start.getMinutes())}:00${sign}${pad(Math.floor(abs / 60))}:${pad(abs % 60)}`;
}

/** The export's path: the chosen local days, up to the start of the day after the end date, which the API excludes. */
function exportPath(from: string, to: string, format: Format): string {
  const params = new URLSearchParams({ from: localMidnight(from), to: localMidnight(to, 1), format });
  return `${apiBase}/audit/export?${params.toString()}`;
}

function ExportDialog({ onClose }: Readonly<{ onClose: () => void }>) {
  const [from, setFrom] = useState(() => dayFromToday(-DEFAULT_DAYS));
  const [to, setTo] = useState(() => dayFromToday(0));
  const [format, setFormat] = useState<Format>('jsonl');
  const valid = from !== '' && to !== '' && from <= to;

  return (
    <Dialog title="Export audit log" onCancel={onClose}>
      <p className="mb-4 text-content-muted">Exports the audit entries of the chosen dates, including the end date.</p>
      <Field label="From" name="from" type="date" value={from} max={to || undefined} onChange={(e) => setFrom(e.target.value)} />
      <Field label="To" name="to" type="date" value={to} min={from || undefined} onChange={(e) => setTo(e.target.value)} />
      <fieldset className="mb-[18px]">
        <legend className="mb-2 text-sm font-medium">Format</legend>
        <ChoiceField type="radio" name="format" label="JSON lines" checked={format === 'jsonl'} onChange={() => setFormat('jsonl')} />
        <ChoiceField type="radio" name="format" label="CSV" checked={format === 'csv'} onChange={() => setFormat('csv')} />
      </fieldset>
      {!valid && <Alert tone="error">Choose a start date that is not after the end date.</Alert>}
      <div className="flex flex-col-reverse gap-2 sm:flex-row sm:justify-end">
        <Button variant="secondary" onClick={onClose}>Cancel</Button>
        {valid
          ? <a className={buttonClass('primary')} href={exportPath(from, to, format)} download onClick={onClose}>Download</a>
          : <Button disabled>Download</Button>}
      </div>
    </Dialog>
  );
}

/** "Export", which asks for the dates and the format of the audit log to download. */
export function AuditExport() {
  const [open, setOpen] = useState(false);
  return (
    <>
      <Button variant="secondary" onClick={() => setOpen(true)}>Export</Button>
      {open && <ExportDialog onClose={() => setOpen(false)} />}
    </>
  );
}
