import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { AuditExport } from './AuditExport';

// Berlin is UTC+2 until the clocks go back on 25 October 2026 and UTC+1 after; 23:30 UTC is already the 21st there.
beforeEach(() => {
  vi.stubEnv('TZ', 'Europe/Berlin');
  vi.useFakeTimers({ toFake: ['Date'], now: new Date('2026-11-20T23:30:00Z') });
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllEnvs();
});

async function openDialog() {
  const user = userEvent.setup();
  render(<AuditExport />);
  await user.click(screen.getByRole('button', { name: 'Export' }));
  return { user, dialog: await screen.findByRole('dialog', { name: 'Export audit log' }) };
}

function query(link: HTMLElement) {
  const url = new URL(link.getAttribute('href') ?? '', window.location.origin);
  return { path: url.pathname, ...Object.fromEntries(url.searchParams) };
}

describe('AuditExport', () => {
  it('offers the last 30 local days as JSON lines and downloads from local midnights with their offsets', async () => {
    const { dialog } = await openDialog();
    expect(within(dialog).getByText('Exports the audit entries of the chosen dates, including the end date.')).toBeInTheDocument();
    expect(within(dialog).getByLabelText('From')).toHaveValue('2026-10-22');
    expect(within(dialog).getByLabelText('To')).toHaveValue('2026-11-21');
    expect(within(dialog).getByRole('radio', { name: 'JSON lines' })).toBeChecked();
    expect(within(dialog).getByRole('radio', { name: 'CSV' })).not.toBeChecked();

    const link = within(dialog).getByRole('link', { name: 'Download' });
    expect(link).toHaveAttribute('download');
    expect(query(link)).toEqual({
      path: '/appliance/api/v1/audit/export', from: '2026-10-22T00:00:00+02:00', to: '2026-11-22T00:00:00+01:00', format: 'jsonl',
    });
  });

  it('downloads the chosen dates and format, the end date of a month included', async () => {
    const { user, dialog } = await openDialog();
    const from = within(dialog).getByLabelText('From');
    const to = within(dialog).getByLabelText('To');
    await user.clear(from);
    await user.type(from, '2026-11-01');
    await user.clear(to);
    await user.type(to, '2026-11-30');
    await user.click(within(dialog).getByRole('radio', { name: 'CSV' }));
    expect(query(within(dialog).getByRole('link', { name: 'Download' }))).toMatchObject({
      from: '2026-11-01T00:00:00+01:00', to: '2026-12-01T00:00:00+01:00', format: 'csv',
    });
  });

  it('starts a day where a zone that moves its clocks at midnight starts it', async () => {
    // Santiago skips from 00:00 to 01:00 on 6 September 2026, so that day starts at 01:00-03:00.
    vi.stubEnv('TZ', 'America/Santiago');
    const { user, dialog } = await openDialog();
    const from = within(dialog).getByLabelText('From');
    const to = within(dialog).getByLabelText('To');
    await user.clear(from);
    await user.type(from, '2026-09-01');
    await user.clear(to);
    await user.type(to, '2026-09-05');
    expect(query(within(dialog).getByRole('link', { name: 'Download' }))).toMatchObject({
      from: '2026-09-01T00:00:00-04:00', to: '2026-09-06T01:00:00-03:00',
    });
  });

  it('cannot download a start after the end', async () => {
    const { user, dialog } = await openDialog();
    const to = within(dialog).getByLabelText('To');
    await user.clear(to);
    await user.type(to, '2026-10-01');
    expect(within(dialog).queryByRole('link', { name: 'Download' })).not.toBeInTheDocument();
    expect(within(dialog).getByRole('button', { name: 'Download' })).toBeDisabled();
    expect(within(dialog).getByRole('alert')).toHaveTextContent('Choose a start date that is not after the end date.');
  });

  it('closes on Cancel and after the download starts', async () => {
    const { user, dialog } = await openDialog();
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: 'Export' }));
    const link = await screen.findByRole('link', { name: 'Download' });
    link.addEventListener('click', (event) => event.preventDefault());
    await user.click(link);
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });
});
