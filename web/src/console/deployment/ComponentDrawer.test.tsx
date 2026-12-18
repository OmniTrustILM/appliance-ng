import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { useState } from 'react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { requestTimeoutMs, slowRequestTimeoutMs } from '../../api/client';
import { hang, stubApi } from '../../setup/test-utils';
import { ComponentDrawer } from './ComponentDrawer';
import { API, keystore, log, nodes, postgresql } from './fixtures';
import { when } from './when';

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

const nameOf = (id: string) => nodes.find((n) => n.id === id)?.displayName ?? id;

function renderDrawer(id: string, onClose = vi.fn()) {
  render(
    <MemoryRouter>
      <ComponentDrawer id={id} node={nodes.find((n) => n.id === id)} nameOf={nameOf} onClose={onClose} />
    </MemoryRouter>,
  );
  return onClose;
}

function section(name: string) {
  return screen.getByRole('heading', { name }).closest('section') as HTMLElement;
}

describe('ComponentDrawer', () => {
  it('shows the problem, steps, ILM refusal, pods, events and log of a connector', async () => {
    stubApi({ [`GET ${API}/components/keystore`]: [200, keystore], [`GET ${API}/components/keystore/log`]: [200, log] });
    renderDrawer('keystore');
    const panel = screen.getByRole('dialog', { name: 'Keystore' });
    expect(panel).toHaveFocus();
    expect(panel.tagName).toBe('DIALOG');
    expect(within(panel).getByText('Failed')).toBeInTheDocument();
    expect(within(panel).getByText(`since ${when('2026-12-17T14:02:00Z')}`)).toBeInTheDocument();
    expect(within(panel).getByText(/^Problem:/).parentElement).toHaveTextContent('Problem: ILM refused the registration');

    await screen.findByRole('heading', { name: 'Steps' });
    expect(section('Steps')).toHaveTextContent(`Scheduled ✓ done ${when('2026-12-17T14:01:00Z')}`);
    expect(section('Steps')).toHaveTextContent('Registered in ILM ✕ failed');
    expect(section('Steps')).toHaveTextContent('Approved – not reached');
    expect(section('ILM')).toHaveTextContent('not listed');
    expect(section('ILM')).toHaveTextContent(`Refused (HTTP 422) at ${when('2026-12-17T14:05:00Z')}: ILM refused the registration`);
    expect(section('ILM')).toHaveTextContent('Connector with the same URL already exists');
    expect(section('Pods')).toHaveTextContent('keystore-7f9c · node-2 · Running · restarts 0');
    expect(section('Events')).toHaveTextContent('Warning Unhealthy ×3');
    expect(await within(section('Log')).findByLabelText('Log')).toHaveTextContent('started');
    expect(screen.getByRole('link', { name: 'Create a support bundle' })).toHaveAttribute('href', '/system#support-bundle');
  });

  it('says ILM has not answered since the manager started', async () => {
    const ilm = { status: 'waitingForApproval', statusTime: '2026-12-17T14:00:00Z', noAnswerSince: '2026-12-17T13:00:00Z', conditions: [{ type: 'Registered', status: 'False' as const, reason: 'Pending', message: 'not yet' }] };
    stubApi({ [`GET ${API}/components/keystore`]: [200, { ...keystore, ilm }] });
    renderDrawer('keystore');
    await screen.findByRole('heading', { name: 'ILM' });
    expect(section('ILM')).toHaveTextContent(`waiting for approval since ${when('2026-12-17T14:00:00Z')}`);
    expect(section('ILM')).toHaveTextContent(`no answer recorded since ${when('2026-12-17T13:00:00Z')}`);
    expect(section('ILM')).toHaveTextContent('Registered: False (Pending) not yet');
  });

  it('lists the last exit of a container and says when pods and events were cut', async () => {
    const restarted = { ...keystore.pods[0], restarts: 1, containers: [{ name: 'connector', ready: false, restarts: 1, lastTermination: { reason: 'Error', exitCode: 1, time: '2026-12-17T14:03:00Z' } }] };
    stubApi({ [`GET ${API}/components/keystore`]: [200, { ...keystore, ilm: undefined, steps: [], pods: [restarted], podsTruncated: true, eventsTruncated: true }] });
    renderDrawer('keystore');
    await screen.findByRole('heading', { name: 'Pods' });
    expect(section('Pods')).toHaveTextContent(`connector: last exit Error, code 1, ${when('2026-12-17T14:03:00Z')}`);
    expect(section('Pods')).toHaveTextContent('More pods exist than are listed.');
    expect(section('Events')).toHaveTextContent('Older events are not shown.');
    expect(screen.queryByRole('heading', { name: 'Steps' })).not.toBeInTheDocument();
    expect(screen.queryByRole('heading', { name: 'ILM' })).not.toBeInTheDocument();
  });

  it('says so when a component has no pods or events', async () => {
    stubApi({ [`GET ${API}/components/ilm-core`]: [200, { ...keystore, node: nodes[4], ilm: undefined, pods: [], events: [] }] });
    renderDrawer('ilm-core');
    expect(await screen.findByText('No pods.')).toBeInTheDocument();
    expect(screen.getByText('No events in the last hour.')).toBeInTheDocument();
    expect(screen.getByText(/^Problem:/).parentElement).toHaveTextContent('Problem: waiting for PostgreSQL');
  });

  it('reads the details again on Refresh', async () => {
    const { sent } = stubApi({ [`GET ${API}/components/keystore`]: [200, keystore], [`GET ${API}/components/keystore/log`]: [200, log] });
    renderDrawer('keystore');
    await screen.findByRole('heading', { name: 'Steps' });
    await userEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    await waitFor(() => expect(sent[`GET ${API}/components/keystore`]).toHaveLength(2));
  });

  it('shows the check of an external service and runs it again', async () => {
    const { sent } = stubApi({ [`GET ${API}/components/postgresql`]: [200, postgresql] });
    renderDrawer('postgresql');
    expect(await screen.findByText('db.example.com:5432')).toBeInTheDocument();
    expect(screen.getByText('cannot be reached', { selector: 'dd' })).toBeInTheDocument();
    expect(screen.getByText(when('2026-12-17T14:10:00Z'), { selector: 'dd' })).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /Components page/ })).toHaveAttribute('href', '/platform');
    expect(screen.queryByRole('button', { name: 'Refresh' })).not.toBeInTheDocument();
    expect(screen.queryByRole('heading', { name: 'Log' })).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Run again' }));
    await waitFor(() => expect(sent[`GET ${API}/components/postgresql`]).toHaveLength(2));
  });

  it('shows a ready check as ready', async () => {
    stubApi({ [`GET ${API}/components/postgresql`]: [200, { ...postgresql, probe: { host: 'db', result: 'ready', time: '2026-12-17T14:10:00Z' } }] });
    renderDrawer('postgresql');
    expect(await screen.findByText('ready', { selector: 'dd' })).toBeInTheDocument();
  });

  it('closes on Escape and on Close', async () => {
    stubApi({ [`GET ${API}/components/keystore`]: [404, { code: 'not_found', message: 'No such component.' }] });
    const onClose = renderDrawer('keystore');
    expect(await screen.findByRole('alert')).toHaveTextContent('No such component.');
    await userEvent.keyboard('{Escape}');
    expect(onClose).toHaveBeenCalledTimes(1);
    await userEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(onClose).toHaveBeenCalledTimes(2);
  });

  it('closes on a press outside it, not on one inside it', async () => {
    stubApi({ [`GET ${API}/components/keystore`]: [404, { code: 'not_found', message: 'No such component.' }] });
    const onClose = renderDrawer('keystore');
    const alert = await screen.findByRole('alert');
    await userEvent.click(alert);
    expect(onClose).not.toHaveBeenCalled();
    await userEvent.click(document.body);
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('leaves a press on a link outside it to the link', async () => {
    stubApi({ [`GET ${API}/components/keystore`]: [404, { code: 'not_found', message: 'No such component.' }] });
    const onClose = vi.fn();
    render(
      <MemoryRouter>
        <a href="#elsewhere">Elsewhere</a>
        <ComponentDrawer id="keystore" node={nodes.find((n) => n.id === 'keystore')} nameOf={nameOf} onClose={onClose} />
      </MemoryRouter>,
    );
    await screen.findByRole('alert');
    fireEvent.pointerDown(screen.getByText('Elsewhere'));
    expect(onClose).not.toHaveBeenCalled();
  });

  it('waits for the check of an external service as long as the appliance may take for it', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, toFake: ['setTimeout', 'clearTimeout'] });
    stubApi({ [`GET ${API}/components/postgresql`]: hang });
    renderDrawer('postgresql');
    await act(() => vi.advanceTimersByTimeAsync(requestTimeoutMs));
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(slowRequestTimeoutMs - requestTimeoutMs));
    expect(await screen.findByRole('alert')).toBeInTheDocument();
  });

  it('gives the focus back to what opened it when it closes', async () => {
    stubApi({ [`GET ${API}/components/keystore`]: [200, keystore], [`GET ${API}/components/keystore/log`]: [200, log] });
    function Opener() {
      const [open, setOpen] = useState(false);
      return (
        <MemoryRouter>
          <button type="button" onClick={() => setOpen(true)}>Open</button>
          {open && <ComponentDrawer id="keystore" nameOf={nameOf} onClose={() => setOpen(false)} />}
        </MemoryRouter>
      );
    }
    render(<Opener />);
    await userEvent.click(screen.getByRole('button', { name: 'Open' }));
    expect(screen.getByRole('dialog')).toHaveFocus();
    await userEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(screen.getByRole('button', { name: 'Open' })).toHaveFocus();
  });

  it('keeps the page behind it inert while it covers the page', async () => {
    stubApi({ [`GET ${API}/components/keystore`]: [200, keystore], [`GET ${API}/components/keystore/log`]: [200, log] });
    const media = { matches: false, media: '(max-width: 560px)', listeners: [] as (() => void)[],
      addEventListener: (_: string, l: () => void) => media.listeners.push(l),
      removeEventListener: (_: string, l: () => void) => { media.listeners = media.listeners.filter((m) => m !== l); } };
    vi.stubGlobal('matchMedia', (query: string) => (query === media.media ? media : { matches: false, addEventListener: () => {}, removeEventListener: () => {} }));
    function Opener() {
      const [open, setOpen] = useState(false);
      return (
        <MemoryRouter>
          <button type="button" onClick={() => setOpen(true)}>Open</button>
          {open && <ComponentDrawer id="keystore" nameOf={nameOf} onClose={() => setOpen(false)} />}
        </MemoryRouter>
      );
    }
    render(<Opener />);
    const opener = screen.getByRole('button', { name: 'Open' });
    await userEvent.click(opener);
    expect(opener).not.toHaveAttribute('inert');
    media.matches = true;
    act(() => media.listeners.forEach((l) => l()));
    expect(opener).toHaveAttribute('inert');
    expect(screen.getByRole('dialog')).not.toHaveAttribute('inert');
    await userEvent.keyboard('{Escape}');
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(opener).not.toHaveAttribute('inert');
    expect(opener).toHaveFocus();
    expect(media.listeners).toHaveLength(0);
  });

  it('makes inert what the page shows behind it after it opened', async () => {
    stubApi({ [`GET ${API}/components/keystore`]: [200, keystore], [`GET ${API}/components/keystore/log`]: [200, log] });
    vi.stubGlobal('matchMedia', () => ({ matches: true, addEventListener: () => {}, removeEventListener: () => {} }));
    function Page({ loaded, open }: Readonly<{ loaded: boolean; open: boolean }>) {
      return (
        <MemoryRouter>
          {loaded && <button type="button">Loaded later</button>}
          {open && <ComponentDrawer id="keystore" nameOf={nameOf} onClose={vi.fn()} />}
        </MemoryRouter>
      );
    }
    const { rerender } = render(<Page loaded={false} open />);
    rerender(<Page loaded open />);
    const late = screen.getByRole('button', { name: 'Loaded later', hidden: true });
    await waitFor(() => expect(late).toHaveAttribute('inert'));
    rerender(<Page loaded open={false} />);
    expect(late).not.toHaveAttribute('inert');
  });

  it('names a component the map does not know by its id until its details are read', () => {
    stubApi({});
    render(<MemoryRouter><ComponentDrawer id="ilm-auth" nameOf={nameOf} onClose={vi.fn()} /></MemoryRouter>);
    expect(screen.getByRole('dialog', { name: 'ilm-auth' })).toBeInTheDocument();
  });
});
