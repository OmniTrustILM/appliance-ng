import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { stubApi } from '../../setup/test-utils';
import { ComponentLog, truncationNote } from './ComponentLog';
import { API, log, pod } from './fixtures';

afterEach(() => {
  vi.unstubAllGlobals();
});

const LOG = `GET ${API}/components/keystore/log`;

const restarted = {
  ...pod,
  restarts: 2,
  containers: [
    { name: 'connector', ready: false, restarts: 2, lastTermination: { reason: 'Error', exitCode: 1, time: '2026-12-17T14:03:00Z' } },
    { name: 'sidecar', ready: true, restarts: 0 },
  ],
};
const other = { ...pod, name: 'keystore-a1b2', containers: [{ name: 'connector', ready: true, restarts: 0 }] };

/** The query of each log read, in order. */
function logQueries(mock: ReturnType<typeof stubApi>['mock']) {
  return mock.mock.calls
    .map(([request]) => new URL(request.url))
    .filter((url) => url.pathname.endsWith('/log'))
    .map((url) => Object.fromEntries(url.searchParams));
}

describe('ComponentLog', () => {
  it('reads the log of the first container of the first pod', async () => {
    const { mock } = stubApi({ [LOG]: [200, log] });
    render(<ComponentLog id="keystore" pods={[pod]} />);
    expect(await screen.findByLabelText('Log')).toHaveTextContent('started listening');
    expect(logQueries(mock)).toEqual([{ pod: 'keystore-7f9c', container: 'connector', previous: 'false' }]);
    expect(screen.queryByText(truncationNote)).not.toBeInTheDocument();
  });

  it('offers no previous run for a container that never restarted', async () => {
    stubApi({ [LOG]: [200, log] });
    render(<ComponentLog id="keystore" pods={[pod]} />);
    await screen.findByLabelText('Log');
    expect(screen.queryByRole('button', { name: 'Previous' })).not.toBeInTheDocument();
  });

  it('reads the previous run of a container that restarted', async () => {
    const { mock } = stubApi({ [LOG]: [200, log] });
    const user = userEvent.setup();
    render(<ComponentLog id="keystore" pods={[restarted]} />);
    await user.click(screen.getByRole('button', { name: 'Previous' }));
    await waitFor(() => expect(logQueries(mock)).toContainEqual({ pod: 'keystore-7f9c', container: 'connector', previous: 'true' }));
    expect(screen.getByRole('button', { name: 'Previous' })).toHaveAttribute('aria-pressed', 'true');
    await user.click(screen.getByRole('button', { name: 'Current' }));
    await waitFor(() => expect(logQueries(mock).at(-1)).toEqual({ pod: 'keystore-7f9c', container: 'connector', previous: 'false' }));
    await user.click(screen.getByRole('button', { name: 'Previous' }));

    await user.selectOptions(screen.getByLabelText('Container'), 'sidecar');
    await waitFor(() => expect(logQueries(mock).at(-1)).toEqual({ pod: 'keystore-7f9c', container: 'sidecar', previous: 'false' }));
    expect(screen.queryByRole('button', { name: 'Previous' })).not.toBeInTheDocument();
  });

  it('reads the log of another pod when it is chosen', async () => {
    const { mock } = stubApi({ [LOG]: [200, log] });
    const user = userEvent.setup();
    render(<ComponentLog id="keystore" pods={[pod, other]} />);
    await screen.findByLabelText('Log');
    await user.selectOptions(screen.getByLabelText('Pod'), 'keystore-a1b2');
    await waitFor(() => expect(logQueries(mock).at(-1)).toEqual({ pod: 'keystore-a1b2', container: 'connector', previous: 'false' }));
  });

  it('says when older lines were dropped', async () => {
    stubApi({ [LOG]: [200, { ...log, truncated: true }] });
    render(<ComponentLog id="keystore" pods={[pod]} />);
    expect(await screen.findByText(truncationNote)).toBeInTheDocument();
  });

  it('reads the log again on Refresh and copies its lines', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText } });
    const { mock } = stubApi({ [LOG]: [200, log] });
    render(<ComponentLog id="keystore" pods={[pod]} />);
    await screen.findByLabelText('Log');
    await userEvent.click(screen.getByRole('button', { name: 'Refresh log' }));
    await waitFor(() => expect(logQueries(mock)).toHaveLength(2));
    await userEvent.click(screen.getByRole('button', { name: 'Copy' }));
    expect(writeText).toHaveBeenCalledWith('started\nlistening');
    expect(await screen.findByRole('button', { name: 'Copied' })).toBeInTheDocument();
  });

  it('keeps the Copy label when the clipboard refuses', async () => {
    vi.stubGlobal('navigator', { ...navigator, clipboard: { writeText: vi.fn().mockRejectedValue(new Error('denied')) } });
    stubApi({ [LOG]: [200, { ...log, lines: [] }] });
    render(<ComponentLog id="keystore" pods={[pod]} />);
    expect(await screen.findByLabelText('Log')).toHaveTextContent('The log is empty.');
    await userEvent.click(screen.getByRole('button', { name: 'Copy' }));
    expect(screen.getByRole('button', { name: 'Copy' })).toBeInTheDocument();
  });

  it('shows why a log could not be read', async () => {
    stubApi({ [LOG]: [404, { code: 'not_found', message: 'The pod is not one of the component.' }] });
    render(<ComponentLog id="keystore" pods={[pod]} />);
    expect(await screen.findByRole('alert')).toHaveTextContent('The pod is not one of the component.');
  });

  it('keeps the pod picker when the first pod has no container yet', async () => {
    const { mock } = stubApi({ [LOG]: [200, log] });
    const user = userEvent.setup();
    render(<ComponentLog id="keystore" pods={[{ ...pod, name: 'keystore-new', containers: [] }, other]} />);
    expect(screen.getByText('No container to read a log from.')).toBeInTheDocument();
    await user.selectOptions(screen.getByLabelText('Pod'), 'keystore-a1b2');
    await waitFor(() => expect(logQueries(mock)).toEqual([{ pod: 'keystore-a1b2', container: 'connector', previous: 'false' }]));
  });

  it('says so when there is no container', () => {
    render(<ComponentLog id="keystore" pods={[]} />);
    expect(screen.getByText('No container to read a log from.')).toBeInTheDocument();
  });
});
