import { act, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { stubApi } from '../../setup/test-utils';
import { ClusterPage } from './ClusterPage';
import { refreshMs } from './useCluster';

const CLUSTER = 'GET /appliance/api/v1/cluster';
const ACTION = (node: string, action: string) => `POST /appliance/api/v1/cluster/nodes/${node}/${action}`;
const SHUTDOWN = 'POST /appliance/api/v1/cluster/shutdown';
const FINGERPRINT_READ = 'POST /appliance/api/v1/cluster/nodes/fingerprint';
const PROBE = 'POST /appliance/api/v1/cluster/nodes/probe';
const FINGERPRINT = 'AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89';

const voting = (n: number, over: object = {}) => ({
  hostName: `ilm${n}.example.com`, role: 'voting', address: `192.0.2.1${n}`, ready: true, etcdHealthy: true, talos: 'v1.14.5',
  kubernetes: 'v1.37.1', tags: [], copyBehind: false, configPending: false, ...over,
});
const worker = (n: number, over: object = {}) => voting(n, { role: 'worker', etcdHealthy: false, ...over });

function cluster(nodes: object[], over: object = {}) {
  return {
    address: { virtual: '192.0.2.100', console: '192.0.2.101' }, holder: 'ilm1.example.com', consoleHolder: 'ilm1.example.com',
    addressChange: { address: { virtual: '192.0.2.100', console: '192.0.2.101' }, step: 'done', startedAt: '2026-11-30T10:00:00Z' },
    leader: 'ilm1.example.com', databasePrimary: 'ilm1.example.com', nodes, ...over,
  };
}

const action = (over: object = {}) => ({ action: 'drain', node: 'ilm2.example.com', step: 'evict', startedAt: '2026-12-01T10:00:00Z', ...over });
const three = [voting(1), voting(2), voting(3)];

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function renderPage() {
  return render(<MemoryRouter><ClusterPage /></MemoryRouter>);
}

async function rowOf(host: string) {
  const cell = await screen.findByText(host);
  const row = cell.closest('tr');
  if (!row) throw new Error(`no row for ${host}`);
  return within(row);
}

/** Opens the details of a node, if closed, and returns its details row. */
async function detailsOf(host: string) {
  const toggle = await screen.findByRole('button', { name: (name) => name === `Show details of ${host}` || name === `Hide details of ${host}` });
  if (toggle.getAttribute('aria-expanded') === 'false') await userEvent.click(toggle);
  const details = document.getElementById(toggle.getAttribute('aria-controls') ?? '');
  if (!details) throw new Error(`no details for ${host}`);
  return within(details);
}

async function ask(host: string, button: string, title: string) {
  await userEvent.click((await detailsOf(host)).getByRole('button', { name: `${button} ${host}` }));
  return screen.getByRole('dialog', { name: title });
}

describe('node actions', () => {
  it.each([
    ['Drain', 'drain', 'Drain ilm2.example.com?', /moves the database primary/i],
    ['Reboot', 'reboot', 'Reboot ilm2.example.com?', /drained first/i],
    ['Shut down', 'shutdown', 'Shut ilm2.example.com down?', /stays down until someone starts it/i],
    ['Remove', 'remove', 'Remove ilm2.example.com?', /wipes its disks/i],
  ])('%s asks for a confirmation, posts it and shows the action that runs', async (button, path, title, warning) => {
    let started = false;
    const { sent } = stubApi({
      [CLUSTER]: () => [200, cluster([voting(1), voting(2), voting(3), worker(4)], started ? { action: action({ action: path }) } : {})],
      [ACTION('ilm2.example.com', path)]: () => {
        started = true;
        return [202];
      },
    });
    renderPage();
    const dialog = await ask('ilm2.example.com', button, title);
    expect(dialog).toHaveTextContent(warning);
    expect(sent[ACTION('ilm2.example.com', path)]).toBeUndefined();
    await userEvent.click(within(dialog).getByRole('button', { name: button }));
    expect(sent[ACTION('ilm2.example.com', path)]).toEqual([{ confirm: true }]);
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(await screen.findByLabelText('Node action')).toHaveTextContent(/evicting the pods/i);
  });

  it('names each button after its node', async () => {
    stubApi({ [CLUSTER]: [200, cluster(three)] });
    renderPage();
    const row = await detailsOf('ilm2.example.com');
    for (const label of ['Drain', 'Reboot', 'Shut down', 'Remove']) {
      expect(row.getByRole('button', { name: `${label} ilm2.example.com` })).toHaveTextContent(label);
    }
  });

  it('moves the focus to the action once it started, as its button is off while it runs', async () => {
    let started = false;
    stubApi({
      [CLUSTER]: () => [200, cluster(three, started ? { action: action() } : {})],
      [ACTION('ilm2.example.com', 'drain')]: () => {
        started = true;
        return [202];
      },
    });
    renderPage();
    const dialog = await ask('ilm2.example.com', 'Drain', 'Drain ilm2.example.com?');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Drain' }));
    const box = await screen.findByLabelText('Node action');
    await waitFor(() => expect(box).toHaveFocus());
  });

  it('undrains a node in maintenance instead of draining it, and shows the maintenance state', async () => {
    const { sent } = stubApi({
      [CLUSTER]: [200, cluster([voting(1), voting(2, { maintenance: true }), voting(3)])],
      [ACTION('ilm2.example.com', 'undrain')]: [202],
    });
    renderPage();
    expect((await rowOf('ilm2.example.com')).getByText('Maintenance')).toBeInTheDocument();
    const row = await detailsOf('ilm2.example.com');
    expect(row.queryByRole('button', { name: 'Drain ilm2.example.com' })).not.toBeInTheDocument();
    await userEvent.click(row.getByRole('button', { name: 'Undrain ilm2.example.com' }));
    const dialog = screen.getByRole('dialog', { name: 'Undrain ilm2.example.com?' });
    await userEvent.click(within(dialog).getByRole('button', { name: 'Undrain' }));
    expect(sent[ACTION('ilm2.example.com', 'undrain')]).toEqual([{ confirm: true }]);
  });

  it('sends nothing when the confirmation is cancelled', async () => {
    const { sent } = stubApi({ [CLUSTER]: [200, cluster(three)] });
    renderPage();
    const dialog = await ask('ilm2.example.com', 'Reboot', 'Reboot ilm2.example.com?');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(Object.keys(sent)).toEqual([CLUSTER]);
  });

  it('closes the confirmation once it posts, so that its answer leaves the next confirmation open', async () => {
    let answer: (reply: readonly [number]) => void = () => undefined;
    stubApi({
      [CLUSTER]: [200, cluster(three)],
      [ACTION('ilm2.example.com', 'reboot')]: () => new Promise((resolve) => { answer = resolve; }),
    });
    renderPage();
    const dialog = await ask('ilm2.example.com', 'Reboot', 'Reboot ilm2.example.com?');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Reboot' }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    await ask('ilm3.example.com', 'Drain', 'Drain ilm3.example.com?');
    await act(async () => { answer([202]); });
    expect(screen.getByRole('dialog', { name: 'Drain ilm3.example.com?' })).toBeInTheDocument();
  });

  it('offers Replace only for a node that is not ready', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2, { ready: false, etcdHealthy: false }), voting(3)])] });
    renderPage();
    expect((await detailsOf('ilm2.example.com')).getByRole('button', { name: 'Replace ilm2.example.com' })).toBeInTheDocument();
    expect((await detailsOf('ilm1.example.com')).queryByRole('button', { name: 'Replace ilm1.example.com' })).not.toBeInTheDocument();
  });

  it('replaces a node that is down after a confirmation', async () => {
    const { sent } = stubApi({
      [CLUSTER]: [200, cluster([voting(1), voting(2, { ready: false }), voting(3), worker(4)])],
      [ACTION('ilm2.example.com', 'replace')]: [202],
    });
    renderPage();
    const dialog = await ask('ilm2.example.com', 'Replace', 'Replace ilm2.example.com?');
    expect(dialog).toHaveTextContent(/without reaching it/i);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Replace' }));
    expect(sent[ACTION('ilm2.example.com', 'replace')]).toEqual([{ confirm: true }]);
  });

  it('warns that the cluster is not fault tolerant when a removal leaves two voting nodes or fewer', async () => {
    stubApi({ [CLUSTER]: [200, cluster(three)] });
    renderPage();
    const dialog = await ask('ilm2.example.com', 'Remove', 'Remove ilm2.example.com?');
    expect(dialog).toHaveTextContent(/2 voting nodes left.*not be fault tolerant/i);
  });

  it('announces the interruption of ILM when a removal takes the cluster below three voting nodes', async () => {
    stubApi({ [CLUSTER]: [200, cluster([...three, worker(4)])] });
    renderPage();
    expect(await ask('ilm2.example.com', 'Remove', 'Remove ilm2.example.com?')).toHaveTextContent(/ILM is interrupted for a few minutes/i);
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(await ask('ilm4.example.com', 'Remove', 'Remove ilm4.example.com?')).not.toHaveTextContent(/interrupted/i);
  });

  it('announces no interruption for a removal that keeps three voting nodes or starts below three', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2), voting(3), voting(4)])] });
    const { unmount } = renderPage();
    expect(await ask('ilm2.example.com', 'Remove', 'Remove ilm2.example.com?')).not.toHaveTextContent(/interrupted/i);
    unmount();
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2)])] });
    renderPage();
    expect(await ask('ilm2.example.com', 'Remove', 'Remove ilm2.example.com?')).not.toHaveTextContent(/interrupted/i);
  });

  it('warns about the last voting node and not about a worker or a fourth voting node', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2), worker(3)])] });
    renderPage();
    expect(await ask('ilm2.example.com', 'Remove', 'Remove ilm2.example.com?')).toHaveTextContent(/1 voting node left.*not be fault tolerant/i);
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(await ask('ilm3.example.com', 'Remove', 'Remove ilm3.example.com?')).not.toHaveTextContent(/fault tolerant/i);
  });

  it('does not warn about fault tolerance with four voting nodes', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2), voting(3), voting(4)])] });
    renderPage();
    expect(await ask('ilm2.example.com', 'Remove', 'Remove ilm2.example.com?')).not.toHaveTextContent(/fault tolerant/i);
  });

  it.each([
    ['majority_at_risk', 'Node ilm2.example.com: x', /another voting node is down/i],
    ['node_action', 'x', /another action on a node is running/i],
    ['busy', 'x', /another long operation is running/i],
    ['address_changing', 'x', /address is changing/i],
    ['joining', 'x', /nodes are joining/i],
    ['node_up', 'x', /node is up/i],
    ['database_on_node', 'x', /only database instance.*restore a backup/i],
    ['replacement_pending', 'x', /replacement has not joined.*add it first/i],
    ['cbom_store_on_node', 'x', /CBOM store.*cannot move it.*take a backup and switch the CBOM repository to external storage/i],
    ['hsm_key_data_on_node', 'x', /key data of an nShield HSM profile.*remove the nShield profile first/i],
    ['talos_unavailable', 'x', /talos did not answer/i],
    ['unknown_node', 'x', /no longer in the cluster/i],
    ['not_bootstrapped', 'x', /not a cluster yet/i],
  ])('says in words why %s refuses an action', async (code, message, text) => {
    stubApi({ [CLUSTER]: [200, cluster(three)], [ACTION('ilm2.example.com', 'drain')]: [code === 'talos_unavailable' ? 503 : 409, { code, message }] });
    renderPage();
    const dialog = await ask('ilm2.example.com', 'Drain', 'Drain ilm2.example.com?');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Drain' }));
    expect(await screen.findByRole('alert')).toHaveTextContent(text);
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('shows the message of a refusal it has no text for, and a lost connection', async () => {
    const { mock } = stubApi({
      [CLUSTER]: [200, cluster(three)],
      [ACTION('ilm2.example.com', 'drain')]: [403, { code: 'forbidden', message: 'Not allowed.' }],
    });
    renderPage();
    const dialog = await ask('ilm2.example.com', 'Drain', 'Drain ilm2.example.com?');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Drain' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Not allowed.');
    mock.mockRejectedValue(new TypeError('down'));
    const again = await ask('ilm2.example.com', 'Drain', 'Drain ilm2.example.com?');
    await userEvent.click(within(again).getByRole('button', { name: 'Drain' }));
    expect(await screen.findByText(/appliance cannot be reached/i)).toBeInTheDocument();
  });

  it('shuts the cluster down after a confirmation', async () => {
    const { sent } = stubApi({ [CLUSTER]: [200, cluster(three)], [SHUTDOWN]: [202] });
    renderPage();
    await userEvent.click(await screen.findByRole('button', { name: 'Shut down cluster' }));
    const dialog = screen.getByRole('dialog', { name: 'Shut the cluster down?' });
    expect(dialog).toHaveTextContent(/workers first, then the voting nodes/i);
    expect(sent[SHUTDOWN]).toBeUndefined();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Shut down cluster' }));
    expect(sent[SHUTDOWN]).toEqual([{ confirm: true }]);
  });

  it('keeps the buttons of every node off while an action runs', async () => {
    stubApi({ [CLUSTER]: [200, cluster(three, { action: action() })] });
    renderPage();
    const row = await detailsOf('ilm1.example.com');
    expect(row.getByRole('button', { name: 'Reboot ilm1.example.com' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Shut down cluster' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Add node' })).toBeDisabled();
  });

  it('shows the running action with its node and step', async () => {
    stubApi({ [CLUSTER]: [200, cluster(three, { action: action({ action: 'remove', step: 'etcd' }) })] });
    renderPage();
    const box = await screen.findByLabelText('Node action');
    expect(box).toHaveTextContent('Removing ilm2.example.com: removing the etcd member…');
  });

  it('shows the cluster shutdown without a node', async () => {
    stubApi({ [CLUSTER]: [200, cluster(three, { action: { action: 'shutdownCluster', step: 'workers', startedAt: '2026-12-01T10:00:00Z' } })] });
    renderPage();
    expect(await screen.findByLabelText('Node action')).toHaveTextContent('Shutting down the cluster: shutting the workers down…');
  });

  it.each([
    ['majorityAtRisk', /another voting node went down/i],
    ['switchoverFailed', /database primary did not move/i],
    ['drainTimedOut', /pods were not evicted within 10 minutes.*stays cordoned/i],
    ['nodeUnreachable', /node did not answer/i],
    ['notReady', /did not get ready again/i],
    ['resetFailed', /could not be reset.*replace it/i],
    ['copiesFailed', /copies could not be moved/i],
    ['failed', /manager log has the details/i],
  ])('explains an action that failed with %s', async (failure, text) => {
    stubApi({ [CLUSTER]: [200, cluster(three, { action: action({ failure }) })] });
    renderPage();
    const box = await screen.findByLabelText('Node action');
    expect(within(box).getByRole('alert')).toHaveTextContent(/Draining ilm2\.example\.com failed while evicting the pods/);
    expect(box).toHaveTextContent(text);
  });

  it('says that a finished action is done', async () => {
    stubApi({ [CLUSTER]: [200, cluster(three, { action: action({ action: 'reboot', step: 'done' }) })] });
    renderPage();
    expect(await screen.findByLabelText('Node action')).toHaveTextContent('ilm2.example.com was restarted.');
  });

  it('keeps the page waiting for the manager while an action runs and the appliance does not answer', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let calls = 0;
    stubApi({
      [CLUSTER]: () => {
        calls++;
        return calls === 1 ? [200, cluster(three, { action: action({ step: 'reboot', action: 'reboot' }) })] : Promise.reject(new TypeError('offline'));
      },
    });
    renderPage();
    await screen.findByLabelText('Node action');
    await act(async () => { await vi.advanceTimersByTimeAsync(refreshMs); });
    expect(await screen.findByText(/the console is reconnecting/i)).toBeInTheDocument();
  });
});

