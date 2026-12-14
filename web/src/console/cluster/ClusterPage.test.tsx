import { act, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { RequireSession, SessionProvider } from '../../session';
import { stubApi } from '../../setup/test-utils';
import { SignInPage } from '../../signin/SignInPage';
import { ClusterPage } from './ClusterPage';
import { refreshMs } from './useCluster';

const CLUSTER = 'GET /appliance/api/v1/cluster';
const FINGERPRINT_READ = 'POST /appliance/api/v1/cluster/nodes/fingerprint';
const PROBE = 'POST /appliance/api/v1/cluster/nodes/probe';
const ADD = 'POST /appliance/api/v1/cluster/nodes';
const ADDRESS = 'PUT /appliance/api/v1/cluster/address';
const GB = 1024 ** 3;
const FINGERPRINT = 'AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89';

const first = {
  hostName: 'ilm1.example.com', role: 'voting', address: '192.0.2.11', ready: true, etcdHealthy: true, talos: 'v1.14.5',
  kubernetes: 'v1.37.1', cpus: 8, memoryBytes: 32 * GB, dataVolume: { sizeBytes: 200 * GB, freeBytes: 150 * GB, lowSpace: false },
  tags: ['hsm'], copyBehind: false, configPending: false,
};
const second = {
  ...first, hostName: 'ilm2.example.com', address: '192.0.2.12', ready: false, etcdHealthy: false, tags: [], copyBehind: true,
  configPending: true, dataVolume: undefined,
};
const doneAddress = { address: { virtual: '192.0.2.100', console: '192.0.2.101' }, step: 'done', startedAt: '2026-11-30T10:00:00Z' };

function cluster(over: object = {}) {
  return {
    address: { virtual: '192.0.2.100', console: '192.0.2.101' }, holder: 'ilm1.example.com', consoleHolder: 'ilm2.example.com', addressChange: doneAddress,
    leader: 'ilm1.example.com', databasePrimary: 'ilm2.example.com', nodes: [first], ...over,
  };
}

const probe = {
  fingerprint: FINGERPRINT,
  info: {
    release: '1.4.0', arch: 'arm64', installed: false, cpus: 4, memoryBytes: 16 * GB, link: 'enp0s1',
    disks: [{ devPath: '/dev/vda', sizeBytes: 100 * GB, system: true, empty: true, data: true }],
    network: { hostName: 'ilm2.example.com', address: '192.0.2.12/24', gateway: '192.0.2.1' },
  },
};

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function renderPage() {
  return render(<MemoryRouter><ClusterPage /></MemoryRouter>);
}

async function openDialog() {
  await userEvent.click(await screen.findByRole('button', { name: 'Add node' }));
  return screen.getByRole('dialog', { name: 'Add nodes' });
}

async function reach(dialog: HTMLElement, address = '192.0.2.50') {
  await userEvent.type(within(dialog).getByLabelText('Setup address'), address);
  await userEvent.click(within(dialog).getByRole('button', { name: 'Reach the node' }));
}

async function confirmFingerprint(dialog: HTMLElement) {
  await userEvent.click(await within(dialog).findByLabelText(/the fingerprint matches/i));
  await userEvent.type(within(dialog).getByLabelText('Setup code'), 'ABCDE-FGHJK');
  await userEvent.click(within(dialog).getByRole('button', { name: 'Continue' }));
}

/** Opens the details of a node, if closed, and returns its details row. */
async function detailsOf(host: string) {
  const toggle = await screen.findByRole('button', { name: (name) => name === `Show details of ${host}` || name === `Hide details of ${host}` });
  if (toggle.getAttribute('aria-expanded') === 'false') await userEvent.click(toggle);
  const details = document.getElementById(toggle.getAttribute('aria-controls') ?? '');
  if (!details) throw new Error(`no details for ${host}`);
  return within(details);
}

describe('ClusterPage', () => {
  it('lists every node with its role, status, free space and markers', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [first, second] })] });
    renderPage();
    const rows = await screen.findAllByRole('row');
    expect(rows).toHaveLength(3);
    const one = within(rows[1]);
    expect(one.getByText('ilm1.example.com')).toBeInTheDocument();
    expect(one.getByText('192.0.2.11')).toBeInTheDocument();
    expect(rows[1]).toHaveTextContent(/voting/i);
    expect(rows[1]).toHaveTextContent('Ready');
    expect(rows[1]).toHaveTextContent('150.0 GB free of 200.0 GB');
    expect(rows[1]).toHaveTextContent('Virtual address');
    expect(rows[1]).toHaveTextContent('Manager leader');
    expect(rows[1]).not.toHaveTextContent('Database primary');
    expect(rows[2]).toHaveTextContent('Database primary');
    expect(rows[2]).toHaveTextContent('Not ready');
    expect(rows[2]).toHaveTextContent('etcd not healthy');
    expect(rows[2]).toHaveTextContent('Copies behind');
    expect(rows[2]).toHaveTextContent('Configuration pending');
    expect(rows[2]).toHaveTextContent('Unknown');
  });

  it('shows five columns and does not force the table wider than the page', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [first] })] });
    const { container } = renderPage();
    const headers = await screen.findAllByRole('columnheader');
    expect(headers.map((h) => h.textContent)).toEqual(['Node', 'Role', 'Status', 'Data volume', 'Details']);
    expect(container.querySelector('[class*="min-w-[1180px]"]')).toBeNull();
  });

  it('scrolls the table by itself on a narrow screen', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [first] })] });
    renderPage();
    const table = await screen.findByRole('table');
    expect(table.parentElement).toHaveClass('overflow-x-auto');
  });

  it('keeps the details closed until they are opened', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [first] })] });
    renderPage();
    const toggle = await screen.findByRole('button', { name: 'Show details of ilm1.example.com' });
    expect(toggle).toHaveAttribute('aria-expanded', 'false');
    expect(screen.queryByText('Talos v1.14.5')).not.toBeInTheDocument();
    expect(screen.queryByText('hsm')).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Reboot ilm1.example.com' })).not.toBeInTheDocument();
    await userEvent.click(toggle);
    expect(toggle).toHaveAttribute('aria-expanded', 'true');
    expect(toggle).toHaveAccessibleName('Hide details of ilm1.example.com');
    const details = within(document.getElementById(toggle.getAttribute('aria-controls') ?? '') as HTMLElement);
    expect(details.getByText('Talos v1.14.5')).toBeInTheDocument();
    expect(details.getByText('Kubernetes v1.37.1')).toBeInTheDocument();
    expect(details.getByText('8 CPUs')).toBeInTheDocument();
    expect(details.getByText('32.0 GB')).toBeInTheDocument();
    expect(details.getByText('hsm')).toBeInTheDocument();
    expect(details.getByRole('button', { name: 'Edit the tags of ilm1.example.com' })).toBeInTheDocument();
    expect(details.getByRole('button', { name: 'Reboot ilm1.example.com' })).toBeInTheDocument();
    await userEvent.click(toggle);
    expect(screen.queryByText('Talos v1.14.5')).not.toBeInTheDocument();
  });

  it('flags a security problem in the status without opening the details', async () => {
    const capable = { ...first, hostName: 'ilm1.example.com', secureBoot: 'disabled', pcrKeyFingerprint: 'AB:CD' };
    const nodeKey = { ...first, hostName: 'ilm2.example.com', encryption: 'node-key' };
    const none = { ...first, hostName: 'ilm3.example.com', encryption: 'none' };
    const fine = { ...first, hostName: 'ilm4.example.com', secureBoot: 'enabled', encryption: 'tpm' };
    const plain = { ...first, hostName: 'ilm5.example.com', secureBoot: 'disabled' };
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [capable, nodeKey, none, fine, plain] })] });
    renderPage();
    const rows = await screen.findAllByRole('row');
    expect(rows[1]).toHaveTextContent('Secure Boot disabled');
    expect(rows[2]).toHaveTextContent('Volumes protected by a node key');
    expect(rows[3]).toHaveTextContent('Unencrypted');
    for (const row of [rows[4], rows[5]]) {
      expect(row).not.toHaveTextContent(/Secure Boot disabled|node key|Unencrypted/);
    }
  });

  it('shows Secure Boot per node and flags one that does not enforce it', async () => {
    const disabled = { ...first, hostName: 'ilm2.example.com', secureBoot: 'disabled' };
    const unreadable = { ...first, hostName: 'ilm3.example.com', secureBoot: undefined };
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [{ ...first, secureBoot: 'enabled' }, disabled, unreadable] })] });
    renderPage();
    const one = await detailsOf('ilm1.example.com');
    const two = await detailsOf('ilm2.example.com');
    const three = await detailsOf('ilm3.example.com');
    expect(one.getByText('Enabled')).toBeInTheDocument();
    expect(two.getByText('Disabled')).toBeInTheDocument();
    expect(two.getByText(/Secure Boot is not enforced on this node/i)).toBeInTheDocument();
    expect(three.queryByText('Enabled')).not.toBeInTheDocument();
    expect(three.getAllByText('Unknown').length).toBeGreaterThan(0);
    expect(one.queryByText(/Secure Boot is not enforced on this node/i)).not.toBeInTheDocument();
  });

  it('warns that a Secure Boot-capable image runs with Secure Boot disabled on a node that booted one', async () => {
    const warning = /Secure Boot-capable image running with Secure Boot disabled/i;
    const neutral = /Secure Boot is not enforced on this node/i;
    const nodes = [
      { ...first, hostName: 'ilm1.example.com', secureBoot: 'disabled', pcrKeyFingerprint: 'AB:CD' },
      { ...first, hostName: 'ilm2.example.com', secureBoot: 'disabled' },
      { ...first, hostName: 'ilm3.example.com', secureBoot: 'enabled', pcrKeyFingerprint: 'AB:CD' },
      { ...first, hostName: 'ilm4.example.com', secureBoot: 'unknown', pcrKeyFingerprint: 'AB:CD' },
    ];
    stubApi({ [CLUSTER]: [200, cluster({ nodes })] });
    renderPage();
    const [one, two, three, four] = [await detailsOf('ilm1.example.com'), await detailsOf('ilm2.example.com'), await detailsOf('ilm3.example.com'), await detailsOf('ilm4.example.com')];
    expect(one.getByText(warning)).toBeInTheDocument();
    expect(one.queryByText(neutral)).not.toBeInTheDocument();
    expect(two.getByText(neutral)).toBeInTheDocument();
    expect(two.queryByText(warning)).not.toBeInTheDocument();
    expect(three.getByText('Enabled')).toBeInTheDocument();
    expect(three.queryByText(warning)).not.toBeInTheDocument();
    expect(four.getAllByText('Unknown').length).toBeGreaterThan(0);
    expect(four.queryByText(warning)).not.toBeInTheDocument();
  });

  it('shows how each node encrypts its volumes and flags one that a copy of its disk opens', async () => {
    const nodeKey = { ...first, hostName: 'ilm2.example.com', encryption: 'node-key' };
    const none = { ...first, hostName: 'ilm3.example.com', encryption: 'none' };
    const unreadable = { ...first, hostName: 'ilm4.example.com', encryption: undefined };
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [{ ...first, encryption: 'tpm' }, nodeKey, none, unreadable] })] });
    renderPage();
    const [one, two, three, four] = [await detailsOf('ilm1.example.com'), await detailsOf('ilm2.example.com'), await detailsOf('ilm3.example.com'), await detailsOf('ilm4.example.com')];
    expect(one.getByText('TPM')).toBeInTheDocument();
    expect(one.queryByText(/disk not protected against theft of the virtual disk/i)).not.toBeInTheDocument();
    expect(two.getByText('Node key')).toBeInTheDocument();
    expect(two.getByText('disk not protected against theft of the virtual disk')).toBeInTheDocument();
    expect(three.getByText('Unencrypted')).toBeInTheDocument();
    expect(four.queryByText('TPM')).not.toBeInTheDocument();
    expect(four.queryByText('Unencrypted')).not.toBeInTheDocument();
  });

  it('warns while the cluster has two voting nodes', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [first, { ...second, ready: true, etcdHealthy: true, copyBehind: false, configPending: false }] })] });
    renderPage();
    expect(await screen.findByText(/two voting nodes: losing either one stops the cluster/i)).toBeInTheDocument();
  });

  it('does not warn about two voting nodes with one, or two and a worker', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ nodes: [first, { ...second, role: 'worker' }] })] });
    renderPage();
    await screen.findAllByRole('row');
    expect(screen.queryByText(/two voting nodes/i)).not.toBeInTheDocument();
  });

  it('shows what keeps the cluster from being healthy', async () => {
    stubApi({
      [CLUSTER]: [200, cluster({
        nodes: [first, second],
        health: { type: 'ClusterHealthy', status: 'False', reason: 'nodeDown', message: 'not ready: ilm2.example.com' },
      })],
    });
    renderPage();
    const banner = await screen.findByText(/the cluster is not healthy/i);
    expect(banner.closest('output')).toHaveTextContent(/not ready: ilm2\.example\.com/i);
    expect(banner.closest('output')).toHaveTextContent(/copies behind: ilm2\.example\.com/i);
  });

  it('asks for the recovery kit to be issued again', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ kitReissueRecommended: true })] });
    renderPage();
    expect(await screen.findByText(/issue the recovery kit again/i)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /open the recovery kit page/i })).toHaveAttribute('href', '/recovery-kit');
  });

  it('adds a node: probe, confirm the fingerprint, enter its details, and shows the progress', async () => {
    let joined = false;
    const { sent } = stubApi({
      [CLUSTER]: () => [200, cluster(joined ? {
        join: { startedAt: '2026-11-30T10:00:00Z', nodes: [{ hostName: 'ilm2.example.com', setupAddress: '192.0.2.50', role: 'voting', step: 'install' }] },
      } : {})],
      [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }],
      [PROBE]: [200, probe],
      [ADD]: () => {
        joined = true;
        return [202];
      },
    });
    renderPage();
    const dialog = await openDialog();
    await reach(dialog);
    expect(await within(dialog).findByText(FINGERPRINT)).toBeInTheDocument();
    expect(sent[FINGERPRINT_READ]).toEqual([{ address: '192.0.2.50' }]);
    expect(sent[PROBE]).toBeUndefined();
    await confirmFingerprint(dialog);
    expect(sent[PROBE]).toEqual([{ address: '192.0.2.50', code: 'ABCDE-FGHJK', fingerprint: FINGERPRINT }]);
    expect(dialog).toHaveTextContent(/1\.4\.0 for arm64, running from the iso/i);
    expect(within(dialog).getByLabelText('Host name')).toHaveValue('ilm2.example.com');
    expect(within(dialog).getByLabelText('Static address')).toHaveValue('192.0.2.12/24');
    expect(within(dialog).getByLabelText('Gateway')).toHaveValue('192.0.2.1');
    expect(dialog).toHaveTextContent(/joins as the second voting node/i);
    expect(dialog).toHaveTextContent(/losing either stops the cluster/i);
    await userEvent.type(within(dialog).getByLabelText('Tags'), 'hsm, edge');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Add 1 node' }));
    expect(sent[ADD]).toEqual([{ nodes: [{
      address: '192.0.2.50', code: 'ABCDE-FGHJK', fingerprint: FINGERPRINT, hostName: 'ilm2.example.com',
      staticAddress: '192.0.2.12/24', gateway: '192.0.2.1', tags: ['hsm', 'edge'],
    }] }]);
    expect(await within(dialog).findByText(/ilm2\.example\.com/)).toBeInTheDocument();
    expect(await within(dialog).findByText(/installing/i)).toBeInTheDocument();
  });

  it('shows the progress of a node whose host name was entered in capitals', async () => {
    let joined = false;
    stubApi({
      [CLUSTER]: () => [200, cluster(joined ? {
        join: { startedAt: '2026-11-30T10:00:00Z', nodes: [{ hostName: 'ilm2.example.com', setupAddress: '192.0.2.50', role: 'voting', step: 'install' }] },
      } : {})],
      [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }],
      [PROBE]: [200, probe],
      [ADD]: () => {
        joined = true;
        return [202];
      },
    });
    renderPage();
    const dialog = await openDialog();
    await reach(dialog);
    await confirmFingerprint(dialog);
    await userEvent.clear(within(dialog).getByLabelText('Host name'));
    await userEvent.type(within(dialog).getByLabelText('Host name'), 'ILM2.Example.com');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Add 1 node' }));
    expect(await within(dialog).findByText(/installing/i)).toBeInTheDocument();
  });

  it('requires the fingerprint to be confirmed and the setup code entered before the code is sent', async () => {
    const { sent } = stubApi({ [CLUSTER]: [200, cluster()], [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }], [PROBE]: [200, probe] });
    renderPage();
    const dialog = await openDialog();
    await reach(dialog);
    await within(dialog).findByText(FINGERPRINT);
    expect(dialog).toHaveTextContent(/compare it with the fingerprint the node's console shows/i);
    const next = within(dialog).getByRole('button', { name: 'Continue' });
    await userEvent.type(within(dialog).getByLabelText('Setup code'), 'ABCDE-FGHJK');
    expect(next).toBeDisabled();
    await userEvent.click(within(dialog).getByLabelText(/the fingerprint matches/i));
    expect(next).toBeEnabled();
    expect(sent[PROBE]).toBeUndefined();
  });

  it('adds several nodes in one dialog, the third voting node with the interruption of ILM', async () => {
    const { sent } = stubApi({
      [CLUSTER]: [200, cluster()],
      [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }],
      [PROBE]: (body) => [200, { ...probe, info: { ...probe.info, network: { hostName: (body as { address: string }).address === '192.0.2.50' ? 'ilm2.example.com' : 'ilm3.example.com' } } }],
      [ADD]: [202],
    });
    renderPage();
    const dialog = await openDialog();
    await reach(dialog);
    await confirmFingerprint(dialog);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Add another node' }));
    expect(dialog).toHaveTextContent('ilm2.example.com');
    await reach(dialog, '192.0.2.51');
    await confirmFingerprint(dialog);
    expect(within(dialog).getByLabelText('Host name')).toHaveValue('ilm3.example.com');
    expect(dialog).toHaveTextContent(/joins as the third voting node/i);
    expect(dialog).toHaveTextContent(/interrupts ILM for about a minute/i);
    await userEvent.click(within(dialog).getByRole('button', { name: 'Add 2 nodes' }));
    const [body] = sent[ADD] as { nodes: { hostName: string; address: string }[] }[];
    expect(body.nodes.map((n) => [n.hostName, n.address])).toEqual([['ilm2.example.com', '192.0.2.50'], ['ilm3.example.com', '192.0.2.51']]);
  });

  it('shows the new node\'s size beside the smallest voting node\'s and warns when it is smaller', async () => {
    stubApi({ [CLUSTER]: [200, cluster()], [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }], [PROBE]: [200, probe] });
    renderPage();
    const dialog = await openDialog();
    await reach(dialog);
    await confirmFingerprint(dialog);
    expect(await within(dialog).findByText(/smaller than the smallest voting node/i)).toBeInTheDocument();
    expect(dialog).toHaveTextContent('4 CPUs, 16.0 GB memory, 100.0 GB data disk');
    expect(dialog).toHaveTextContent('8 CPUs, 32.0 GB memory, 200.0 GB data volume');
  });

  it('tells which release to boot a new node from before asking for its setup address', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ release: '1.4.0' })] });
    renderPage();
    const dialog = await openDialog();
    expect(dialog).toHaveTextContent(/boot a fresh appliance on the same network from release 1\.4\.0 \(iso or disk image\)/i);
  });

  it('asks for the setup address without a release when the cluster reports none', async () => {
    stubApi({ [CLUSTER]: [200, cluster()] });
    renderPage();
    const dialog = await openDialog();
    expect(dialog).toHaveTextContent(/boot a fresh appliance on the same network\. its console shows/i);
  });

  it('names the release to boot when a node of another release failed to join', async () => {
    stubApi({
      [CLUSTER]: [200, cluster({
        release: '1.4.0',
        join: { startedAt: '2026-11-30T10:00:00Z', nodes: [{ hostName: 'ilm2.example.com', setupAddress: '192.0.2.50', role: 'voting', step: 'configure', failure: 'releaseMismatch' }] },
      })],
    });
    renderPage();
    const progress = await screen.findByRole('region', { name: 'Adding nodes' });
    expect(progress).toHaveTextContent(/boot it from the iso of release 1\.4\.0/i);
  });

  it('shows the refusal of a fingerprint read, a probe and an addition', async () => {
    let reads = 0;
    let probes = 0;
    stubApi({
      [CLUSTER]: [200, cluster()],
      [FINGERPRINT_READ]: () => (++reads === 1 ? [409, { code: 'node_not_fresh', message: 'The node is not waiting in setup; reset or reinstall it, then try again.' }] : [200, { fingerprint: FINGERPRINT }]),
      [PROBE]: () => (++probes === 1 ? [400, { code: 'invalid_code', message: 'The setup code is not valid; take it from the node\'s console.', field: 'code' }] : [200, probe]),
      [ADD]: [409, { code: 'release_mismatch', message: 'Node ilm2.example.com: The node runs another release; boot it from the ISO of the cluster\'s release.' }],
    });
    renderPage();
    const dialog = await openDialog();
    await reach(dialog);
    expect(await within(dialog).findByText(/not waiting in setup/i)).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Reach the node' }));
    await confirmFingerprint(dialog);
    expect(await within(dialog).findByText(/the setup code is not valid/i)).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Continue' }));
    await userEvent.click(within(dialog).getByRole('button', { name: 'Add 1 node' }));
    expect(await within(dialog).findByText(/runs another release; boot it from the iso/i)).toBeInTheDocument();
  });

  it('shows the refusal of a node of another architecture on the confirm step', async () => {
    stubApi({
      [CLUSTER]: [200, cluster()],
      [FINGERPRINT_READ]: [200, { fingerprint: FINGERPRINT }],
      [PROBE]: [409, { code: 'arch_mismatch', message: 'The node runs on another CPU architecture than the cluster; add a node of architecture arm64.' }],
    });
    renderPage();
    const dialog = await openDialog();
    await reach(dialog);
    await confirmFingerprint(dialog);
    expect(await within(dialog).findByText(/another cpu architecture than the cluster; add a node of architecture arm64/i)).toBeInTheDocument();
    expect(within(dialog).queryByLabelText('Host name')).not.toBeInTheDocument();
  });

  it('sends the administrator to the cluster address before a node can be added', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ address: undefined, addressChange: undefined, holder: undefined })] });
    renderPage();
    const dialog = await openDialog();
    expect(dialog).toHaveTextContent(/set the cluster address before adding nodes/i);
    expect(within(dialog).queryByLabelText('Setup address')).not.toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Set the cluster address' }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    expect(screen.getByLabelText('Virtual address')).toHaveFocus();
  });

  it('explains a node that failed to join', async () => {
    stubApi({
      [CLUSTER]: [200, cluster({
        join: {
          startedAt: '2026-11-30T10:00:00Z', nodes: [
            { hostName: 'ilm2.example.com', setupAddress: '192.0.2.50', role: 'voting', step: 'done' },
            { hostName: 'ilm3.example.com', setupAddress: '192.0.2.51', role: 'voting', step: 'install', failure: 'joinTimedOut' },
          ],
        },
      })],
    });
    renderPage();
    const progress = await screen.findByRole('region', { name: 'Adding nodes' });
    expect(progress).toHaveTextContent(/ilm2\.example\.com.*joined/i);
    expect(progress).toHaveTextContent(/ilm3\.example\.com.*did not join in time.*reset/i);
  });

  it('sets the cluster address and shows the change', async () => {
    let changed = false;
    const { sent } = stubApi({
      [CLUSTER]: () => [200, cluster(changed
        ? { address: { virtual: '192.0.2.100' }, addressChange: { ...doneAddress, step: 'endpoint' }, holder: undefined }
        : { address: undefined, addressChange: undefined, holder: undefined })],
      [ADDRESS]: () => {
        changed = true;
        return [202];
      },
    });
    renderPage();
    await userEvent.type(await screen.findByLabelText('Virtual address'), '192.0.2.100');
    await userEvent.type(screen.getByLabelText('Console address'), '192.0.2.101');
    await userEvent.click(screen.getByRole('button', { name: 'Set the cluster address' }));
    expect(sent[ADDRESS]).toEqual([{ virtual: '192.0.2.100', console: '192.0.2.101' }]);
    expect(await screen.findByText(/setting the cluster address to 192\.0\.2\.100/i)).toHaveTextContent(/restarts the api servers/i);
  });

  it('sets an external name and shows a refused address at its field', async () => {
    const { sent } = stubApi({
      [CLUSTER]: [200, cluster({ address: undefined, addressChange: undefined, holder: undefined })],
      [ADDRESS]: [400, { code: 'invalid_request', message: 'Enter the address of the external name as an IPv4 address.', field: 'externalAddress' }],
    });
    renderPage();
    await userEvent.click(await screen.findByLabelText(/external name/i, { selector: 'input[type=radio]' }));
    await userEvent.type(screen.getByLabelText('External name'), 'cluster.example.com');
    await userEvent.type(screen.getByLabelText(/address of the external name/i), 'x');
    await userEvent.click(screen.getByRole('button', { name: 'Set the cluster address' }));
    expect(sent[ADDRESS]).toEqual([{ external: 'cluster.example.com', externalAddress: 'x' }]);
    expect(await screen.findByText(/as an ipv4 address/i)).toBeInTheDocument();
  });

  it('shows a missing external name at its field', async () => {
    stubApi({
      [CLUSTER]: [200, cluster({ address: undefined, addressChange: undefined, holder: undefined })],
      [ADDRESS]: [400, { code: 'invalid_request', message: 'Enter a virtual address or an external name.', field: 'virtual' }],
    });
    renderPage();
    await userEvent.click(await screen.findByLabelText(/external name/i, { selector: 'input[type=radio]' }));
    await userEvent.click(screen.getByRole('button', { name: 'Set the cluster address' }));
    expect(await screen.findByLabelText('External name')).toHaveAccessibleDescription(/enter a virtual address or an external name/i);
  });

  it('shows the cluster and console addresses in use, their holders and where DNS should point', async () => {
    stubApi({ [CLUSTER]: [200, cluster()] });
    renderPage();
    const card = await screen.findByRole('region', { name: 'Cluster address' });
    expect(card).toHaveTextContent(/192\.0\.2\.100, a virtual address, held by ilm1\.example\.com/i);
    expect(card).toHaveTextContent(/console .*192\.0\.2\.101, held by ilm2\.example\.com/i);
    expect(card).toHaveTextContent(/point ilm's host name at 192\.0\.2\.100 and the console's own host name at 192\.0\.2\.101/i);
    expect(card).toHaveTextContent(/cannot share one host name/i);
    expect(screen.getByRole('button', { name: 'Change the cluster address' })).toBeInTheDocument();
  });

  it('limits an external name to the voting nodes', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ address: { external: 'cluster.example.com' }, addressChange: { ...doneAddress, address: { external: 'cluster.example.com' } } })] });
    renderPage();
    const card = await screen.findByRole('region', { name: 'Cluster address' });
    expect(card).toHaveTextContent(/point the ilm host name at cluster\.example\.com in DNS; the console is the same name on port 8443/i);
    expect(card).toHaveTextContent(/must reach the voting nodes only/i);
    expect(card).toHaveTextContent(/voting nodes only, on ports 443, 8443 and 6443/i);
  });

  it('shows a refused console address at its field', async () => {
    stubApi({
      [CLUSTER]: [200, cluster({ address: undefined, addressChange: undefined, holder: undefined, consoleHolder: undefined })],
      [ADDRESS]: [400, { code: 'address_taken', message: "The address is a node's own address; choose a free one.", field: 'console' }],
    });
    renderPage();
    await userEvent.type(await screen.findByLabelText('Virtual address'), '192.0.2.100');
    await userEvent.type(screen.getByLabelText('Console address'), '192.0.2.11');
    await userEvent.click(screen.getByRole('button', { name: 'Set the cluster address' }));
    expect(await screen.findByLabelText('Console address')).toHaveAccessibleDescription(/node's own address/i);
  });

  it('explains a failed change of the cluster address', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ addressChange: { ...doneAddress, step: 'reachable', failure: 'addressUnreachable' } })] });
    renderPage();
    expect(await screen.findByText(/was not announced or did not answer/i)).toBeInTheDocument();
  });

  it('explains a change stopped for a missing console address', async () => {
    stubApi({ [CLUSTER]: [200, cluster({ addressChange: { ...doneAddress, step: 'announce', failure: 'noConsoleAddress' } })] });
    renderPage();
    expect(await screen.findByText(/no console address/i)).toBeInTheDocument();
  });

  it('follows the join through a change of leader: signs in again and comes back to the page', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const join = (step: string) => ({ startedAt: '2026-11-30T10:00:00Z', nodes: [{ hostName: 'ilm2.example.com', setupAddress: '192.0.2.50', role: 'voting', step }] });
    let calls = 0;
    stubApi({
      'GET /appliance/api/v1/session': [200, { user: 'admin', csrfToken: 'token-0' }],
      [CLUSTER]: () => {
        calls++;
        if (calls === 1) return [200, cluster({ join: join('etcd') })];
        if (calls === 2) return Promise.reject(new TypeError('offline'));
        // The new leader does not know the session.
        if (calls === 3) return [401, { code: 'unauthorized', message: 'x' }];
        return [200, cluster({ join: join('copies') })];
      },
      'POST /appliance/api/v1/session': [200, { csrfToken: 'token-1' }],
      'GET /appliance/api/v1/status': [200, { setup: 'complete', conditions: [], versions: {}, rebootRequired: false }],
      'GET /appliance/api/v1/recovery-kit': [200, { issued: true, confirmed: true }],
    });
    render(
      <MemoryRouter initialEntries={['/cluster']}>
        <SessionProvider>
          <Routes>
            <Route path="/cluster" element={<RequireSession><ClusterPage /></RequireSession>} />
            <Route path="/signin" element={<SignInPage />} />
            <Route path="/" element={<p>status page</p>} />
          </Routes>
        </SessionProvider>
      </MemoryRouter>,
    );
    expect(await screen.findByText(/joining etcd/i)).toBeInTheDocument();
    await act(async () => { await vi.advanceTimersByTimeAsync(refreshMs); });
    expect(await screen.findByText(/the console is reconnecting/i)).toBeInTheDocument();
    expect(screen.queryByText(/cannot be reached/i)).not.toBeInTheDocument();
    await act(async () => { await vi.advanceTimersByTimeAsync(2 * refreshMs); });
    expect(await screen.findByRole('heading', { name: 'Sign in to the appliance' })).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText('User name'), 'admin');
    await userEvent.type(screen.getByLabelText('Password'), 'correct horse battery');
    await userEvent.type(screen.getByLabelText('Authenticator code'), '123 456');
    await userEvent.click(screen.getByRole('button', { name: 'Sign in' }));
    expect(await screen.findByText(/copying the leader's files/i)).toBeInTheDocument();
    expect(screen.queryByText('status page')).not.toBeInTheDocument();
  });

  it('says the appliance cannot be reached when nothing runs', async () => {
    stubApi({ [CLUSTER]: () => Promise.reject(new TypeError('offline')) });
    renderPage();
    expect(await screen.findByText(/cannot be reached/i)).toBeInTheDocument();
  });
});
