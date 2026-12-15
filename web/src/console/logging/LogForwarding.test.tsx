import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { stubApi } from '../../setup/test-utils';
import { timeOfDay } from './debug';
import type { Destination } from './destinations';
import { LoggingPage } from './LoggingPage';

const base = '/appliance/api/v1/logging';
const delivered = '2026-12-15T14:02:00Z';

type Status = Partial<Destination['status']>;

function destination(name: string, status: Status = {}, extra: Partial<Destination> = {}): Destination {
  return {
    name, protocol: 'syslog', endpoint: 'siem.example.com:6514', content: 'everything', ca: 'appliance', auth: 'none',
    clientCertificate: false, credentialsSet: false,
    status: { state: 'delivering', dropped: 0, queuedBytes: 0, nodes: 1, nodesReporting: 1, ...status },
    ...extra,
  };
}

const logging = (...destinations: Destination[]) =>
  [200, { components: [{ component: 'manager', available: true }], destinations }] as const;

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

async function openAdd() {
  await userEvent.click(await screen.findByRole('button', { name: 'Add destination' }));
  return screen.getByRole('dialog');
}

describe('Log forwarding', () => {
  it('shows each destination with its state', async () => {
    stubApi({
      [`GET ${base}`]: logging(
        destination('pending', { state: 'pending' }),
        destination('ok', { lastDelivered: delivered, testSent: delivered, testDelivered: true }, { protocol: 'otlp-http', content: 'audit', endpoint: 'https://otel.example.com:4318' }),
      ),
    });
    render(<LoggingPage />);
    expect(await screen.findByText('Waiting for the collector')).toBeInTheDocument();
    expect(screen.getByText('Syslog (RFC 5424, TLS)')).toBeInTheDocument();
    expect(screen.getByText('OTLP/HTTP')).toBeInTheDocument();
    expect(screen.getByText('Audit only')).toBeInTheDocument();
    expect(screen.getByText('Everything')).toBeInTheDocument();
    expect(screen.getByText('Delivering')).toBeInTheDocument();
    expect(screen.getByText(`Last delivered ${timeOfDay(delivered)}`)).toBeInTheDocument();
    expect(screen.getByText('Test delivered')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Add destination' })).not.toBeInTheDocument();
  });

  it('shows a failure, dropped records and a running test', async () => {
    stubApi({
      [`GET ${base}`]: logging(
        destination('a', { state: 'failing', error: 'Connection refused', dropped: 12, testSent: delivered }),
        ),
    });
    render(<LoggingPage />);
    expect(await screen.findByText('Connection refused')).toBeInTheDocument();
    expect(screen.getByText('Buffer full, newest records dropped (12)')).toBeInTheDocument();
    expect(screen.getByText('Testing…')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Add destination' })).toBeInTheDocument();
  });

  it('shows a failure without an error text', async () => {
    stubApi({ [`GET ${base}`]: logging(destination('a', { state: 'failing' })) });
    render(<LoggingPage />);
    expect(await screen.findByText('Delivery failing')).toBeInTheDocument();
  });

  it('adds a destination, sending no empty secrets, then tests it', async () => {
    const { sent } = stubApi({
      [`GET ${base}`]: logging(),
      [`PUT ${base}/destinations/siem`]: [202],
      [`POST ${base}/destinations/siem/test`]: [202],
    });
    render(<LoggingPage />);
    const dialog = await openAdd();
    expect(within(dialog).getByText('Connects directly, TLS always on, no proxy.')).toBeInTheDocument();
    expect(within(dialog).getByPlaceholderText('siem.example.com:6514')).toBeInTheDocument();
    await userEvent.type(within(dialog).getByLabelText('Name'), 'siem');
    await userEvent.type(within(dialog).getByLabelText('Endpoint'), 'siem.example.com:6514');
    await userEvent.click(within(dialog).getByLabelText(/Audit only/));
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save and test' }));
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
    expect(sent[`PUT ${base}/destinations/siem`]).toEqual([
      { protocol: 'syslog', endpoint: 'siem.example.com:6514', content: 'audit', ca: 'appliance', auth: 'none' },
    ]);
    expect(sent[`POST ${base}/destinations/siem/test`]).toHaveLength(1);
  });

  it('sends OTLP credentials, a CA and a client certificate when given', async () => {
    const { sent } = stubApi({
      [`GET ${base}`]: logging(),
      [`PUT ${base}/destinations/otel`]: [202],
      [`POST ${base}/destinations/otel/test`]: [202],
    });
    render(<LoggingPage />);
    const dialog = await openAdd();
    await userEvent.type(within(dialog).getByLabelText('Name'), 'otel');
    await userEvent.selectOptions(within(dialog).getByLabelText('Protocol'), 'otlp-grpc');
    expect(within(dialog).getByText("Uses the appliance's HTTP(S) proxy when one is set.")).toBeInTheDocument();
    await userEvent.type(within(dialog).getByPlaceholderText('otel.example.com:4317'), 'otel.example.com:4317');
    await userEvent.click(within(dialog).getByLabelText(/A CA for this destination/));
    await userEvent.type(within(dialog).getByLabelText('CA certificate'), 'CA');
    await userEvent.type(within(dialog).getByLabelText('Certificate chain'), 'CHAIN');
    await userEvent.type(within(dialog).getByLabelText('Private key'), 'KEY');
    await userEvent.click(within(dialog).getByLabelText(/User name and password/));
    await userEvent.type(within(dialog).getByLabelText('User name'), 'shipper');
    await userEvent.type(within(dialog).getByLabelText('Password'), 'secret');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save and test' }));
    await waitFor(() => expect(sent[`PUT ${base}/destinations/otel`]).toEqual([{
      protocol: 'otlp-grpc', endpoint: 'otel.example.com:4317', content: 'everything', ca: 'custom', auth: 'basic',
      caCertificate: 'CA', clientCertificateChain: 'CHAIN', clientKey: 'KEY', username: 'shipper', password: 'secret',
    }]));
  });

  it('keeps stored credentials when editing, sending no token', async () => {
    const stored = destination('otel', {}, {
      protocol: 'otlp-http', endpoint: 'https://otel.example.com:4318', auth: 'bearer', credentialsSet: true, ca: 'custom',
    });
    const { sent } = stubApi({
      [`GET ${base}`]: logging(stored),
      [`PUT ${base}/destinations/otel`]: [202],
      [`POST ${base}/destinations/otel/test`]: [202],
    });
    render(<LoggingPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit otel' }));
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByLabelText('Name')).toHaveAttribute('readonly');
    expect(within(dialog).getByLabelText('Token')).toHaveValue('');
    expect(within(dialog).getByLabelText('Token')).toHaveAttribute('placeholder', 'Stored; leave empty to keep');
    expect(within(dialog).getByText('A CA is stored; leave empty to keep it.')).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save and test' }));
    await waitFor(() => expect(sent[`PUT ${base}/destinations/otel`]).toEqual([{
      protocol: 'otlp-http', endpoint: 'https://otel.example.com:4318', content: 'everything', ca: 'custom', auth: 'bearer',
    }]));
  });

  it('removes a stored client certificate', async () => {
    const { sent } = stubApi({
      [`GET ${base}`]: logging(destination('siem', {}, { clientCertificate: true })),
      [`PUT ${base}/destinations/siem`]: [202],
      [`POST ${base}/destinations/siem/test`]: [202],
    });
    render(<LoggingPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Edit siem' }));
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByText('A client certificate is stored')).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Remove' }));
    await userEvent.click(within(dialog).getByRole('button', { name: 'Keep it' }));
    await userEvent.click(within(dialog).getByRole('button', { name: 'Remove' }));
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save and test' }));
    await waitFor(() => expect(sent[`PUT ${base}/destinations/siem`]).toEqual([{
      protocol: 'syslog', endpoint: 'siem.example.com:6514', content: 'everything', ca: 'appliance', auth: 'none', clientCertificateChain: '',
    }]));
  });

  it('shows a field error from the appliance and keeps the dialog open', async () => {
    const { sent } = stubApi({
      [`GET ${base}`]: logging(),
      [`PUT ${base}/destinations/siem`]: [400, { code: 'invalid', field: 'endpoint', message: 'Enter host:port, such as siem.example.com:6514.' }],
    });
    render(<LoggingPage />);
    const dialog = await openAdd();
    await userEvent.type(within(dialog).getByLabelText('Name'), 'siem');
    await userEvent.type(within(dialog).getByLabelText('Endpoint'), 'siem');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save and test' }));
    expect(await within(dialog).findByText('Enter host:port, such as siem.example.com:6514.')).toBeInTheDocument();
    expect(within(dialog).getByLabelText('Endpoint')).toHaveAttribute('aria-invalid', 'true');
    expect(sent[`POST ${base}/destinations/siem/test`]).toBeUndefined();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
  });

  it('shows an error of a field the form has no place for above the form', async () => {
    stubApi({
      [`GET ${base}`]: logging(),
      [`PUT ${base}/destinations/siem`]: [400, { code: 'invalid', field: 'content', message: 'Choose everything or audit only.' }],
    });
    render(<LoggingPage />);
    const dialog = await openAdd();
    await userEvent.type(within(dialog).getByLabelText('Name'), 'siem');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save and test' }));
    expect(await within(dialog).findByText('Choose everything or audit only.')).toBeInTheDocument();
  });

  it('keeps the dialog open when the test after saving is refused', async () => {
    const { sent } = stubApi({
      [`GET ${base}`]: logging(),
      [`PUT ${base}/destinations/siem`]: [202],
      [`POST ${base}/destinations/siem/test`]: [409, { code: 'collector_not_ready', message: 'The log collector on this node does not accept records yet; try again in a minute.' }],
    });
    render(<LoggingPage />);
    const dialog = await openAdd();
    await userEvent.type(within(dialog).getByLabelText('Name'), 'siem');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save and test' }));
    expect(await within(dialog).findByText(/saved, but the test was not sent: The log collector/)).toBeInTheDocument();
    expect(within(dialog).getByLabelText('Name')).toHaveAttribute('readonly');
    expect(sent[`GET ${base}`]).toHaveLength(2);
  });

  it('keeps the name read-only while the destination is being saved', async () => {
    let answer: (reply: readonly [number]) => void = () => undefined;
    stubApi({
      [`GET ${base}`]: logging(),
      [`PUT ${base}/destinations/siem`]: () => new Promise((resolve) => { answer = resolve; }),
      [`POST ${base}/destinations/siem/test`]: [202],
    });
    render(<LoggingPage />);
    const dialog = await openAdd();
    const name = within(dialog).getByLabelText('Name');
    await userEvent.type(name, 'siem');
    expect(name).not.toHaveAttribute('readonly');
    await userEvent.click(within(dialog).getByRole('button', { name: 'Save and test' }));
    await waitFor(() => expect(name).toHaveAttribute('readonly'));
    answer([202]);
    await waitFor(() => expect(screen.queryByRole('dialog')).not.toBeInTheDocument());
  });

  it('tests a destination and shows a refusal', async () => {
    const message = 'The log collector on this node does not accept records yet; try again in a minute.';
    const { sent } = stubApi({
      [`GET ${base}`]: logging(destination('siem')),
      [`POST ${base}/destinations/siem/test`]: [409, { code: 'collector_not_ready', message }],
    });
    render(<LoggingPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Test siem' }));
    expect(await screen.findByText(message)).toBeInTheDocument();
    expect(sent[`POST ${base}/destinations/siem/test`]).toHaveLength(1);
  });

  it('tests a destination and reads the list again', async () => {
    const { sent } = stubApi({
      [`GET ${base}`]: logging(destination('siem')),
      [`POST ${base}/destinations/siem/test`]: [202],
    });
    render(<LoggingPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Test siem' }));
    await waitFor(() => expect(sent[`GET ${base}`]).toHaveLength(2));
  });

  it('deletes a destination after asking', async () => {
    const { sent } = stubApi({
      [`GET ${base}`]: logging(destination('siem')),
      [`DELETE ${base}/destinations/siem`]: [202],
    });
    render(<LoggingPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Delete siem' }));
    const dialog = screen.getByRole('dialog');
    expect(within(dialog).getByText('Records still buffered for this destination are dropped.')).toBeInTheDocument();
    await userEvent.click(within(dialog).getByRole('button', { name: 'Cancel' }));
    expect(sent[`DELETE ${base}/destinations/siem`]).toBeUndefined();
    await userEvent.click(screen.getByRole('button', { name: 'Delete siem' }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete' }));
    expect(sent[`DELETE ${base}/destinations/siem`]).toHaveLength(1);
    await waitFor(() => expect(sent[`GET ${base}`]).toHaveLength(2));
  });

  it('shows a refused delete', async () => {
    stubApi({
      [`GET ${base}`]: logging(destination('siem')),
      [`DELETE ${base}/destinations/siem`]: [409, { code: 'not_set_up', message: 'The appliance is not set up.' }],
    });
    render(<LoggingPage />);
    await userEvent.click(await screen.findByRole('button', { name: 'Delete siem' }));
    await userEvent.click(within(screen.getByRole('dialog')).getByRole('button', { name: 'Delete' }));
    expect(await screen.findByText('The appliance is not set up.')).toBeInTheDocument();
  });

  it('reads the list again in the background while there are destinations', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const replies = [
      logging(destination('siem', { state: 'pending' })),
      logging(destination('siem')),
      logging(destination('siem', { state: 'failing', error: 'connection refused' })),
    ];
    let reads = 0;
    const { mock } = stubApi({ [`GET ${base}`]: () => replies[Math.min(reads++, 2)] });
    render(<LoggingPage />);
    await screen.findByText('Waiting for the collector');
    await vi.advanceTimersByTimeAsync(11_000);
    expect(await screen.findByText('Delivering')).toBeInTheDocument();
    await vi.advanceTimersByTimeAsync(11_000);
    expect(await screen.findByText('connection refused')).toBeInTheDocument();
    expect(mock.mock.calls.map(([request]) => request.headers.get('X-Background-Refresh'))).toEqual([null, '1', '1']);
  });
});