describe('after a replace', () => {
  const replaced = (over: object = {}) => action({
    action: 'replace', node: 'ilm3.example.com', role: 'voting', address: '192.0.2.13/24', gateway: '192.0.2.1', tags: ['hsm', 'edge'],
    step: 'done', ...over,
  });
  const probe = {
    fingerprint: FINGERPRINT,
    info: {
      release: '1.4.0', arch: 'arm64', installed: false, cpus: 8, memoryBytes: 32 * 1024 ** 3, link: 'enp0s1',
      disks: [{ devPath: '/dev/vda', sizeBytes: 100 * 1024 ** 3, system: true, empty: true, data: true }],
      network: { hostName: 'new.example.com', address: '192.0.2.99/24', gateway: '192.0.2.254' },
    },
  };

  async function fillTo(dialog: HTMLElement) {
    await userEvent.type(within(dialog).getByLabelText('Setup address'), '192.0.2.50');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Reach the node' }));
    await userEvent.click(await within(dialog).findByLabelText(/the fingerprint matches/i));
    await userEvent.type(within(dialog).getByLabelText('Setup code'), 'ABCDE-FGHJK');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Continue' }));
  }

  it('offers Add node prefilled with the replaced node\'s host name, address, gateway and tags', async () => {
    stubApi({
      [CLUSTER]: [200, cluster([voting(1), voting(2)], { action: replaced(), replacing: 'ilm3.example.com' })],
      [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }],
      [PROBE]: [200, probe],
    });
    renderPage();
    const box = await screen.findByLabelText('Node action');
    expect(box).toHaveTextContent('ilm3.example.com was replaced');
    await userEvent.click(within(box).getByRole('button', { name: 'Add node' }));
    const dialog = screen.getByRole('dialog', { name: 'Add nodes' });
    await fillTo(dialog);
    expect(within(dialog).getByLabelText('Host name')).toHaveValue('ilm3.example.com');
    expect(within(dialog).getByLabelText('Static address')).toHaveValue('192.0.2.13/24');
    expect(within(dialog).getByLabelText('Gateway')).toHaveValue('192.0.2.1');
    expect(within(dialog).getByLabelText('Tags')).toHaveValue('hsm, edge');
  });

  it('keeps what the new node reports when the replaced one had no address, gateway or tags', async () => {
    stubApi({
      [CLUSTER]: [200, cluster([voting(1), voting(2)], { action: replaced({ address: undefined, gateway: undefined, tags: undefined }), replacing: 'ilm3.example.com' })],
      [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }],
      [PROBE]: [200, probe],
    });
    renderPage();
    await userEvent.click(within(await screen.findByLabelText('Node action')).getByRole('button', { name: 'Add node' }));
    const dialog = screen.getByRole('dialog', { name: 'Add nodes' });
    await fillTo(dialog);
    expect(within(dialog).getByLabelText('Host name')).toHaveValue('ilm3.example.com');
    expect(within(dialog).getByLabelText('Static address')).toHaveValue('192.0.2.99/24');
    expect(within(dialog).getByLabelText('Gateway')).toHaveValue('192.0.2.254');
    expect(within(dialog).getByLabelText('Tags')).toHaveValue('');
  });

  it('opens Add node from the page header without the replaced node\'s details', async () => {
    stubApi({
      [CLUSTER]: [200, cluster([voting(1), voting(2)], { action: replaced(), replacing: 'ilm3.example.com' })],
      [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }],
      [PROBE]: [200, probe],
    });
    renderPage();
    await screen.findByLabelText('Node action');
    const header = screen.getAllByRole('button', { name: 'Add node' }).find((b) => !screen.getByLabelText('Node action').contains(b));
    if (!header) throw new Error('no Add node in the header');
    await userEvent.click(header);
    const dialog = screen.getByRole('dialog', { name: 'Add nodes' });
    await fillTo(dialog);
    expect(within(dialog).getByLabelText('Host name')).toHaveValue('new.example.com');
    expect(within(dialog).getByLabelText('Tags')).toHaveValue('');
  });

  it('offers no Add node after replacing an etcd member or Kubernetes node that was no node of the cluster', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2)], { action: replaced({ stray: true, role: undefined, address: undefined, tags: undefined }) })] });
    renderPage();
    const box = await screen.findByLabelText('Node action');
    expect(within(box).queryByRole('button', { name: 'Add node' })).not.toBeInTheDocument();
  });

  it('stops offering it once the node is back in the cluster', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2), voting(3)], { action: replaced() })] });
    renderPage();
    const box = await screen.findByLabelText('Node action');
    expect(within(box).queryByRole('button', { name: 'Add node' })).not.toBeInTheDocument();
  });

  it('stops offering it once a replacement joined under another host name', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2), voting(4)], { action: replaced() })] });
    renderPage();
    const box = await screen.findByLabelText('Node action');
    expect(within(box).queryByRole('button', { name: 'Add node' })).not.toBeInTheDocument();
  });

  it('offers it after replacing a worker, which no replacement awaits', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2)], { action: replaced({ role: 'worker' }) })] });
    renderPage();
    const box = await screen.findByLabelText('Node action');
    expect(within(box).getByRole('button', { name: 'Add node' })).toBeInTheDocument();
  });

  it('offers it although an earlier addition of the replaced node is done', async () => {
    const join = { nodes: [{ hostName: 'ilm3.example.com', setupAddress: '192.0.2.50', step: 'done' }], startedAt: '2026-11-30T09:00:00Z' };
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2)], { action: replaced(), join, replacing: 'ilm3.example.com' })] });
    renderPage();
    const box = await screen.findByLabelText('Node action');
    expect(within(box).getByRole('button', { name: 'Add node' })).toBeInTheDocument();
  });

  it('opens Add node by itself when it sees the replace finish', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let calls = 0;
    stubApi({
      [CLUSTER]: () => {
        calls++;
        return [200, cluster([voting(1), voting(2)], { action: replaced(calls === 1 ? { step: 'node' } : {}), replacing: 'ilm3.example.com' })];
      },
    });
    renderPage();
    expect(await screen.findByText(/deleting the Kubernetes node/i)).toBeInTheDocument();
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    await act(async () => { await vi.advanceTimersByTimeAsync(refreshMs); });
    expect(await screen.findByRole('dialog', { name: 'Add nodes' })).toBeInTheDocument();
  });

  it('opens Add node by itself after a replace submitted on the page that finished before the page read it again', async () => {
    let started = false;
    stubApi({
      [CLUSTER]: () => [200, started
        ? cluster([voting(1), voting(2)], { action: replaced(), replacing: 'ilm3.example.com' })
        : cluster([voting(1), voting(2), voting(3, { ready: false })])],
      [ACTION('ilm3.example.com', 'replace')]: () => {
        started = true;
        return [202];
      },
    });
    renderPage();
    const dialog = await ask('ilm3.example.com', 'Replace', 'Replace ilm3.example.com?');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Replace' }));
    expect(await screen.findByRole('dialog', { name: 'Add nodes' })).toBeInTheDocument();
  });

  it('does not open Add node for a replace that was already done when the page loaded', async () => {
    stubApi({ [CLUSTER]: [200, cluster([voting(1), voting(2)], { action: replaced(), replacing: 'ilm3.example.com' })] });
    renderPage();
    await screen.findByLabelText('Node action');
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });
});

