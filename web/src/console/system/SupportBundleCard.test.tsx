import { act, cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { requestTimeoutMs } from '../../api/client';
import { hang, stubApi } from '../../setup/test-utils';
import { SupportBundleCard } from './SupportBundleCard';

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

/** Records the downloads the card starts instead of following them. */
function catchDownloads() {
  const downloads: string[] = [];
  vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
    downloads.push(this.getAttribute('href') ?? '');
  });
  return downloads;
}

const gone = 'The bundle is no longer available (another one replaced it, it expired or the active manager changed).';

const GET = 'GET /appliance/api/v1/support/bundle';
const POST = 'POST /appliance/api/v1/support/bundle';
const DELETE = 'DELETE /appliance/api/v1/support/bundle';

const none = (encryptAvailable = true) => [200, { state: 'none', progress: 0, encryptAvailable }] as const;
const running = (step: string, progress: number) => [200, { state: 'running', step, progress, encryptAvailable: true }] as const;
const ready = [
  200,
  { state: 'ready', progress: 100, encryptAvailable: true, created: '2026-12-14T15:04:05Z', sizeBytes: 5 * 1024 * 1024, fileName: 'appliance-support-a-20261214T150405Z.tar.gz' },
] as const;

describe('SupportBundleCard', () => {
  it('offers the defaults: 24 hours, ILM logs ticked, encryption unticked', async () => {
    stubApi({ [GET]: none() });
    render(<SupportBundleCard />);
    expect(await screen.findByRole('button', { name: 'Create bundle' })).toBeInTheDocument();
    expect(screen.getByRole('combobox', { name: 'Logs of the last' })).toHaveValue('24h');
    expect(screen.getByRole('option', { name: 'Everything still kept' })).toBeInTheDocument();
    expect(screen.getByRole('checkbox', { name: /Include ILM application logs/ })).toBeChecked();
    expect(screen.getByText(/PostgreSQL, RabbitMQ and Keycloak/)).toBeInTheDocument();
    expect(screen.getByRole('checkbox', { name: /Encrypt for OmniTrust support/ })).not.toBeChecked();
  });

  it('hides the encryption option when it is not available', async () => {
    stubApi({ [GET]: none(false) });
    render(<SupportBundleCard />);
    await screen.findByRole('button', { name: 'Create bundle' });
    expect(screen.queryByRole('checkbox', { name: /Encrypt/ })).not.toBeInTheDocument();
  });

  it('says that passwords are replaced with the literal <redacted>', async () => {
    stubApi({ [GET]: none() });
    render(<SupportBundleCard />);
    expect(await screen.findByText(/replaced with <redacted>/)).toBeInTheDocument();
  });

  it('posts the chosen options and shows the progress it then reads', async () => {
    let started = false;
    const { sent } = stubApi({ [GET]: () => (started ? running('logs', 50) : none()), [POST]: () => { started = true; return [202]; } });
    render(<SupportBundleCard />);
    await userEvent.selectOptions(await screen.findByRole('combobox'), '6h');
    await userEvent.click(screen.getByRole('checkbox', { name: /Include ILM application logs/ }));
    await userEvent.click(screen.getByRole('checkbox', { name: /Encrypt for OmniTrust support/ }));
    await userEvent.click(screen.getByRole('button', { name: 'Create bundle' }));
    expect(sent[POST]).toEqual([{ window: '6h', includeIlmLogs: false, encrypt: true }]);
    expect(await screen.findByText('Collecting: Container logs')).toBeInTheDocument();
    expect(screen.getByRole('progressbar')).toHaveValue(50);
  });

  it('polls every 2 seconds while the bundle is collected and offers it when ready', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    stubApi({ [GET]: () => (++reads === 1 ? running('appliance', 10) : ready) });
    render(<SupportBundleCard />);
    expect(await screen.findByText('Collecting: Appliance state')).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(await screen.findByRole('button', { name: 'Download' })).toBeInTheDocument();
    expect(screen.getByText(/5\.0 MB, created .*Deleted automatically after 24 hours\./)).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(6000));
    expect(reads).toBe(2);
  });

  it.each([
    ['appliance', 'Appliance state'],
    ['audit', 'Audit log'],
    ['kubernetes', 'Kubernetes objects'],
    ['logs', 'Container logs'],
    ['talos', 'Talos nodes'],
  ])('labels the step %s', async (step, label) => {
    stubApi({ [GET]: running(step, 20) });
    render(<SupportBundleCard />);
    expect(await screen.findByText(`Collecting: ${label}`)).toBeInTheDocument();
  });

  it('deletes the bundle and offers a new one', async () => {
    let deleted = false;
    const { sent } = stubApi({ [GET]: () => (deleted ? none() : ready), [DELETE]: () => { deleted = true; return [204]; } });
    render(<SupportBundleCard />);
    await userEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    expect(sent[DELETE]).toHaveLength(1);
    expect(await screen.findByRole('button', { name: 'Create bundle' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Download' })).not.toBeInTheDocument();
  });

  it('reads the state again before a download and starts it while the bundle is there', async () => {
    const downloads = catchDownloads();
    const { sent } = stubApi({ [GET]: ready });
    render(<SupportBundleCard />);
    await userEvent.click(await screen.findByRole('button', { name: 'Download' }));
    expect(sent[GET]).toHaveLength(2);
    expect(downloads).toEqual(['/appliance/api/v1/support/bundle/file']);
    expect(screen.queryByText(gone)).not.toBeInTheDocument();
  });

  it.each([
    ['the state is none', () => none()],
    ['the state cannot be found', () => [404, { code: 'not_found', message: 'Not found.' }] as const],
  ])('says the bundle is no longer available and offers a new one when %s', async (_, after) => {
    const downloads = catchDownloads();
    let reads = 0;
    stubApi({ [GET]: () => (++reads === 1 ? ready : after()) });
    render(<SupportBundleCard />);
    await userEvent.click(await screen.findByRole('button', { name: 'Download' }));
    expect(await screen.findByText(gone)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Create bundle' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Download' })).not.toBeInTheDocument();
    expect(downloads).toEqual([]);
  });

  it('says the bundle is no longer available when another one replaced it', async () => {
    const downloads = catchDownloads();
    let reads = 0;
    const replaced = [200, { ...ready[1], created: '2026-12-14T16:00:00Z', fileName: 'appliance-support-a-20261214T160000Z.tar.gz' }] as const;
    stubApi({ [GET]: () => (++reads === 1 ? ready : replaced) });
    render(<SupportBundleCard />);
    await userEvent.click(await screen.findByRole('button', { name: 'Download' }));
    expect(await screen.findByText(gone)).toBeInTheDocument();
    expect(downloads).toEqual([]);
    expect(await screen.findByRole('button', { name: 'Download' })).toBeInTheDocument();
  });

  it('keeps polling when the first read after a new bundle fails', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let started = false;
    let failed = false;
    stubApi({
      [GET]: () => {
        if (!started) return none();
        if (!failed) {
          failed = true;
          return [503, { code: 'unavailable', message: 'Try again.' }];
        }
        return running('logs', 50);
      },
      [POST]: () => { started = true; return [202]; },
    });
    render(<SupportBundleCard />);
    await userEvent.click(await screen.findByRole('button', { name: 'Create bundle' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Try again.');
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(await screen.findByText('Collecting: Container logs')).toBeInTheDocument();
  });

  it('shows why a collection failed and offers to create a bundle again', async () => {
    stubApi({ [GET]: [200, { state: 'failed', step: 'logs', progress: 50, encryptAvailable: true, error: 'The data volume is full.' }] });
    render(<SupportBundleCard />);
    expect(await screen.findByRole('alert')).toHaveTextContent('The data volume is full.');
    expect(screen.getByRole('button', { name: 'Create bundle' })).toBeInTheDocument();
  });

  it('shows the refusal of a new collection', async () => {
    stubApi({ [GET]: none(), [POST]: [409, { code: 'conflict', message: 'A bundle is being collected.' }] });
    render(<SupportBundleCard />);
    await userEvent.click(await screen.findByRole('button', { name: 'Create bundle' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('A bundle is being collected.');
  });

  it('keeps polling after a read fails', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    stubApi({
      [GET]: () => {
        reads++;
        if (reads === 2) return [503, { code: 'unavailable', message: 'Try again.' }];
        return reads === 1 ? running('appliance', 10) : running('logs', 50);
      },
    });
    render(<SupportBundleCard />);
    expect(await screen.findByText('Collecting: Appliance state')).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(2000));
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(await screen.findByText('Collecting: Container logs')).toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('retries a first read that fails', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let reads = 0;
    stubApi({ [GET]: () => (++reads === 1 ? [503, { code: 'unavailable', message: 'Try again.' }] : none()) });
    render(<SupportBundleCard />);
    expect(await screen.findByRole('alert')).toHaveTextContent('Try again.');
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(await screen.findByRole('button', { name: 'Create bundle' })).toBeInTheDocument();
  });

  it('stops reading once it is unmounted', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { mock } = stubApi({ [GET]: running('logs', 50) });
    const { unmount } = render(<SupportBundleCard />);
    await screen.findByText('Collecting: Container logs');
    unmount();
    const reads = mock.mock.calls.length;
    await act(() => vi.advanceTimersByTimeAsync(6000));
    expect(mock.mock.calls.length).toBe(reads);
  });

  it('gives up on a read that hangs and reads again', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    let reads = 0;
    stubApi({ [GET]: () => (++reads === 1 ? hang : none()) });
    render(<SupportBundleCard />);
    await act(() => vi.advanceTimersByTimeAsync(requestTimeoutMs));
    expect(await screen.findByText(/cannot be reached/i)).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(await screen.findByRole('button', { name: 'Create bundle' })).toBeInTheDocument();
  });

  it('gives up on a creation or deletion that hangs', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    let created = false;
    stubApi({ [GET]: () => (created ? ready : none()), [POST]: () => hang, [DELETE]: () => hang });
    render(<SupportBundleCard />);
    await userEvent.click(await screen.findByRole('button', { name: 'Create bundle' }));
    await act(() => vi.advanceTimersByTimeAsync(requestTimeoutMs));
    expect(await screen.findByText(/cannot be reached/i)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Create bundle' })).toBeEnabled();
    created = true;
    cleanup();
    render(<SupportBundleCard />);
    await userEvent.click(await screen.findByRole('button', { name: 'Delete' }));
    await act(() => vi.advanceTimersByTimeAsync(requestTimeoutMs));
    expect(await screen.findByText(/cannot be reached/i)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Delete' })).toBeEnabled();
  });

  it('scrolls to itself when the address points at it', async () => {
    const scrollIntoView = vi.fn();
    Element.prototype.scrollIntoView = scrollIntoView;
    window.history.replaceState(null, '', '#support-bundle');
    stubApi({ [GET]: none() });
    const { container } = render(<SupportBundleCard />);
    await screen.findByRole('button', { name: 'Create bundle' });
    expect(container.querySelector('#support-bundle')).toBeInTheDocument();
    expect(scrollIntoView).toHaveBeenCalledTimes(1);
    window.history.replaceState(null, '', '#');
    delete (Element.prototype as Partial<Element>).scrollIntoView;
  });
});
