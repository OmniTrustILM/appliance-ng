import { act, fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes, useLocation } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { hang, stubApi } from '../../setup/test-utils';
import { POSITIONS_KEY } from './DeploymentMap';
import { DeploymentPage } from './DeploymentPage';
import { API, deployment, keystore, log } from './fixtures';

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

function Path() {
  return <output aria-label="path">{useLocation().pathname}</output>;
}

function renderAt(path: string) {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Routes>
        <Route path="/deployment" element={<DeploymentPage />} />
        <Route path="/deployment/:id" element={<DeploymentPage />} />
      </Routes>
      <Path />
    </MemoryRouter>,
  );
}

// A screen under 768 px wide, where the page starts with the list.
function narrow() {
  vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(max-width: 767px)', media: query, addEventListener: () => {}, removeEventListener: () => {} }));
}

const reads = (mock: ReturnType<typeof stubApi>['mock']) => mock.mock.calls.filter(([request]) => new URL(request.url).pathname === API);

describe('DeploymentPage', () => {
  beforeEach(narrow);

  it('lists the components with their state words', async () => {
    stubApi({ [`GET ${API}`]: [200, deployment] });
    renderAt('/deployment');
    expect(await screen.findByRole('link', { name: 'Keystore' })).toBeInTheDocument();
    expect(screen.getAllByText('Failed')).toHaveLength(2);
    expect(screen.getAllByText('Waiting')).toHaveLength(2);
    expect(screen.getByText('Ready')).toBeInTheDocument();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('opens the details from the address and closes them back to the list', async () => {
    stubApi({
      [`GET ${API}`]: [200, deployment],
      [`GET ${API}/components/keystore`]: [200, keystore],
      [`GET ${API}/components/keystore/log`]: [200, log],
    });
    renderAt('/deployment/keystore');
    expect(await screen.findByRole('dialog', { name: 'Keystore' })).toBeInTheDocument();
    await screen.findByRole('heading', { name: 'Steps' });
    await userEvent.keyboard('{Escape}');
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(screen.getByLabelText('path')).toHaveTextContent(/^\/deployment$/);

    // The map's drag handling reads the press's window, which jsdom leaves out: the map is clicked without a press.
    fireEvent.click(screen.getByRole('link', { name: 'Keystore' }));
    expect(await screen.findByRole('dialog', { name: 'Keystore' })).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(screen.getByLabelText('path')).toHaveTextContent(/^\/deployment$/);
  });

  it('polls every five seconds as a background refresh and keeps the last map while a read fails', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let calls = 0;
    const { mock } = stubApi({ [`GET ${API}`]: () => (++calls === 2 ? [503] : [200, deployment]) });
    renderAt('/deployment');
    expect(await screen.findByRole('link', { name: 'Keystore' })).toBeInTheDocument();
    expect(reads(mock)[0][0].headers.get('X-Background-Refresh')).toBe('1');
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(reads(mock)).toHaveLength(2);
    expect(screen.getByRole('alert')).toHaveTextContent('cannot be reached');
    expect(screen.getByRole('link', { name: 'Keystore' })).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(5000));
    expect(reads(mock)).toHaveLength(3);
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('gives up a read that hangs and stops polling when it is closed', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { mock } = stubApi({ [`GET ${API}`]: hang });
    const { unmount } = renderAt('/deployment');
    await act(() => vi.advanceTimersByTimeAsync(10000));
    expect(screen.getByRole('alert')).toHaveTextContent('cannot be reached');
    unmount();
    await act(() => vi.advanceTimersByTimeAsync(20000));
    expect(reads(mock)).toHaveLength(1);
  });
});

describe('DeploymentPage map', () => {
  it('shows the map on a wide screen and switches to the list and back', async () => {
    stubApi({ [`GET ${API}`]: [200, deployment] });
    renderAt('/deployment');
    expect(await screen.findByRole('button', { name: 'Map' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.queryByRole('table')).not.toBeInTheDocument();
    expect(screen.getByRole('link', { name: /^Keystore/ })).toHaveTextContent('ILM refused the registration');

    await userEvent.click(screen.getByRole('button', { name: 'List' }));
    expect(screen.getByRole('table')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Map' }));
    expect(screen.queryByRole('table')).not.toBeInTheDocument();
  });

  it('opens a component with Enter on its node', async () => {
    stubApi({ [`GET ${API}`]: [200, deployment], [`GET ${API}/components/keystore`]: [200, keystore], [`GET ${API}/components/keystore/log`]: [200, log] });
    renderAt('/deployment');
    const node = await screen.findByRole('link', { name: /^Keystore/ });
    node.focus();
    await userEvent.keyboard('{Enter}');
    expect(screen.getByLabelText('path')).toHaveTextContent(/^\/deployment\/keystore$/);
    expect(await screen.findByRole('dialog', { name: 'Keystore' })).toBeInTheDocument();
  });

  it('shows the ready replicas of a degraded component and an ILM program on the map', async () => {
    const counted = { ready: 2, desired: 3, state: 'degraded' as const };
    const nodes = deployment.nodes.map((n) => (n.id === 'traefik' || n.id === 'ilm-core' ? { ...n, ...counted, blockedBy: undefined } : n));
    stubApi({ [`GET ${API}`]: [200, { ...deployment, nodes }] });
    renderAt('/deployment');
    const traefik = await screen.findByRole('link', { name: /^Traefik/ });
    expect(within(traefik).getByText('Degraded')).toBeInTheDocument();
    expect(within(traefik).getByText('2/3 ready')).toBeInTheDocument();
    expect(within(screen.getByRole('link', { name: /^core/ })).getByText('2/3 ready')).toBeInTheDocument();
  });

  it('opens an ILM program from its row in the ILM box, whose header opens nothing', async () => {
    stubApi({ [`GET ${API}`]: [200, deployment] });
    renderAt('/deployment');
    const row = await screen.findByRole('link', { name: /^core/ });
    expect(screen.queryByRole('link', { name: /^ILM/ })).not.toBeInTheDocument();
    expect(within(row).getByText('Waiting')).toBeInTheDocument();
    expect(row).toHaveTextContent('waiting for PostgreSQL');
    expect(within(row).getByTitle('waiting for PostgreSQL')).toBeInTheDocument();
    fireEvent.click(row);
    expect(screen.getByLabelText('path')).toHaveTextContent(/^\/deployment\/ilm-core$/);
  });

  it('keeps the positions of moved components until Reset layout', async () => {
    localStorage.setItem(POSITIONS_KEY, JSON.stringify({ keystore: { x: 500, y: 400 } }));
    stubApi({ [`GET ${API}`]: [200, deployment] });
    renderAt('/deployment');
    const node = () => screen.getByRole('link', { name: /^Keystore/ }).closest('.react-flow__node') as HTMLElement;
    await screen.findByRole('link', { name: /^Keystore/ });
    expect(node().style.transform).toBe('translate(500px, 400px)');
    await userEvent.click(await screen.findByRole('button', { name: 'Reset layout' }));
    expect(node().style.transform).not.toBe('translate(500px, 400px)');
    expect(localStorage.getItem(POSITIONS_KEY)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Reset layout' })).not.toBeInTheDocument();
  });

  it('opens another component from the map while a panel is open', async () => {
    stubApi({ [`GET ${API}`]: [200, deployment], [`GET ${API}/components/ilm-core`]: hang, [`GET ${API}/components/keystore`]: hang });
    renderAt('/deployment/ilm-core');
    expect(await screen.findByRole('dialog', { name: 'core' })).toBeInTheDocument();
    const keystore = await screen.findByRole('link', { name: /^Keystore/ });
    fireEvent.pointerDown(keystore);
    fireEvent.click(keystore);
    expect(await screen.findByRole('dialog', { name: 'Keystore' })).toBeInTheDocument();
    expect(screen.getByLabelText('path')).toHaveTextContent(/^\/deployment\/keystore$/);
  });
});