describe('node tags', () => {
  const TAGS = (node: string) => `PUT /appliance/api/v1/cluster/nodes/${node}/tags`;

  it('edits the tags of a node', async () => {
    let saved = false;
    const { sent } = stubApi({
      [CLUSTER]: () => [200, cluster([voting(1), voting(2, { tags: saved ? ['hsm', 'edge'] : ['hsm', 'usb'] }), voting(3)])],
      [TAGS('ilm2.example.com')]: () => {
        saved = true;
        return [202];
      },
    });
    renderPage();
    const row = await detailsOf('ilm2.example.com');
    expect(row.getByText('hsm, usb')).toBeInTheDocument();
    await userEvent.click(row.getByRole('button', { name: 'Edit the tags of ilm2.example.com' }));
    const dialog = screen.getByRole('dialog', { name: 'Tags of ilm2.example.com' });
    const field = within(dialog).getByLabelText('Tags');
    expect(field).toHaveValue('hsm, usb');
    await userEvent.clear(field);
    await userEvent.type(field, 'hsm, edge');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(sent[TAGS('ilm2.example.com')]).toEqual([{ tags: ['hsm', 'edge'] }]);
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(await (await detailsOf('ilm2.example.com')).findByText('hsm, edge')).toBeInTheDocument();
  });

  it('asks to confirm that the change loses the keys of SoftHSM test tokens', async () => {
    const message = 'Confirm that these SoftHSM test tokens move off the node if they run on it, which deletes every key on them: soft-1.';
    const { sent } = stubApi({
      [CLUSTER]: [200, cluster([voting(1), voting(2, { tags: ['hsm'] }), voting(3)])],
      [TAGS('ilm2.example.com')]: (body) => ((body as { confirmHsmKeyLoss?: boolean }).confirmHsmKeyLoss
        ? [202]
        : [400, { code: 'invalid', field: 'confirmHsmKeyLoss', message }]),
    });
    renderPage();
    await userEvent.click((await detailsOf('ilm2.example.com')).getByRole('button', { name: 'Edit the tags of ilm2.example.com' }));
    const dialog = screen.getByRole('dialog', { name: 'Tags of ilm2.example.com' });
    await userEvent.clear(within(dialog).getByLabelText('Tags'));
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(await within(dialog).findByText(/soft-1/)).toBeInTheDocument();
    const save = within(dialog).getByRole('button', { name: 'Save' });
    expect(save).toBeDisabled();
    await userEvent.click(within(dialog).getByLabelText(/delete the test tokens' keys/i));
    await userEvent.click(save);
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(sent[TAGS('ilm2.example.com')]).toEqual([{ tags: [] }, { tags: [], confirmHsmKeyLoss: true }]);
  });

  it('drops the key-loss acknowledgement once the tags change', async () => {
    const { sent } = stubApi({
      [CLUSTER]: [200, cluster([voting(1), voting(2, { tags: ['hsm', 'edge'] }), voting(3)])],
      [TAGS('ilm2.example.com')]: [400, { code: 'invalid', field: 'confirmHsmKeyLoss', message: 'Confirm the key loss: soft-1.' }],
    });
    renderPage();
    await userEvent.click((await detailsOf('ilm2.example.com')).getByRole('button', { name: 'Edit the tags of ilm2.example.com' }));
    const dialog = screen.getByRole('dialog', { name: 'Tags of ilm2.example.com' });
    const field = within(dialog).getByLabelText('Tags');
    await userEvent.clear(field);
    await userEvent.type(field, 'edge');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    await userEvent.click(await within(dialog).findByLabelText(/delete the test tokens' keys/i));
    await userEvent.clear(field);
    expect(within(dialog).queryByText(/soft-1/)).not.toBeInTheDocument();
    expect(within(dialog).queryByLabelText(/delete the test tokens' keys/i)).not.toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(sent[TAGS('ilm2.example.com')]).toEqual([{ tags: ['edge'] }, { tags: [] }]);
  });

  it('cannot be cancelled while its save is pending, so that its answer cannot close another dialog', async () => {
    let answer: (reply: readonly [number]) => void = () => undefined;
    stubApi({
      [CLUSTER]: [200, cluster(three)],
      [TAGS('ilm2.example.com')]: () => new Promise((resolve) => { answer = resolve; }),
    });
    renderPage();
    await userEvent.click((await detailsOf('ilm2.example.com')).getByRole('button', { name: 'Edit the tags of ilm2.example.com' }));
    const dialog = screen.getByRole('dialog', { name: 'Tags of ilm2.example.com' });
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(within(dialog).getByRole('button', { name: 'Cancel' })).toBeDisabled();
    await userEvent.keyboard('{Escape}');
    expect(screen.getByRole('dialog', { name: 'Tags of ilm2.example.com' })).toBeInTheDocument();
    await act(async () => { answer([200]); });
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it('keeps the dialog open with the refusal, and closes it on Cancel without saving', async () => {
    const { sent, mock } = stubApi({
      [CLUSTER]: [200, cluster(three)],
      [TAGS('ilm1.example.com')]: [400, { code: 'invalid', field: 'tags', message: 'Enter up to 8 tags of lowercase letters, digits and dashes.' }],
    });
    renderPage();
    await userEvent.click((await detailsOf('ilm1.example.com')).getByRole('button', { name: 'Edit the tags of ilm1.example.com' }));
    const dialog = screen.getByRole('dialog', { name: 'Tags of ilm1.example.com' });
    await userEvent.type(within(dialog).getByLabelText('Tags'), 'HSM');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(await within(dialog).findByText(/up to 8 tags/i)).toBeInTheDocument();
    mock.mockRejectedValue(new TypeError('down'));
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save' }));
    expect(await within(dialog).findByText(/appliance cannot be reached/i)).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(sent[TAGS('ilm1.example.com')]).toHaveLength(1);
  });
});
