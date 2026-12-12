import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { stubApi } from '../../setup/test-utils';
import { requestTimeoutMs } from '../../api/client';
import { HsmPage, refreshMs } from './HsmPage';

const HSM = '/appliance/api/v1/hsm';
const nodes = [
  { hostName: 'ilm1.example.com', tags: ['hsm'] },
  { hostName: 'ilm2.example.com', tags: [] },
];
const cluster = { nodes };
const yubi = {
  name: 'yubi-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com', pinSet: true,
  status: { available: true, devicePresent: true, token: 'UP', lastRecovery: '2026-12-01T10:00:00Z' },
};
const soft = { name: 'soft-1', kind: 'network', vendor: 'softhsm', nodeTag: 'hsm', pinSet: true };
const list = (items: object[]) => [200, { items, version: 'v1' }] as const;

afterEach(() => vi.unstubAllGlobals());

describe('HsmPage', () => {
  it('lists the profiles with placement, status and PIN state, never a PIN', async () => {
    stubApi({ [`GET ${HSM}`]: list([yubi, soft]), 'GET /appliance/api/v1/cluster': [200, cluster] });
    render(<HsmPage />);
    expect(await screen.findByText('yubi-1')).toBeInTheDocument();
    expect(screen.getByText('USB, YubiHSM, on node ilm1.example.com')).toBeInTheDocument();
    expect(screen.getByText('Available')).toBeInTheDocument();
    expect(screen.getByText('Device present: yes')).toBeInTheDocument();
    expect(screen.getByText('Token: UP')).toBeInTheDocument();
    expect(screen.getByText(/Last recovery: /)).toBeInTheDocument();
    expect(screen.getByText('Network, SoftHSM (test token), on nodes tagged hsm')).toBeInTheDocument();
    expect(screen.getByText('Not checked yet')).toBeInTheDocument();
    expect(screen.getAllByText('PIN set')).toHaveLength(2);
  });

  it('says when there are no profiles and reports a list that cannot be read', async () => {
    stubApi({ [`GET ${HSM}`]: [409, { code: 'not_set_up', message: 'Setup is not done.' }], 'GET /appliance/api/v1/cluster': [200, cluster] });
    render(<HsmPage />);
    expect(await screen.findByRole('alert')).toHaveTextContent('Setup is not done.');
    expect(screen.queryByRole('button', { name: 'Add the profile' })).not.toBeInTheDocument();
  });

  it('offers no form until the profiles have loaded', async () => {
    let answer: (value: Response) => void = () => undefined;
    vi.stubGlobal('fetch', vi.fn(() => new Promise<Response>((resolve) => { answer = resolve; })));
    render(<HsmPage />);
    expect(screen.queryByRole('button', { name: 'Add the profile' })).not.toBeInTheDocument();
    answer(new Response('{}', { status: 500 }));
  });

  it('adds a USB profile on a node of the cluster with a required PIN', async () => {
    let items: object[] = [];
    const { sent } = stubApi({
      [`GET ${HSM}`]: () => list(items),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: (body) => {
        items = (body as { items: object[] }).items.map((i) => ({ ...i, pinSet: true }));
        return [202];
      },
    });
    render(<HsmPage />);
    await screen.findByText(/no hsm profiles/i);
    const submit = screen.getByRole('button', { name: 'Add the profile' });
    expect(submit).toBeDisabled();
    await userEvent.type(screen.getByLabelText('Name'), 'yubi-1');
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm1.example.com');
    expect(submit).toBeDisabled();
    expect(screen.getByText(/four-hex-digit authentication key ID followed by its password/i)).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText('PIN'), '0001password');
    await userEvent.click(submit);
    expect(await screen.findByText('PIN set')).toBeInTheDocument();
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [{ name: 'yubi-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com', pin: '0001password' }], version: 'v1' }]);
    await vi.waitFor(() => expect(screen.getByLabelText('Name')).toHaveValue(''));
    expect(screen.getByLabelText('PIN')).toHaveValue('');
  });

  it('needs the serial number of a USB profile on a node that has another USB profile', async () => {
    const { sent } = stubApi({
      [`GET ${HSM}`]: list([{ ...yubi, serial: '0012345678' }]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: [202],
    });
    render(<HsmPage />);
    await screen.findByText('yubi-1');
    const submit = screen.getByRole('button', { name: 'Add the profile' });
    await userEvent.type(screen.getByLabelText('Name'), 'yubi-2');
    await userEvent.type(screen.getByLabelText('PIN'), '0001password');
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm2.example.com');
    expect(submit).toBeEnabled();
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm1.example.com');
    expect(submit).toBeDisabled();
    expect(screen.getByText(/needed when the profile goes to a node that has another USB HSM/i)).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText('Serial number'), ' 0012345679 ');
    await userEvent.click(submit);
    await vi.waitFor(() => expect(sent[`PUT ${HSM}`]).toEqual([{
      items: [
        { name: 'yubi-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com', serial: '0012345678' },
        { name: 'yubi-2', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com', serial: '0012345679', pin: '0001password' },
      ],
      version: 'v1',
    }]));
  });

  it('saves an edit of one of a stored pair of USB profiles without serials unchanged', async () => {
    const pair = [yubi, { ...yubi, name: 'yubi-2' }];
    const { sent } = stubApi({ [`GET ${HSM}`]: list(pair), 'GET /appliance/api/v1/cluster': [200, cluster], [`PUT ${HSM}`]: [202] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit yubi-1' }));
    const save = screen.getByRole('button', { name: 'Save the profile' });
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm2.example.com');
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm1.example.com');
    expect(save).toBeEnabled();
    expect(screen.queryByLabelText('Serial number of yubi-2')).not.toBeInTheDocument();
    await userEvent.click(save);
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{
      items: [
        { name: 'yubi-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com' },
        { name: 'yubi-2', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com' },
      ],
      version: 'v1',
    }]);
  });

  it('needs the serials of both of a stored pair once one gets a serial', async () => {
    const pair = [yubi, { ...yubi, name: 'yubi-2' }];
    const { sent } = stubApi({ [`GET ${HSM}`]: list(pair), 'GET /appliance/api/v1/cluster': [200, cluster], [`PUT ${HSM}`]: [202] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit yubi-1' }));
    const save = screen.getByRole('button', { name: 'Save the profile' });
    await userEvent.type(screen.getByLabelText('Serial number'), '0012345678');
    expect(save).toBeDisabled();
    const other = screen.getByLabelText('Serial number of yubi-2');
    expect(other).toBeRequired();
    await userEvent.type(other, '0012-345679');
    expect(save).toBeDisabled();
    await userEvent.clear(other);
    await userEvent.type(other, ' 0012345679 ');
    expect(save).toBeEnabled();
    await userEvent.click(save);
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{
      items: [
        { name: 'yubi-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com', serial: '0012345678' },
        { name: 'yubi-2', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com', serial: '0012345679' },
      ],
      version: 'v1',
    }]);
  });

  it('keeps the serial of a USB profile that shares its node with another one with a serial', async () => {
    const pair = [{ ...yubi, serial: '0012345678' }, { ...yubi, name: 'yubi-2', serial: '0012345679' }];
    stubApi({ [`GET ${HSM}`]: list(pair), 'GET /appliance/api/v1/cluster': [200, cluster] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit yubi-1' }));
    const save = screen.getByRole('button', { name: 'Save the profile' });
    expect(save).toBeEnabled();
    await userEvent.clear(screen.getByLabelText('Serial number'));
    expect(save).toBeDisabled();
    expect(screen.queryByLabelText('Serial number of yubi-2')).not.toBeInTheDocument();
  });

  it('needs the serials of a new USB profile and of the profile without a serial on its node', async () => {
    stubApi({ [`GET ${HSM}`]: list([yubi]), 'GET /appliance/api/v1/cluster': [200, cluster] });
    render(<HsmPage />);
    await screen.findByText('yubi-1');
    const submit = screen.getByRole('button', { name: 'Add the profile' });
    await userEvent.type(screen.getByLabelText('Name'), 'yubi-2');
    await userEvent.type(screen.getByLabelText('PIN'), '0001password');
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm1.example.com');
    await userEvent.type(screen.getByLabelText('Serial number'), '0012345679');
    expect(submit).toBeDisabled();
    await userEvent.type(screen.getByLabelText('Serial number of yubi-1'), '0012345678');
    expect(submit).toBeEnabled();
  });

  it('needs the serial number of a USB profile moved to a node that has another USB profile', async () => {
    stubApi({ [`GET ${HSM}`]: list([yubi, { ...yubi, name: 'yubi-2', node: 'ilm2.example.com' }]), 'GET /appliance/api/v1/cluster': [200, cluster] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit yubi-2' }));
    const save = screen.getByRole('button', { name: 'Save the profile' });
    expect(save).toBeEnabled();
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm1.example.com');
    expect(save).toBeDisabled();
    await userEvent.type(screen.getByLabelText('Serial number'), '0012345679');
    expect(save).toBeDisabled();
    await userEvent.type(screen.getByLabelText('Serial number of yubi-1'), '0012345678');
    expect(save).toBeEnabled();
  });

  it('adds a network profile as a test token, optionally on the nodes with a tag', async () => {
    const { sent } = stubApi({
      [`GET ${HSM}`]: list([]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: [202],
    });
    render(<HsmPage />);
    await screen.findByText(/no hsm profiles/i);
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
    expect(screen.queryByLabelText('Node')).not.toBeInTheDocument();
    expect(screen.getByText(/softhsm is a test token/i)).toBeInTheDocument();
    await userEvent.type(screen.getByLabelText('Name'), 'soft-1');
    await userEvent.type(screen.getByLabelText('PIN'), '1234');
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    await vi.waitFor(() => expect(screen.getByLabelText('Name')).toHaveValue(''));
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
    await userEvent.selectOptions(screen.getByLabelText('Nodes with the tag'), 'hsm');
    await userEvent.type(screen.getByLabelText('Name'), 'soft-2');
    await userEvent.type(screen.getByLabelText('PIN'), '1234');
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    expect(sent[`PUT ${HSM}`]).toEqual([
      { items: [{ name: 'soft-1', kind: 'network', vendor: 'softhsm', pin: '1234' }], version: 'v1' },
      { items: [{ name: 'soft-2', kind: 'network', vendor: 'softhsm', nodeTag: 'hsm', pin: '1234' }], version: 'v1' },
    ]);
  });

  it('edits a profile without showing its PIN and keeps the PIN when the field stays empty', async () => {
    const { sent } = stubApi({
      [`GET ${HSM}`]: list([yubi, soft]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: [202],
    });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit yubi-1' }));
    expect(screen.getByRole('heading', { name: 'Edit yubi-1' })).toBeInTheDocument();
    expect(screen.getByLabelText('Name')).toHaveAttribute('readonly');
    expect(screen.getByLabelText('PIN')).toHaveValue('');
    expect(screen.getByText('Leave empty to keep the current PIN.')).toBeInTheDocument();
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm2.example.com');
    await userEvent.click(screen.getByRole('button', { name: 'Save the profile' }));
    expect(await screen.findByRole('heading', { name: 'Add an HSM profile' })).toBeInTheDocument();
    expect(sent[`PUT ${HSM}`]).toEqual([{
      items: [
        { name: 'yubi-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm2.example.com' },
        { name: 'soft-1', kind: 'network', vendor: 'softhsm', nodeTag: 'hsm' },
      ],
      version: 'v1',
    }]);
  });

  it('sends a new PIN on an edit', async () => {
    const { sent } = stubApi({ [`GET ${HSM}`]: list([yubi]), 'GET /appliance/api/v1/cluster': [200, cluster], [`PUT ${HSM}`]: [202] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit yubi-1' }));
    await userEvent.type(screen.getByLabelText('PIN'), '0001next');
    await userEvent.click(screen.getByRole('button', { name: 'Save the profile' }));
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [{ name: 'yubi-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com', pin: '0001next' }], version: 'v1' }]);
  });

  it('offers no new PIN for a SoftHSM test token, which keeps the one it was created with', async () => {
    stubApi({ [`GET ${HSM}`]: list([soft]), 'GET /appliance/api/v1/cluster': [200, cluster] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit soft-1' }));
    expect(screen.queryByLabelText('PIN')).not.toBeInTheDocument();
    expect(screen.getByText(/remove the profile and add it again/i)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save the profile' })).toBeEnabled();
  });

  it('sends no PIN typed while an edited SoftHSM profile was switched to USB and back', async () => {
    const { sent } = stubApi({ [`GET ${HSM}`]: list([soft]), 'GET /appliance/api/v1/cluster': [200, cluster], [`PUT ${HSM}`]: [202] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit soft-1' }));
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'usb');
    await userEvent.type(screen.getByLabelText('PIN'), '0001pw');
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
    await userEvent.click(screen.getByRole('button', { name: 'Save the profile' }));
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [{ name: 'soft-1', kind: 'network', vendor: 'softhsm', nodeTag: 'hsm' }], version: 'v1' }]);
  });

  it('asks to reload when the profiles were changed meanwhile', async () => {
    stubApi({
      [`GET ${HSM}`]: list([soft]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: [409, { code: 'hsm_changed', message: 'The HSM profiles were changed meanwhile. Reload them and make the change again.' }],
    });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Remove soft-1' }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Remove' }));
    expect(await screen.findByRole('alert')).toHaveTextContent(/changed meanwhile.*reload/i);
    expect(screen.getByText('soft-1')).toBeInTheDocument();
  });

  it('needs a new PIN when an edit changes the kind', async () => {
    const { sent } = stubApi({ [`GET ${HSM}`]: list([soft]), 'GET /appliance/api/v1/cluster': [200, cluster], [`PUT ${HSM}`]: [202] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit soft-1' }));
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'usb');
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm1.example.com');
    const save = screen.getByRole('button', { name: 'Save the profile' });
    expect(save).toBeDisabled();
    expect(screen.queryByText('Leave empty to keep the current PIN.')).not.toBeInTheDocument();
    await userEvent.type(screen.getByLabelText('PIN'), '0001pw');
    expect(save).toBeDisabled();
    await userEvent.click(screen.getByLabelText(/delete the test token's keys/i));
    await userEvent.click(save);
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [{ name: 'soft-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm1.example.com', pin: '0001pw' }], version: 'v1' }]);
  });

  it('shows the field error of a refused profile at its field', async () => {
    stubApi({
      [`GET ${HSM}`]: list([soft]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: [400, { code: 'invalid', message: 'HSM profile yubi-2: node is not in the cluster.', field: 'items[1].node' }],
    });
    render(<HsmPage />);
    await screen.findByText('soft-1');
    await userEvent.type(screen.getByLabelText('Name'), 'yubi-2');
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm2.example.com');
    await userEvent.type(screen.getByLabelText('PIN'), '0001pw');
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    const message = await screen.findByText('HSM profile yubi-2: node is not in the cluster.');
    expect(message).toHaveAttribute('role', 'alert');
    expect(screen.getByLabelText('Node')).toHaveAttribute('aria-invalid', 'true');
  });

  it('shows the refusal of another profile in the list above the form', async () => {
    stubApi({
      [`GET ${HSM}`]: list([yubi]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: [400, { code: 'invalid', message: 'HSM profile yubi-1: node is not in the cluster.', field: 'items[0].node' }],
    });
    render(<HsmPage />);
    await screen.findByText('yubi-1');
    await userEvent.type(screen.getByLabelText('Name'), 'soft-2');
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
    await userEvent.type(screen.getByLabelText('PIN'), '1234');
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('HSM profile yubi-1: node is not in the cluster.');
  });

  it('reads the profiles again while it is open, and an open form keeps the list it was opened on', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      let items: object[] = [soft];
      let version = 'v1';
      const { sent } = stubApi({
        [`GET ${HSM}`]: () => [200, { items, version }],
        'GET /appliance/api/v1/cluster': [200, cluster],
        [`PUT ${HSM}`]: [202],
      });
      render(<HsmPage />);
      await screen.findByText('Not checked yet');
      items = [{ ...soft, status: { available: true, token: 'UP' } }];
      version = 'v2';
      await vi.advanceTimersByTimeAsync(refreshMs);
      expect(await screen.findByText('Available')).toBeInTheDocument();
      await userEvent.type(screen.getByLabelText('Name'), 'soft-2');
      await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
      await userEvent.type(screen.getByLabelText('PIN'), '1234');
      version = 'v3';
      await vi.advanceTimersByTimeAsync(refreshMs);
      await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
      await vi.waitFor(() => expect(sent[`PUT ${HSM}`]).toHaveLength(1));
      expect((sent[`PUT ${HSM}`] as { version: string }[])[0].version).toBe('v1');
    } finally {
      vi.useRealTimers();
    }
  });

  it('shows other refusals and an unreachable appliance above the form', async () => {
    const { mock } = stubApi({
      [`GET ${HSM}`]: list([]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: [403, { code: 'forbidden', message: 'Refused.' }],
    });
    render(<HsmPage />);
    await screen.findByText(/no hsm profiles/i);
    await userEvent.type(screen.getByLabelText('Name'), 'a');
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm1.example.com');
    await userEvent.type(screen.getByLabelText('PIN'), '1');
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Refused.');
    mock.mockRejectedValue(new TypeError('down'));
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    expect(await screen.findByText(/cannot be reached/i)).toBeInTheDocument();
  });

  it('tests a profile and shows the result', async () => {
    const { sent } = stubApi({
      [`GET ${HSM}`]: list([yubi]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`POST ${HSM}/yubi-1/test`]: (body) => ((body as { selfTest?: boolean } | undefined)?.selfTest
        ? [200, { ok: false, token: 'UP', reason: 'sign', testedToken: 'cluster-0' }]
        : [200, { ok: true, token: 'UP' }]),
    });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Test yubi-1' }));
    expect(await screen.findByText(/the token is up/i)).toBeInTheDocument();
    await userEvent.click(screen.getByRole('checkbox', { name: /also generate a key, sign and destroy it/i }));
    await userEvent.click(screen.getByRole('button', { name: 'Test yubi-1' }));
    expect(await screen.findByText(/signing with the generated key failed\. the token is up\. the self test used the token cluster-0\./i)).toBeInTheDocument();
    expect(sent[`POST ${HSM}/yubi-1/test`]).toEqual([{ selfTest: false }, { selfTest: true }]);
  });

  it('clears a test result once the profiles change', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      let answer: readonly [number, object] = list([yubi]);
      stubApi({
        [`GET ${HSM}`]: () => answer,
        'GET /appliance/api/v1/cluster': [200, cluster],
        [`POST ${HSM}/yubi-1/test`]: [200, { ok: true, token: 'UP' }],
      });
      render(<HsmPage />);
      await userEvent.click(await screen.findByRole('button', { name: 'Test yubi-1' }));
      expect(await screen.findByText(/the token is up/i)).toBeInTheDocument();
      await vi.advanceTimersByTimeAsync(refreshMs);
      expect(screen.getByText(/the token is up/i)).toBeInTheDocument();
      answer = [200, { items: [{ ...yubi, node: 'ilm2.example.com' }], version: 'v2' }];
      await vi.advanceTimersByTimeAsync(refreshMs);
      await vi.waitFor(() => expect(screen.queryByText(/the token is up/i)).not.toBeInTheDocument());
    } finally {
      vi.useRealTimers();
    }
  });

  it('reports a test that cannot run', async () => {
    stubApi({
      [`GET ${HSM}`]: list([yubi]),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`POST ${HSM}/yubi-1/test`]: [503, { code: 'hsm_unavailable', message: 'HSM tests are not available.' }],
    });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Test yubi-1' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('HSM tests are not available.');
  });

  it('shows why a profile is unavailable and that its placement needs editing when its node is gone', async () => {
    stubApi({
      [`GET ${HSM}`]: list([
        { ...yubi, node: 'gone.example.com', status: { available: false, reason: 'NodeNotInCluster' } },
        { ...yubi, name: 'yubi-2', status: { available: false, devicePresent: false, reason: 'DeviceAbsent' } },
        { ...soft, status: { available: false, reason: 'ConnectorNotReady' } },
      ]),
      'GET /appliance/api/v1/cluster': [200, cluster],
    });
    render(<HsmPage />);
    expect(await screen.findAllByText('Unavailable')).toHaveLength(3);
    expect(screen.getByText(/node is not in the cluster.*edit the profile to place it on another node/i)).toBeInTheDocument();
    expect(screen.getByText(/device is not plugged in or not seen by the node/i)).toBeInTheDocument();
    expect(screen.getByText(/connector is not ready/i)).toBeInTheDocument();
    expect(screen.getByText('Device present: no')).toBeInTheDocument();
  });

  it('keeps the missing node chosen when a profile whose node is gone is edited', async () => {
    stubApi({
      [`GET ${HSM}`]: list([{ ...yubi, node: 'gone.example.com', status: { available: false, reason: 'NodeNotInCluster' } }]),
      'GET /appliance/api/v1/cluster': [200, cluster],
    });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit yubi-1' }));
    expect(screen.getByLabelText('Node')).toHaveValue('gone.example.com');
    expect(within(screen.getByLabelText('Node')).getByRole('option', { name: 'gone.example.com (not in the cluster)' })).toBeInTheDocument();
  });

  it('warns that removing a SoftHSM test token loses its keys', async () => {
    stubApi({ [`GET ${HSM}`]: list([yubi, soft]), 'GET /appliance/api/v1/cluster': [200, cluster] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Remove soft-1' }));
    expect(screen.getByRole('dialog')).toHaveTextContent(/every key on it is lost/);
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    await userEvent.click(screen.getByRole('button', { name: 'Remove yubi-1' }));
    expect(screen.getByRole('dialog')).toHaveTextContent(/Keys on the YubiHSM stay on it/);
  });

  it('opens the edit form of a profile whose name could be taken for the add form', async () => {
    stubApi({ [`GET ${HSM}`]: list([{ ...soft, name: 'add-0' }, { ...soft, name: 'new-0' }]), 'GET /appliance/api/v1/cluster': [200, cluster] });
    render(<HsmPage />);
    for (const name of ['add-0', 'new-0']) {
      await userEvent.click(await screen.findByRole('button', { name: `Edit ${name}` }));
      expect(screen.getByLabelText('Name')).toHaveValue(name);
      await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    }
  });

  it('removes a profile from the list shown when the removal was asked, and marks its polls as background reads', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      let answer: readonly [number, object] = list([yubi, soft]);
      const { sent } = stubApi({ [`GET ${HSM}`]: () => answer, 'GET /appliance/api/v1/cluster': [200, cluster], [`PUT ${HSM}`]: [202] });
      const fetchMock = vi.mocked(fetch);
      render(<HsmPage />);
      await userEvent.click(await screen.findByRole('button', { name: 'Remove yubi-1' }));
      answer = [200, { items: [{ ...yubi, vendor: 'softhsm' }, soft], version: 'v2' }];
      await vi.advanceTimersByTimeAsync(refreshMs);
      const hsmReads = () => fetchMock.mock.calls.map(([r]) => r as Request).filter((r) => r.method === 'GET' && r.url.endsWith(HSM));
      await vi.waitFor(() => expect(hsmReads()).toHaveLength(2));
      expect(hsmReads().map((r) => r.headers.get('X-Background-Refresh'))).toEqual([null, '1']);
      expect(await screen.findByText('USB, SoftHSM (test token), on node ilm1.example.com')).toBeInTheDocument();
      await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Remove' }));
      await vi.waitFor(() => expect(sent[`PUT ${HSM}`]).toHaveLength(1));
      expect((sent[`PUT ${HSM}`] as { version: string }[])[0].version).toBe('v1');
    } finally {
      vi.useRealTimers();
    }
  });

  it('loads a list slower than the refresh without starting another read', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      let answer: (value: Response) => void = () => undefined;
      const fetchMock = vi.fn((request: Request) => (new URL(request.url).pathname === HSM
        ? new Promise<Response>((resolve) => { answer = resolve; })
        : Promise.resolve(new Response(JSON.stringify(cluster), { status: 200, headers: { 'Content-Type': 'application/json' } }))));
      vi.stubGlobal('fetch', fetchMock);
      render(<HsmPage />);
      await vi.advanceTimersByTimeAsync(2 * refreshMs);
      const hsmReads = fetchMock.mock.calls.filter(([r]) => new URL(r.url).pathname === HSM);
      expect(hsmReads).toHaveLength(1);
      answer(new Response(JSON.stringify({ items: [yubi], version: 'v1' }), { status: 200, headers: { 'Content-Type': 'application/json' } }));
      expect(await screen.findByText('yubi-1')).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it('gives up a read that never answers so that a later refresh loads the list', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const json = (body: object) => new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } });
      let reads = 0;
      vi.stubGlobal('fetch', vi.fn((request: Request) => {
        if (new URL(request.url).pathname !== HSM) return Promise.resolve(json(cluster));
        reads += 1;
        if (reads > 1) return Promise.resolve(json({ items: [yubi], version: 'v1' }));
        return new Promise<Response>((_, reject) => request.signal.addEventListener('abort', () => reject(request.signal.reason)));
      }));
      render(<HsmPage />);
      await vi.advanceTimersByTimeAsync(requestTimeoutMs + refreshMs);
      expect(await screen.findByText('yubi-1')).toBeInTheDocument();
    } finally {
      vi.useRealTimers();
    }
  });

  it('opens the add form on the list read after a save', async () => {
    let items: object[] = [];
    let version = 'v1';
    const { sent } = stubApi({
      [`GET ${HSM}`]: () => [200, { items, version }],
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: (body) => {
        items = (body as { items: object[] }).items.map((i) => ({ ...i, pinSet: true }));
        version = `v${Number(version.slice(1)) + 1}`;
        return [202];
      },
    });
    render(<HsmPage />);
    await screen.findByText(/no hsm profiles/i);
    for (const name of ['soft-1', 'soft-2']) {
      await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
      await userEvent.type(screen.getByLabelText('Name'), name);
      await userEvent.type(screen.getByLabelText('PIN'), '1234');
      await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
      await screen.findByText(name);
      await vi.waitFor(() => expect(screen.getByLabelText('Name')).toHaveValue(''));
    }
    expect((sent[`PUT ${HSM}`] as { version: string }[]).map((b) => b.version)).toEqual(['v1', 'v2']);
  });

  it('asks to confirm that moving or changing a SoftHSM profile loses its keys', async () => {
    const { sent } = stubApi({ [`GET ${HSM}`]: list([soft]), 'GET /appliance/api/v1/cluster': [200, cluster], [`PUT ${HSM}`]: [202] });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit soft-1' }));
    const save = screen.getByRole('button', { name: 'Save the profile' });
    expect(screen.queryByLabelText(/delete the test token's keys/i)).not.toBeInTheDocument();
    await userEvent.selectOptions(screen.getByLabelText('Nodes with the tag'), '');
    expect(save).toBeDisabled();
    await userEvent.click(screen.getByLabelText(/delete the test token's keys/i));
    await userEvent.click(save);
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [{ name: 'soft-1', kind: 'network', vendor: 'softhsm' }], version: 'v1' }]);
  });

  it('keeps an open edit on the profile as listed after another profile is removed', async () => {
    let answer: readonly [number, object] = list([yubi, soft]);
    const { sent } = stubApi({
      [`GET ${HSM}`]: () => answer,
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: () => {
        // Meanwhile another administrator moved soft-1 off the tagged nodes.
        answer = [200, { items: [{ ...soft, nodeTag: undefined }], version: 'v3' }];
        return [202];
      },
    });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit soft-1' }));
    await userEvent.click(screen.getByRole('button', { name: 'Remove yubi-1' }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Remove' }));
    await vi.waitFor(() => expect(screen.queryByText('yubi-1')).not.toBeInTheDocument());
    await vi.waitFor(() => expect(screen.getByLabelText('Nodes with the tag')).toHaveValue(''));
    expect(screen.queryByLabelText(/delete the test token's keys/i)).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Save the profile' }));
    await vi.waitFor(() => expect(sent[`PUT ${HSM}`]).toHaveLength(2));
    expect((sent[`PUT ${HSM}`] as object[])[1]).toEqual({ items: [{ name: 'soft-1', kind: 'network', vendor: 'softhsm' }], version: 'v3' });
  });

  it('removes a profile after the confirmation', async () => {
    let items = [yubi, soft];
    const { sent } = stubApi({
      [`GET ${HSM}`]: () => list(items),
      'GET /appliance/api/v1/cluster': [200, cluster],
      [`PUT ${HSM}`]: (body) => {
        items = (body as { items: typeof items }).items.map((i) => ({ ...soft, ...i }));
        return [202];
      },
    });
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Remove yubi-1' }));
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(sent[`PUT ${HSM}`]).toBeUndefined();
    await userEvent.click(screen.getByRole('button', { name: 'Remove yubi-1' }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Remove' }));
    await vi.waitFor(() => expect(screen.queryByText('yubi-1')).not.toBeInTheDocument());
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [{ name: 'soft-1', kind: 'network', vendor: 'softhsm', nodeTag: 'hsm' }], version: 'v1' }]);
  });
});

