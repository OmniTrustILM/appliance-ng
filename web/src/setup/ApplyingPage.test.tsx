import { act, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApplyingPage } from './ApplyingPage';
import { stubApi } from './test-utils';

const readinessRoute = 'GET /appliance/api/v1/readiness';

const assign = vi.fn();
beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal('location', { hostname: window.location.hostname, assign });
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  assign.mockReset();
});

/** Lets the clock run by seconds and the answers of the requests it started settle. */
async function wait(seconds: number) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(seconds * 1000);
  });
}

const stepNames = ['Applying the settings', 'Installing and restarting', 'Starting Kubernetes', 'Starting the console'];

function currentStep() {
  return screen.getAllByRole('listitem').find((item) => item.getAttribute('aria-current') === 'step');
}

describe('ApplyingPage on the host the browser used', () => {
  it('lists the four stages in order', () => {
    stubApi({});
    render(<ApplyingPage />);
    expect(screen.getAllByRole('listitem').map((item) => item.textContent?.split(',')[0])).toEqual(stepNames);
    expect(currentStep()).toHaveTextContent('Applying the settings');
  });

  it('announces the current stage in a status region without the elapsed time', async () => {
    stubApi({ [readinessRoute]: [200, { signIn: false, stage: 'bootstrapping' }] });
    render(<ApplyingPage />);
    await wait(0);
    const status = screen.getByRole('status');
    expect(status).toHaveTextContent('Starting Kubernetes');
    expect(status).not.toHaveTextContent('Elapsed');
  });

  it('shows the stage the appliance reports', async () => {
    stubApi({ [readinessRoute]: [200, { signIn: false, stage: 'bootstrapping' }] });
    render(<ApplyingPage />);
    await wait(5);
    expect(currentStep()).toHaveTextContent('Starting Kubernetes');
    const items = screen.getAllByRole('listitem');
    expect(items.map((item) => item.textContent?.startsWith('✓'))).toEqual([true, true, false, false]);
    expect(screen.queryByText('The appliance is restarting or not answering yet.')).not.toBeInTheDocument();
  });

  it('counts from the start time the server reports', async () => {
    stubApi({ [readinessRoute]: [200, { signIn: false, stage: 'installing', startedAt: new Date(Date.now() - 120_000).toISOString() }] });
    render(<ApplyingPage />);
    await wait(5);
    expect(screen.getByText(/Elapsed time/)).toHaveTextContent('Elapsed time 2:05');
  });

  it('keeps the last stage while nothing answers', async () => {
    const replies = [[200, { signIn: false, stage: 'handover' }], [503]] as const;
    let call = 0;
    stubApi({ [readinessRoute]: () => replies[Math.min(call++, 1)] });
    render(<ApplyingPage />);
    await wait(0);
    expect(currentStep()).toHaveTextContent('Starting the console');
    await wait(5);
    expect(currentStep()).toHaveTextContent('Starting the console');
    expect(screen.getByText('The appliance is restarting or not answering yet.')).toBeInTheDocument();
    await wait(5);
    expect(call).toBe(3);
  });

  it('shows the stage the appliance reports after a request failed', async () => {
    const replies = [[503], [200, { signIn: false, stage: 'applying' }]] as const;
    let call = 0;
    stubApi({ [readinessRoute]: () => replies[Math.min(call++, 1)] });
    render(<ApplyingPage />);
    await wait(0);
    expect(currentStep()).toHaveTextContent('Installing and restarting');
    await wait(5);
    expect(currentStep()).toHaveTextContent('Applying the settings');
  });

  it('follows the appliance back to an earlier stage after it restarted', async () => {
    const replies = [[200, { signIn: false, stage: 'handover' }], [503], [200, { signIn: false, stage: 'bootstrapping' }]] as const;
    let call = 0;
    stubApi({ [readinessRoute]: () => replies[Math.min(call++, 2)] });
    render(<ApplyingPage />);
    await wait(0);
    expect(currentStep()).toHaveTextContent('Starting the console');
    await wait(10);
    expect(currentStep()).toHaveTextContent('Starting Kubernetes');
  });

  it('shows the install stage and counts from zero on a fresh load while nothing answers', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('network'); }));
    render(<ApplyingPage />);
    await wait(5);
    expect(currentStep()).toHaveTextContent('Installing and restarting');
    expect(screen.getByText('The appliance is restarting or not answering yet.')).toBeInTheDocument();
    expect(screen.getByText(/Elapsed time/)).toHaveTextContent('Elapsed time 0:05');
  });

  it('shows the install stage at once when the first request fails', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('network'); }));
    render(<ApplyingPage />);
    await wait(0);
    expect(currentStep()).toHaveTextContent('Installing and restarting');
  });

  it('shows the reported stage at once on a fresh mount', async () => {
    stubApi({ [readinessRoute]: [200, { signIn: false, stage: 'bootstrapping' }] });
    render(<ApplyingPage />);
    await wait(0);
    expect(currentStep()).toHaveTextContent('Starting Kubernetes');
  });

  it('keeps the server start time when a later poll fails or omits it', async () => {
    const started = new Date(Date.now() - 60_000).toISOString();
    const replies = [[200, { signIn: false, stage: 'installing', startedAt: started }], [503], [200, { signIn: false, stage: 'installing' }]] as const;
    let call = 0;
    stubApi({ [readinessRoute]: () => replies[Math.min(call++, 2)] });
    render(<ApplyingPage />);
    await wait(0);
    expect(screen.getByText(/Elapsed time/)).toHaveTextContent('Elapsed time 1:00');
    await wait(5);
    expect(screen.getByText(/Elapsed time/)).toHaveTextContent('Elapsed time 1:05');
    await wait(5);
    expect(screen.getByText(/Elapsed time/)).toHaveTextContent('Elapsed time 1:10');
  });

  it('ignores a start time it cannot read', async () => {
    stubApi({ [readinessRoute]: [200, { signIn: false, stage: 'installing', startedAt: 'not a time' }] });
    render(<ApplyingPage />);
    await wait(5);
    expect(screen.getByText(/Elapsed time/)).toHaveTextContent('Elapsed time 0:05');
  });

  it('says the page updates itself', () => {
    stubApi({});
    render(<ApplyingPage />);
    expect(screen.getByText('This page updates by itself. Keep it open; the appliance restarts once.')).toBeInTheDocument();
  });

  it('points to the appliance console when the page does not know the address, as after a reload', () => {
    stubApi({});
    render(<ApplyingPage />);
    expect(screen.getByText(/If the address changed, open the console at the address shown on the appliance console\./)).toBeInTheDocument();
  });

  it('opens the console once signing in works', async () => {
    stubApi({ [readinessRoute]: [200, { signIn: true }] });
    render(<ApplyingPage />);
    await wait(5);
    expect(assign).toHaveBeenCalledWith('/appliance/');
  });

  it('asks every five seconds and stops when the page is left', async () => {
    const { mock } = stubApi({ [readinessRoute]: [200, { signIn: false, stage: 'applying' }] });
    const { unmount } = render(<ApplyingPage />);
    await wait(0);
    expect(mock).toHaveBeenCalledTimes(1);
    await wait(4);
    expect(mock).toHaveBeenCalledTimes(1);
    await wait(1);
    expect(mock).toHaveBeenCalledTimes(2);
    unmount();
    await wait(30);
    expect(mock).toHaveBeenCalledTimes(2);
  });

  it('does not start a poll while the previous one is still waiting for an answer', async () => {
    const mock = vi.fn(() => new Promise<Response>(() => {}));
    vi.stubGlobal('fetch', mock);
    render(<ApplyingPage />);
    await wait(5);
    expect(mock).toHaveBeenCalledTimes(1);
    await wait(30);
    expect(mock).toHaveBeenCalledTimes(1);
  });

  it('shows the elapsed time as minutes and seconds', async () => {
    stubApi({ [readinessRoute]: [200, { signIn: false, stage: 'applying' }] });
    render(<ApplyingPage />);
    expect(screen.getByText('0:00')).toBeInTheDocument();
    await wait(65);
    expect(screen.getByText('1:05')).toBeInTheDocument();
  });

  it('counts the time on the clock, not the ticks a throttled tab delivered', async () => {
    stubApi({ [readinessRoute]: [200, { signIn: false, stage: 'applying' }] });
    render(<ApplyingPage />);
    act(() => {
      vi.setSystemTime(Date.now() + 90_000);
    });
    await wait(1);
    expect(screen.getByText('1:31')).toBeInTheDocument();
  });
});

describe('ApplyingPage on another address than the browser used', () => {
  it('sends no request to the other host and shows the link and the elapsed time', async () => {
    const { mock } = stubApi({});
    render(<ApplyingPage address="10.0.0.5" />);
    await wait(125);
    expect(mock).not.toHaveBeenCalled();
    expect(screen.getByRole('link', { name: 'Open the console' })).toHaveAttribute('href', 'https://10.0.0.5:8443/');
    expect(screen.getByText('2:05')).toBeInTheDocument();
    expect(screen.getByText('10.0.0.5')).toBeInTheDocument();
  });
});
