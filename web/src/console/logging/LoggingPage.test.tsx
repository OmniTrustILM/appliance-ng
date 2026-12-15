import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { stubApi } from '../../setup/test-utils';
import { timeOfDay } from './debug';
import { LoggingPage } from './LoggingPage';

const until = '2026-12-15T14:30:00Z';
const logging = (debugUntil?: string) =>
  [200, {
    components: [
      { component: 'manager', available: true },
      { component: 'ilm', available: true, debugUntil },
      { component: 'keycloak', available: false },
    ],
    destinations: [],
  }] as const;

afterEach(() => vi.unstubAllGlobals());

describe('LoggingPage', () => {
  it('lists the available components with their level', async () => {
    stubApi({ 'GET /appliance/api/v1/logging': logging(until) });
    render(<LoggingPage />);
    expect(await screen.findByText('Appliance manager')).toBeInTheDocument();
    expect(screen.getByText(`Debug until ${timeOfDay(until)}`)).toBeInTheDocument();
    expect(screen.queryByText('Keycloak')).not.toBeInTheDocument();
  });

  it('turns the manager on for the chosen duration without asking', async () => {
    const { sent } = stubApi({
      'GET /appliance/api/v1/logging': logging(),
      'PUT /appliance/api/v1/logging/debug/manager': [202],
    });
    render(<LoggingPage />);
    await userEvent.selectOptions(await screen.findByLabelText('Duration for Appliance manager'), '4h');
    const [manager] = screen.getAllByRole('button', { name: 'Turn on' });
    await userEvent.click(manager);
    expect(sent['PUT /appliance/api/v1/logging/debug/manager']).toEqual([{ duration: '4h' }]);
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('asks before ILM restarts, and sends nothing when cancelled', async () => {
    const { sent } = stubApi({
      'GET /appliance/api/v1/logging': logging(),
      'PUT /appliance/api/v1/logging/debug/ilm': [202],
    });
    render(<LoggingPage />);
    await screen.findByText('ILM');
    await userEvent.click(screen.getAllByRole('button', { name: 'Turn on' })[1]);
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByText('ILM restarts its pods, about 2 minutes.')).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(sent['PUT /appliance/api/v1/logging/debug/ilm']).toBeUndefined();

    await userEvent.click(screen.getAllByRole('button', { name: 'Turn on' })[1]);
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Turn on' }));
    expect(sent['PUT /appliance/api/v1/logging/debug/ilm']).toEqual([{ duration: '1h' }]);
  });

  it('turns ILM off after asking and shows a refusal', async () => {
    const { sent } = stubApi({
      'GET /appliance/api/v1/logging': logging(until),
      'DELETE /appliance/api/v1/logging/debug/ilm': [409, { code: 'not_set_up', message: 'The appliance is not set up.' }],
    });
    render(<LoggingPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Turn off now' }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Turn off' }));
    expect(sent['DELETE /appliance/api/v1/logging/debug/ilm']).toHaveLength(1);
    expect(await screen.findByText('The appliance is not set up.')).toBeInTheDocument();
  });

  it('shows a failed read', async () => {
    stubApi({ 'GET /appliance/api/v1/logging': [500, { code: 'internal', message: 'The request failed.' }] });
    render(<LoggingPage />);
    expect(await screen.findByText('The request failed.')).toBeInTheDocument();
  });
});

describe('LoggingPage refresh', () => {
  afterEach(() => vi.useRealTimers());

  it('reads the components again as a background refresh when a debug time ends', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const soon = new Date(Date.now() + 5000).toISOString();
    let reads = 0;
    const { mock } = stubApi({ 'GET /appliance/api/v1/logging': () => (reads++ === 0 ? logging(soon) : logging()) });
    render(<LoggingPage />);
    expect(await screen.findByRole('button', { name: 'Turn off now' })).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(7000);
    await waitFor(() => expect(screen.getAllByRole('button', { name: 'Turn on' })).toHaveLength(2));
    expect(reads).toBe(2);
    expect(mock.mock.calls.map(([request]) => request.headers.get('X-Background-Refresh'))).toEqual([null, '1']);
  });

  it('warns when the refresh fails and tries again after a pause', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const soon = new Date(Date.now() + 5000).toISOString();
    const replies = [logging(soon), [500, { code: 'internal', message: 'The request failed.' }] as const, logging()];
    let reads = 0;
    stubApi({ 'GET /appliance/api/v1/logging': () => replies[Math.min(reads++, 2)] });
    render(<LoggingPage />);
    await screen.findByRole('button', { name: 'Turn off now' });
    await vi.advanceTimersByTimeAsync(7000);
    expect(await screen.findByText(/could not be read again.*The request failed\./)).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(5000);
    expect(reads).toBe(2);
    await vi.advanceTimersByTimeAsync(6000);
    await waitFor(() => expect(screen.getAllByRole('button', { name: 'Turn on' })).toHaveLength(2));
    expect(screen.queryByText(/could not be read again/)).not.toBeInTheDocument();
  });
});