describe('HsmPage network vendors', () => {
  const PREFLIGHT = `${HSM}/preflight`;
  const digest = `registry.example.com/hsm/client@sha256:${'a'.repeat(64)}`;
  const utimaco = {
    name: 'ut-1', kind: 'network', vendor: 'utimaco', nodeTag: 'hsm', pinSet: true, image: digest,
    files: [{ name: 'cs_pkcs11_R3.cfg', size: 2048 }],
  };
  const nshield = {
    name: 'ns-1', kind: 'network', vendor: 'nshield', pinSet: true, image: digest,
    settings: { host: 'hsm.example.com', esn: '1234-5678-9ABC', knetiHash: 'b'.repeat(40) },
    files: [{ name: 'world', size: 10 }, { name: 'module_1234-5678-9ABC', size: 20 }],
  };
  const canary = 'CANARY-SECRET-CONTENT';
  const config = () => new File([canary], 'my.cfg');
  const routes = (preflight: unknown, items: object[] = []) => ({
    [`GET ${HSM}`]: list(items),
    'GET /appliance/api/v1/cluster': [200, cluster],
    [`PUT ${HSM}`]: [202],
    [`POST ${PREFLIGHT}`]: [200, preflight],
  } as Parameters<typeof stubApi>[0]);

  async function startUtimaco() {
    await screen.findByText(/no hsm profiles/i);
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
    await userEvent.selectOptions(screen.getByLabelText('Vendor'), 'utimaco');
    await userEvent.type(screen.getByLabelText('Name'), 'ut-1');
    await userEvent.type(screen.getByLabelText('PIN'), '1234');
    await userEvent.type(screen.getByLabelText('Vendor image'), digest);
    await userEvent.upload(screen.getByLabelText('cs_pkcs11_R3.cfg'), config());
  }

  it('lists the required files of each vendor with a description', async () => {
    stubApi(routes({ ok: true, warnings: [] }));
    render(<HsmPage />);
    await screen.findByText(/no hsm profiles/i);
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
    await userEvent.selectOptions(screen.getByLabelText('Vendor'), 'utimaco');
    expect(screen.getByLabelText('cs_pkcs11_R3.cfg')).toBeInTheDocument();
    expect(screen.getByText(/one \[HSMCluster\] block per slot/)).toBeInTheDocument();
    expect(screen.getByText(/finalized image/i)).toHaveTextContent(/Registries page/);
    await userEvent.selectOptions(screen.getByLabelText('Vendor'), 'nshield');
    expect(screen.getByLabelText('world')).toBeInTheDocument();
    expect(screen.getByLabelText('module_<ESN>')).toBeInTheDocument();
    expect(screen.getByLabelText('softcard_<hash> (optional)')).toBeInTheDocument();
    expect(screen.getByLabelText('cardlist (optional)')).toBeInTheDocument();
    for (const label of ['Appliance host', 'Appliance port', 'ESN', 'KNETI hash']) expect(screen.getByLabelText(label)).toBeInTheDocument();
  });

  it('says that the key data of an nShield profile is not in backups', async () => {
    stubApi(routes({ ok: true, warnings: [] }));
    render(<HsmPage />);
    await screen.findByText(/no hsm profiles/i);
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
    await userEvent.selectOptions(screen.getByLabelText('Vendor'), 'utimaco');
    expect(screen.queryByText(/not in backups/i)).not.toBeInTheDocument();
    await userEvent.selectOptions(screen.getByLabelText('Vendor'), 'nshield');
    expect(screen.getByText(/key data of an nShield profile stays on the node and is not in backups/i)).toBeInTheDocument();
  });

  it('blocks the save and shows the reason when the pre-flight check fails', async () => {
    const { sent } = stubApi(routes({ ok: false, field: 'files', name: 'cs_pkcs11_R3.cfg', reason: 'cs_pkcs11_R3.cfg: has no [HSMCluster] block', warnings: [] }));
    render(<HsmPage />);
    await startUtimaco();
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    const alert = await screen.findByRole('alert');
    expect(alert).toHaveTextContent('has no [HSMCluster] block');
    expect(alert.textContent).not.toContain('(file cs_pkcs11_R3.cfg)');
    expect(sent[`PUT ${HSM}`]).toBeUndefined();
    expect(screen.getByRole('button', { name: 'Add the profile' })).toBeEnabled();
  });

  it('shows a warning of the check and goes on with the save, sending the files as base64', async () => {
    const warning = 'The registry registry.example.com is not on the Registries page, so the nodes pull the image without credentials.';
    const { sent } = stubApi(routes({ ok: true, warnings: [warning] }));
    render(<HsmPage />);
    await startUtimaco();
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    expect(await screen.findByText(warning)).toBeInTheDocument();
    const body = { name: 'ut-1', kind: 'network', vendor: 'utimaco', image: digest, settings: {}, pin: '1234', files: { 'cs_pkcs11_R3.cfg': btoa(canary) } };
    expect(sent[`POST ${PREFLIGHT}`]).toEqual([{ ...body, pin: undefined }]);
    expect(JSON.stringify(sent[`POST ${PREFLIGHT}`])).not.toContain('pin');
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [body], version: 'v1' }]);
  });

  it('names the subject of a failed check when the reason does not', async () => {
    stubApi(routes({ ok: false, field: 'settings', name: 'host', reason: 'Enter an address', warnings: [] }));
    render(<HsmPage />);
    await startUtimaco();
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Enter an address (setting host)');
  });

  it('stops with a plain error when a chosen file can no longer be read', async () => {
    const { sent } = stubApi(routes({ ok: true, warnings: [] }));
    render(<HsmPage />);
    await startUtimaco();
    vi.spyOn(File.prototype, 'arrayBuffer').mockRejectedValueOnce(new Error('gone'));
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('could not be read');
    expect(sent[`PUT ${HSM}`]).toBeUndefined();
    expect(screen.getByRole('button', { name: 'Add the profile' })).toBeEnabled();
  });

  it('never renders the content of a file', async () => {
    stubApi(routes({ ok: true, warnings: [] }));
    render(<HsmPage />);
    await startUtimaco();
    expect(screen.getByText('my.cfg')).toBeInTheDocument();
    await userEvent.click(screen.getByRole('button', { name: 'Add the profile' }));
    await screen.findByText(/the change is saved/i);
    expect(document.body.innerHTML).not.toContain(canary);
    expect(document.body.innerHTML).not.toContain(btoa(canary));
  });

  it('keeps the image and settings of the vendor profiles when another profile is saved', async () => {
    const { sent } = stubApi(routes({ ok: true, warnings: [] }, [yubi, utimaco, nshield]));
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit yubi-1' }));
    await userEvent.selectOptions(screen.getByLabelText('Node'), 'ilm2.example.com');
    await userEvent.click(screen.getByRole('button', { name: 'Save the profile' }));
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{
      items: [
        { name: 'yubi-1', kind: 'usb', vendor: 'yubihsm', node: 'ilm2.example.com' },
        { name: 'ut-1', kind: 'network', vendor: 'utimaco', nodeTag: 'hsm', image: digest },
        { name: 'ns-1', kind: 'network', vendor: 'nshield', image: digest, settings: nshield.settings },
      ],
      version: 'v1',
    }]);
    expect(sent[`POST ${PREFLIGHT}`]).toBeUndefined();
  });

  it('shows the stored files, keeps them on an edit without files and checks a changed image', async () => {
    const { sent } = stubApi(routes({ ok: true, warnings: [] }, [utimaco]));
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit ut-1' }));
    expect(screen.getByText(/cs_pkcs11_R3.cfg \(2 KiB\)/)).toBeInTheDocument();
    const image = `registry.example.com/hsm/client@sha256:${'c'.repeat(64)}`;
    await userEvent.clear(screen.getByLabelText('Vendor image'));
    await userEvent.type(screen.getByLabelText('Vendor image'), image);
    await userEvent.click(screen.getByRole('button', { name: 'Save the profile' }));
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    const item = { name: 'ut-1', kind: 'network', vendor: 'utimaco', nodeTag: 'hsm', image, settings: {} };
    expect(sent[`POST ${PREFLIGHT}`]).toEqual([item]);
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [item], version: 'v1' }]);
  });

  it('needs the nShield settings and every required file before it saves', async () => {
    stubApi(routes({ ok: true, warnings: [] }));
    render(<HsmPage />);
    await screen.findByText(/no hsm profiles/i);
    await userEvent.selectOptions(screen.getByLabelText('Kind'), 'network');
    await userEvent.selectOptions(screen.getByLabelText('Vendor'), 'nshield');
    await userEvent.type(screen.getByLabelText('Name'), 'ns-2');
    await userEvent.type(screen.getByLabelText('PIN'), '1234');
    await userEvent.type(screen.getByLabelText('Vendor image'), digest);
    const save = screen.getByRole('button', { name: 'Add the profile' });
    expect(save).toBeDisabled();
    await userEvent.type(screen.getByLabelText('Appliance host'), 'hsm.example.com');
    await userEvent.type(screen.getByLabelText('ESN'), '1234-5678-9ABC');
    await userEvent.type(screen.getByLabelText('KNETI hash'), 'b'.repeat(40));
    await userEvent.upload(screen.getByLabelText('world'), new File(['w'], 'world'));
    expect(save).toBeDisabled();
    await userEvent.upload(screen.getByLabelText('module_<ESN>'), new File(['m'], 'module_1234-5678-9ABC'));
    expect(save).toBeEnabled();
  });

  it('keeps the stored files of an edited profile when a file was chosen only for another vendor', async () => {
    const { sent } = stubApi(routes({ ok: true, warnings: [] }, [utimaco]));
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit ut-1' }));
    await userEvent.selectOptions(screen.getByLabelText('Vendor'), 'nshield');
    await userEvent.upload(screen.getByLabelText('world'), new File(['w'], 'world'));
    await userEvent.selectOptions(screen.getByLabelText('Vendor'), 'utimaco');
    const save = screen.getByRole('button', { name: 'Save the profile' });
    expect(save).toBeEnabled();
    await userEvent.click(save);
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [{ name: 'ut-1', kind: 'network', vendor: 'utimaco', nodeTag: 'hsm', image: digest, settings: {} }], version: 'v1' }]);
  });

  it('uploads one optional file of an edited profile without asking for the stored ones again', async () => {
    const { sent } = stubApi(routes({ ok: true, warnings: [] }, [nshield]));
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit ns-1' }));
    expect(screen.getByText('world (10 bytes)')).toBeInTheDocument();
    expect(screen.getByText('module_1234-5678-9ABC (20 bytes)')).toBeInTheDocument();
    await userEvent.upload(screen.getByLabelText('cardlist (optional)'), new File(['cards'], 'cardlist'));
    const save = screen.getByRole('button', { name: 'Save the profile' });
    expect(save).toBeEnabled();
    await userEvent.click(save);
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    const item = { name: 'ns-1', kind: 'network', vendor: 'nshield', image: digest, settings: nshield.settings, files: { cardlist: btoa('cards') } };
    expect(sent[`POST ${PREFLIGHT}`]).toEqual([item]);
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [item], version: 'v1' }]);
  });

  it('removes a stored optional file of an edited profile', async () => {
    const withCardlist = { ...nshield, files: [...nshield.files, { name: 'cardlist', size: 5 }] };
    const { sent } = stubApi(routes({ ok: true, warnings: [] }, [withCardlist]));
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit ns-1' }));
    await userEvent.click(screen.getByRole('button', { name: 'Remove cardlist' }));
    await userEvent.click(screen.getByRole('button', { name: 'Keep cardlist' }));
    await userEvent.click(screen.getByRole('button', { name: 'Remove cardlist' }));
    await userEvent.click(screen.getByRole('button', { name: 'Save the profile' }));
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    const item = { name: 'ns-1', kind: 'network', vendor: 'nshield', image: digest, settings: nshield.settings, removeFiles: ['cardlist'] };
    expect(sent[`POST ${PREFLIGHT}`]).toEqual([item]);
    expect(sent[`PUT ${HSM}`]).toEqual([{ items: [item], version: 'v1' }]);
  });

  it('saves a removed required file only once another is chosen', async () => {
    const { sent } = stubApi(routes({ ok: true, warnings: [] }, [nshield]));
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit ns-1' }));
    await userEvent.click(screen.getByRole('button', { name: 'Remove module_1234-5678-9ABC' }));
    const save = screen.getByRole('button', { name: 'Save the profile' });
    expect(save).toBeDisabled();
    await userEvent.upload(screen.getByLabelText('module_<ESN>'), new File(['m'], 'module_1234-5678-9ABD'));
    expect(save).toBeEnabled();
    await userEvent.click(save);
    await screen.findByRole('heading', { name: 'Add an HSM profile' });
    expect(sent[`PUT ${HSM}`]).toEqual([{
      items: [{ name: 'ns-1', kind: 'network', vendor: 'nshield', image: digest, settings: nshield.settings,
        files: { 'module_1234-5678-9ABD': btoa('m') }, removeFiles: ['module_1234-5678-9ABC'] }],
      version: 'v1',
    }]);
  });

  it('warns that removing an nShield profile leaves its key data on the node, outside backups', async () => {
    stubApi(routes({ ok: true, warnings: [] }, [nshield]));
    render(<HsmPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Remove ns-1' }));
    const dialog = screen.getByRole('dialog');
    expect(dialog).toHaveTextContent(/key data stays on the claim hsm-ns-1-kmdata on its node, not on the HSM/);
    expect(dialog).toHaveTextContent(/Backups do not include it, and removing or replacing that node loses it for good/);
    expect(dialog).not.toHaveTextContent(/stay on it/);
  });
});
