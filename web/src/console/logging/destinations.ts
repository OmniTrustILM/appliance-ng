import type { components } from '../../api/schema';
import { timeOfDay } from './debug';

export type Destination = components['schemas']['LogDestination'];
export type DestinationRequest = components['schemas']['LogDestinationRequest'];
export type Protocol = Destination['protocol'];

/** The most destinations the appliance forwards its logs to. */
export const maxDestinations = 2;

export const protocolLabels: Record<Protocol, string> = {
  syslog: 'Syslog (RFC 5424, TLS)',
  'otlp-grpc': 'OTLP/gRPC',
  'otlp-http': 'OTLP/HTTP',
};

export const endpointPlaceholders: Record<Protocol, string> = {
  syslog: 'siem.example.com:6514',
  'otlp-grpc': 'otel.example.com:4317',
  'otlp-http': 'https://otel.example.com:4318',
};

export const contentLabels: Record<Destination['content'], string> = { everything: 'Everything', audit: 'Audit only' };

/** The lines that tell how the delivery to a destination goes. */
export function statusLines({ status }: Destination): { text: string; tone: 'muted' | 'danger' | 'warning' }[] {
  const lines: ReturnType<typeof statusLines> = [];
  if (status.state === 'pending') lines.push({ text: 'Waiting for the collector', tone: 'muted' });
  if (status.state === 'delivering') {
    lines.push({ text: 'Delivering', tone: 'muted' });
    if (status.lastDelivered) lines.push({ text: `Last delivered ${timeOfDay(status.lastDelivered)}`, tone: 'muted' });
  }
  if (status.state === 'failing') lines.push({ text: status.error || 'Delivery failing', tone: 'danger' });
  if (status.dropped > 0) lines.push({ text: `Buffer full, newest records dropped (${status.dropped})`, tone: 'warning' });
  if (status.testSent) lines.push({ text: status.testDelivered ? 'Test delivered' : 'Testing…', tone: 'muted' });
  return lines;
}

/** The values of the destination form; secrets live only as long as the form. */
export type FormValues = {
  name: string;
  protocol: Protocol;
  endpoint: string;
  content: Destination['content'];
  ca: Destination['ca'];
  caCertificate: string;
  clientCertificateChain: string;
  clientKey: string;
  removeClientCertificate: boolean;
  auth: Destination['auth'];
  token: string;
  username: string;
  password: string;
};

export function formValues(editing?: Destination): FormValues {
  return {
    name: editing?.name ?? '',
    protocol: editing?.protocol ?? 'syslog',
    endpoint: editing?.endpoint ?? '',
    content: editing?.content ?? 'everything',
    ca: editing?.ca ?? 'appliance',
    caCertificate: '',
    clientCertificateChain: '',
    clientKey: '',
    removeClientCertificate: false,
    auth: editing?.auth ?? 'none',
    token: '',
    username: '',
    password: '',
  };
}

/** The request of the form's values: secrets left empty are left out, so the stored ones are kept. */
export function requestOf(v: FormValues): DestinationRequest {
  const otlp = v.protocol !== 'syslog';
  const auth = otlp ? v.auth : 'none';
  const request: DestinationRequest = { protocol: v.protocol, endpoint: v.endpoint.trim(), content: v.content, ca: v.ca, auth };
  const given = (value: string) => (value.trim() ? value : undefined);
  if (v.ca === 'custom') request.caCertificate = given(v.caCertificate);
  if (v.removeClientCertificate) {
    request.clientCertificateChain = '';
  } else {
    request.clientCertificateChain = given(v.clientCertificateChain);
    request.clientKey = given(v.clientKey);
  }
  if (auth === 'bearer') request.token = given(v.token);
  if (auth === 'basic') {
    request.username = given(v.username);
    request.password = given(v.password);
  }
  return request;
}
