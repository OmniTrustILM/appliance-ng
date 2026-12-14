import { fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { requestTimeoutMs, slowRequestTimeoutMs } from '../../api/client';
import { hang, stubApi } from '../../setup/test-utils';
import { BackupsPage, runningRefreshMs, startedReads } from './BackupsPage';

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const BACKUPS = 'GET /appliance/api/v1/backups';
const noSecrets = { accessKey: false, secretKey: false, ca: false, password: false, privateKey: false };
const fingerprint = 'SHA256:abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG';

const s3Target = {
  name: 'offsite', type: 's3', schedule: '0 2 * * *', timeZone: 'Europe/Prague', retention: 14,
  s3: { endpoint: 'https://s3.example.test', bucket: 'ilm', prefix: 'appliance' },
  secretsSet: { ...noSecrets, accessKey: true, secretKey: true },
  health: { name: 'offsite', warning: false, lastSuccess: '2026-11-20T02:01:00Z' },
};
const sftpTarget = {
  name: 'sftp', type: 'sftp', schedule: '30 1 * * *', timeZone: 'UTC', retention: 7,
  sftp: { host: 'sftp.example.test', port: 22, path: '/backups', user: 'ilm', hostKey: fingerprint },
  secretsSet: { ...noSecrets, password: true },
  health: { name: 'sftp', warning: true, lastError: 'authFailed', lastSuccess: '2026-11-10T01:31:00Z' },
};
const nfsTarget = {
  name: 'nas', type: 'nfs', schedule: '0 2 * * *', timeZone: 'UTC', retention: 14,
  nfs: { server: 'nas.example.test', export: '/exports', path: 'ilm', version: '4.1' },
  secretsSet: noSecrets, health: { name: 'nas', warning: false },
};

function backups(over: object = {}) {
  return {
    running: false,
    local: [
      { name: 'appliance-20261120T020000Z-1.0.0.ilmbackup', time: '2026-11-20T02:00:00Z', sizeBytes: 3 * 1024 * 1024, database: 'included' },
      { name: 'appliance-20261119T020000Z-1.0.0.ilmbackup', time: '2026-11-19T02:00:00Z', sizeBytes: 1024, database: 'notIncluded' },
    ],
    targets: [s3Target, sftpTarget, nfsTarget],
    ...over,
  };
}

describe('BackupsPage', () => {
  it('records a restore test done on another appliance', async () => {
    let tested = false;
    const { sent } = stubApi({
      [BACKUPS]: () => [200, backups(tested ? { lastRestoreTest: '2026-12-10T00:00:00Z' } : {})],
      'POST /appliance/api/v1/backups/restore-test': () => {
        tested = true;
        return [204];
      },
    });
    render(<BackupsPage />);
    expect(await screen.findByText('Last restore test: never')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Record a restore test' }));
    const dialog = screen.getByRole('dialog', { name: 'Record a restore test' });
    expect(dialog).toHaveTextContent('I restored a backup of this appliance onto another appliance and it worked.');
    const date = within(dialog).getByLabelText('Date of the restore test');
    const today = new Date();
    const local = `${today.getFullYear()}-${String(today.getMonth() + 1).padStart(2, '0')}-${String(today.getDate()).padStart(2, '0')}`;
    expect(date).toHaveValue(local);
    fireEvent.change(date, { target: { value: '2026-12-10' } });
    await userEvent.click(within(dialog).getByRole('button', { name: 'Record the test' }));
    expect(await screen.findByText(`Last restore test: ${new Date('2026-12-10T00:00:00Z').toLocaleDateString()}`)).toBeInTheDocument();
    expect(sent['POST /appliance/api/v1/backups/restore-test']).toEqual([{ testedAt: new Date(2026, 11, 10).toISOString() }]);
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('keeps the dialog open and shows why a restore test was refused', async () => {
    stubApi({
      [BACKUPS]: [200, backups()],
      'POST /appliance/api/v1/backups/restore-test': [400, { code: 'invalid', message: 'The restore test cannot be in the future.', field: 'testedAt' }],
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Record a restore test' }));
    await userEvent.click(screen.getByRole('button', { name: 'Record the test' }));
    expect(await screen.findByText('The restore test cannot be in the future.')).toBeInTheDocument();
    expect(screen.getByRole('dialog')).toBeInTheDocument();
  });

  it('lists the local backups with their downloads and marks a backup without the database', async () => {
    stubApi({ [BACKUPS]: [200, backups()] });
    render(<BackupsPage />);
    const link = await screen.findByRole('link', { name: 'Download appliance-20261120T020000Z-1.0.0.ilmbackup' });
    expect(link).toHaveAttribute('href', '/appliance/api/v1/backups/appliance-20261120T020000Z-1.0.0.ilmbackup');
    expect(link).toHaveAttribute('download');
    expect(screen.getByText(/3\.0 MB/)).toBeInTheDocument();
    expect(screen.getAllByText('Database not included')).toHaveLength(1);
    expect(screen.getByText(/external database must be backed up by its owner/i)).toBeInTheDocument();
  });

  it('restores a local backup in place after a confirmation naming its time, with the kit and passphrase', async () => {
    const name = 'appliance-20261120T020000Z-1.0.0.ilmbackup';
    const { sent } = stubApi({
      [BACKUPS]: [200, backups()],
      'POST /appliance/api/v1/restore/inspect': [200, { inspection: 'check-1', backup: name, inPlace: true }],
      'POST /appliance/api/v1/restore/start': [202],
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: `Restore ${name}` }));
    const dialog = screen.getByRole('dialog', { name: 'Restore this backup?' });
    expect(dialog).toHaveTextContent(new Date('2026-11-20T02:00:00Z').toLocaleString());
    expect(dialog).toHaveTextContent(/everything changed since then is lost/i);
    expect(dialog).toHaveTextContent(/accounts created since then are removed; yours is kept/i);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Restore' }));
    const form = screen.getByRole('form', { name: `Restore ${name}` });
    await userEvent.upload(within(form).getByLabelText(/recovery kit/i), new File(['kit'], 'kit.tar.age'));
    await userEvent.type(within(form).getByLabelText('Passphrase'), 'the kit passphrase');
    await userEvent.click(within(form).getByRole('button', { name: 'Restore the backup' }));
    expect(await screen.findByRole('link', { name: 'Follow the restore' })).toHaveAttribute('href', '/appliance/restore');
    const [inspect] = sent['POST /appliance/api/v1/restore/inspect'] as Record<string, unknown>[];
    expect(inspect).toMatchObject({ source: 'local', name, passphrase: 'the kit passphrase' });
    expect(sent['POST /appliance/api/v1/restore/start']).toEqual([{ inspection: 'check-1', inPlace: true, confirm: true }]);
  });

  it('shows why a restore in place was refused and starts nothing', async () => {
    const name = 'appliance-20261119T020000Z-1.0.0.ilmbackup';
    const { sent } = stubApi({
      [BACKUPS]: [200, backups()],
      'POST /appliance/api/v1/restore/inspect': [409, { code: 'version_unavailable', message: 'The backup holds ILM 2.19.0.' }],
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: `Restore ${name}` }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Restore' }));
    const form = screen.getByRole('form', { name: `Restore ${name}` });
    await userEvent.upload(within(form).getByLabelText(/recovery kit/i), new File(['kit'], 'kit.tar.age'));
    await userEvent.type(within(form).getByLabelText('Passphrase'), 'the kit passphrase');
    await userEvent.click(within(form).getByRole('button', { name: 'Restore the backup' }));
    expect(await screen.findByText('The backup holds ILM 2.19.0.')).toBeInTheDocument();
    expect(sent['POST /appliance/api/v1/restore/start']).toBeUndefined();
    await userEvent.click(within(form).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('form', { name: `Restore ${name}` })).not.toBeInTheDocument();
  });

  it('keeps Cancel disabled while the backup is checked and starts nothing once the form is gone', async () => {
    const [name, other] = ['appliance-20261120T020000Z-1.0.0.ilmbackup', 'appliance-20261119T020000Z-1.0.0.ilmbackup'];
    let answer: (reply: readonly [number, unknown]) => void = () => undefined;
    const { sent } = stubApi({
      [BACKUPS]: [200, backups()],
      'POST /appliance/api/v1/restore/inspect': () => new Promise((resolve) => { answer = resolve; }),
      'POST /appliance/api/v1/restore/start': [202],
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: `Restore ${name}` }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Restore' }));
    const form = screen.getByRole('form', { name: `Restore ${name}` });
    await userEvent.upload(within(form).getByLabelText(/recovery kit/i), new File(['kit'], 'kit.tar.age'));
    await userEvent.type(within(form).getByLabelText('Passphrase'), 'the kit passphrase');
    await userEvent.click(within(form).getByRole('button', { name: 'Restore the backup' }));
    await vi.waitFor(() => expect(sent['POST /appliance/api/v1/restore/inspect']).toHaveLength(1));
    expect(within(form).getByRole('button', { name: 'Cancel' })).toBeDisabled();
    await userEvent.click(screen.getByRole('button', { name: `Restore ${other}` }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Restore' }));
    expect(screen.queryByRole('form', { name: `Restore ${name}` })).not.toBeInTheDocument();
    answer([200, { inspection: 'check-1', backup: name, inPlace: true }]);
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(sent['POST /appliance/api/v1/restore/start']).toBeUndefined();
  });

  it('reads the backups again until the running one has ended', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    let reads = 0;
    const { mock } = stubApi({ [BACKUPS]: () => [200, backups({ running: ++reads < 3, local: reads < 3 ? [] : backups().local })] });
    render(<BackupsPage />);
    expect(await screen.findByText('A backup is running')).toBeInTheDocument();
    for (const read of [2, 3]) {
      await vi.advanceTimersByTimeAsync(runningRefreshMs);
      await vi.waitFor(() => expect(reads).toBe(read));
    }
    expect(await screen.findByText(/3\.0 MB/)).toBeInTheDocument();
    expect(screen.queryByText('A backup is running')).not.toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(3 * runningRefreshMs);
    expect(reads).toBe(3);
    // Only the reads the page makes on its own are marked, so that they do not keep the session from going idle.
    expect(mock.mock.calls.map(([request]) => request.headers.get('X-Background-Refresh'))).toEqual([null, '1', '1']);
    vi.useRealTimers();
  });

  it('keeps reading after a failed read while a backup runs', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    let reads = 0;
    stubApi({
      [BACKUPS]: () => (++reads === 2 ? [503, { code: 'unavailable', message: 'Try again.' }] : [200, backups({ running: reads < 3 })]),
    });
    render(<BackupsPage />);
    expect(await screen.findByText('A backup is running')).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(runningRefreshMs);
    expect(await screen.findByRole('alert')).toHaveTextContent('Try again.');
    await vi.advanceTimersByTimeAsync(runningRefreshMs);
    await vi.waitFor(() => expect(reads).toBe(3));
    await vi.waitFor(() => expect(screen.queryByText('A backup is running')).not.toBeInTheDocument());
    await vi.advanceTimersByTimeAsync(3 * runningRefreshMs);
    expect(reads).toBe(3);
    vi.useRealTimers();
  });

  it('gives up a read that hangs while a backup runs and reads again', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    let reads = 0;
    stubApi({ [BACKUPS]: () => (++reads === 2 ? hang : [200, backups({ running: reads < 3 })]) });
    render(<BackupsPage />);
    expect(await screen.findByText('A backup is running')).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(runningRefreshMs);
    await vi.waitFor(() => expect(reads).toBe(2));
    await vi.advanceTimersByTimeAsync(requestTimeoutMs);
    expect(await screen.findByRole('alert')).toHaveTextContent(/cannot be reached/i);
    await vi.advanceTimersByTimeAsync(runningRefreshMs);
    await vi.waitFor(() => expect(reads).toBe(3));
    await vi.waitFor(() => expect(screen.queryByText('A backup is running')).not.toBeInTheDocument());
    vi.useRealTimers();
  });

  it('gives up a "Back up now" that hangs and enables the button again', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    stubApi({ [BACKUPS]: [200, backups()], 'POST /appliance/api/v1/backups': hang });
    render(<BackupsPage />);
    const button = await screen.findByRole('button', { name: 'Back up now' });
    await userEvent.click(button);
    expect(button).toBeDisabled();
    await vi.advanceTimersByTimeAsync(requestTimeoutMs);
    expect(await screen.findByRole('alert')).toHaveTextContent(/cannot be reached/i);
    expect(button).toBeEnabled();
    vi.useRealTimers();
  });

  it('gives up a target test that hangs only after the longer limit of a test', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    stubApi({ [BACKUPS]: [200, backups()], 'POST /appliance/api/v1/backups/targets/offsite/test': hang });
    render(<BackupsPage />);
    const test = await screen.findByRole('button', { name: 'Test offsite' });
    await userEvent.click(test);
    await vi.advanceTimersByTimeAsync(requestTimeoutMs);
    expect(test).toBeDisabled();
    await vi.advanceTimersByTimeAsync(slowRequestTimeoutMs - requestTimeoutMs);
    expect(await screen.findByText(/cannot be reached/i)).toBeInTheDocument();
    expect(test).toBeEnabled();
    vi.useRealTimers();
  });

  it('keeps reading after "Back up now" until the accepted backup shows as running and ends', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    let reads = 0;
    let started = 0;
    stubApi({
      [BACKUPS]: () => {
        reads++;
        // The backup shows as running only on the second read after it was accepted, and ends on the third.
        const since = started ? reads - started : 0;
        return [200, backups({ running: since === 2, local: since >= 3 ? backups().local : [] })];
      },
      'POST /appliance/api/v1/backups': () => {
        started = reads;
        return [202];
      },
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Back up now' }));
    await vi.waitFor(() => expect(reads).toBe(started + 1));
    await vi.advanceTimersByTimeAsync(runningRefreshMs);
    expect(await screen.findByText('A backup is running')).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(runningRefreshMs);
    expect(await screen.findByText(/3\.0 MB/)).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(3 * runningRefreshMs);
    expect(reads).toBe(started + 3);
    vi.useRealTimers();
  });

  it('stops looking for an accepted backup that never shows as running', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    let reads = 0;
    stubApi({ [BACKUPS]: () => [200, backups({ local: [], running: !++reads })], 'POST /appliance/api/v1/backups': [202] });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Back up now' }));
    await vi.waitFor(() => expect(reads).toBe(2));
    // The page schedules each read once the previous one settled, so the clock moves in steps until the read is made
    // rather than by one refresh period that a late settle can outlast.
    for (let read = 3; read < 3 + startedReads; read++) {
      await vi.waitFor(
        async () => {
          if (reads < read) await vi.advanceTimersByTimeAsync(runningRefreshMs / 10);
          expect(reads).toBe(read);
        },
        { timeout: 5000 },
      );
    }
    await vi.advanceTimersByTimeAsync(3 * runningRefreshMs);
    expect(reads).toBe(2 + startedReads);
    vi.useRealTimers();
  });

  it('says when there are no backups or targets and reports a list that cannot be read', async () => {
    stubApi({ [BACKUPS]: [200, backups({ local: [], targets: [] })] });
    const first = render(<BackupsPage />);
    expect(await screen.findByText('No backup was taken yet.')).toBeInTheDocument();
    expect(screen.getByText('No target receives copies yet.')).toBeInTheDocument();
    first.unmount();
    stubApi({ [BACKUPS]: [409, { code: 'not_set_up', message: 'Setup is not done.' }] });
    render(<BackupsPage />);
    expect(await screen.findByRole('alert')).toHaveTextContent('Setup is not done.');
  });

  it('backs up now and shows the backup running', async () => {
    let state = backups();
    stubApi({
      [BACKUPS]: () => [200, state],
      'POST /appliance/api/v1/backups': () => {
        state = backups({ running: true });
        return [202];
      },
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Back up now' }));
    expect(await screen.findByText(/the backup started/i)).toBeInTheDocument();
    expect(await screen.findByText('A backup is running')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Back up now' })).toBeDisabled();
  });

  it('shows why a backup could not start', async () => {
    stubApi({
      [BACKUPS]: [200, backups()],
      'POST /appliance/api/v1/backups': [409, { code: 'no_recovery_kit', message: 'Issue the recovery kit first.' }],
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Back up now' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Issue the recovery kit first.');
  });

  it('shows the targets with their health, last success and last error as text', async () => {
    stubApi({ [BACKUPS]: [200, backups({ healthy: { type: 'BackupHealthy', status: 'False', reason: 'TargetFailed', message: 'sftp: authFailed' } })] });
    render(<BackupsPage />);
    expect(await screen.findByText(/backups are not healthy: sftp: authFailed/i)).toBeInTheDocument();
    const items = screen.getAllByRole('listitem');
    const offsite = items.find((item) => item.textContent?.includes('offsite'))!;
    expect(within(offsite).getByText('Healthy')).toBeInTheDocument();
    expect(within(offsite).getByText('https://s3.example.test · ilm/appliance')).toBeInTheDocument();
    const sftp = items.find((item) => item.textContent?.includes('ilm@sftp.example.test:/backups'))!;
    expect(within(sftp).getByText('Last copy failed')).toBeInTheDocument();
    expect(within(sftp).getByText('Last error: The target refused the credentials.')).toBeInTheDocument();
    expect(within(sftp).getByText(/more than twice the schedule's interval/)).toBeInTheDocument();
    const nas = items.find((item) => item.textContent?.includes('nas.example.test:/exports/ilm'))!;
    expect(within(nas).getByText('No copy yet')).toBeInTheDocument();
    expect(within(nas).getByText('Last success: never')).toBeInTheDocument();
  });

  it('shows an overdue target without an error', async () => {
    stubApi({ [BACKUPS]: [200, backups({ targets: [{ ...s3Target, health: { name: 'offsite', warning: true } }] })] });
    render(<BackupsPage />);
    expect(await screen.findByText('Overdue')).toBeInTheDocument();
  });

  it('tests a target and shows the result', async () => {
    let answer: readonly [number, unknown?] = [200, { ok: true }];
    stubApi({ [BACKUPS]: [200, backups()], 'POST /appliance/api/v1/backups/targets/offsite/test': () => answer });
    render(<BackupsPage />);
    const test = await screen.findByRole('button', { name: 'Test offsite' });
    await userEvent.click(test);
    expect(await screen.findByText(/the test succeeded/i)).toBeInTheDocument();
    answer = [200, { ok: false, reason: 'unreachable' }];
    await userEvent.click(test);
    expect(await screen.findByText(/the test failed\. the target cannot be reached/i)).toBeInTheDocument();
    answer = [404, { code: 'not_found', message: 'No such target.' }];
    await userEvent.click(test);
    expect(await screen.findByText(/the test failed\.$/i)).toBeInTheDocument();
  });

  it('drops a test result once its target is saved with other settings', async () => {
    stubApi({
      [BACKUPS]: [200, backups()],
      'POST /appliance/api/v1/backups/targets/offsite/test': [200, { ok: true }],
      'PUT /appliance/api/v1/backups/targets/offsite': [202],
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Test offsite' }));
    expect(await screen.findByText(/the test succeeded/i)).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Edit offsite' }));
    await userEvent.clear(screen.getByLabelText('Bucket'));
    await userEvent.type(screen.getByLabelText('Bucket'), 'other');
    await userEvent.click(screen.getByRole('button', { name: 'Save the target' }));
    expect(await screen.findByRole('heading', { name: 'Add a target' })).toBeInTheDocument();
    expect(screen.queryByText(/the test succeeded/i)).not.toBeInTheDocument();
  });

  it('fills the form with a target named like a new one when it is edited', async () => {
    stubApi({ [BACKUPS]: [200, backups({ targets: [{ ...s3Target, name: 'new-0', health: { ...s3Target.health, name: 'new-0' } }] })] });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit new-0' }));
    expect(screen.getByLabelText('Name')).toHaveValue('new-0');
    expect(screen.getByLabelText('Bucket')).toHaveValue('ilm');
  });

  it('reports a test the appliance did not answer', async () => {
    stubApi({ [BACKUPS]: [200, backups()] });
    render(<BackupsPage />);
    const test = await screen.findByRole('button', { name: 'Test offsite' });
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('offline')));
    await userEvent.click(test);
    expect(await screen.findByText(/cannot be reached/i)).toBeInTheDocument();
  });

  it('removes a target after confirmation', async () => {
    let items = [s3Target];
    stubApi({
      [BACKUPS]: () => [200, backups({ targets: items })],
      'DELETE /appliance/api/v1/backups/targets/offsite': () => {
        items = [];
        return [202];
      },
    });
    render(<BackupsPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit offsite' }));
    await userEvent.click(screen.getByRole('button', { name: 'Remove offsite' }));
    expect(screen.getByText(/copies already on it stay there/i)).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Remove' }));
    expect(await screen.findByText('No target receives copies yet.')).toBeInTheDocument();
    expect(screen.getByRole('heading', { name: 'Add a target' })).toBeInTheDocument();
  });
});
