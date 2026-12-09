import type { components } from '../../api/schema';

export type HsmProfile = components['schemas']['HsmProfile'];

const unavailableReasons: Record<string, string> = {
  NotRendered: 'The connector is not created yet.',
  NodeNotInSpec: 'The profile names no node of the appliance.',
  NodeNotInCluster: 'The node is not in the cluster. Edit the profile to place it on another node.',
  DeviceAbsent: 'The device is not plugged in or not seen by the node.',
  ConnectorNotReady: 'The connector is not ready: it is starting, or its node is down or being updated.',
  TokenNotPresent: 'The connector does not publish the token.',
};

/** Why a profile is unavailable, in plain words. */
export function unavailableText(reason?: string) {
  return (reason && unavailableReasons[reason]) || 'The profile is not available.';
}

const testFailures: Record<string, string> = {
  not_running: 'The connector is not running.',
  rolling_out: 'The connector is still moving to the saved settings. Test again in a minute.',
  unreachable: 'The token status could not be read from the connector.',
  token_down: 'The token is not up.',
  no_pin: 'No PIN is stored for the profile.',
  no_token: 'The connector does not publish exactly one token.',
  generate: 'Generating the key failed.',
  sign: 'Signing with the generated key failed.',
  destroy: 'The generated key could not be destroyed; a key labelled appliance-self-test is left on the token.',
};

/** The words for the result of a test. */
export function testResultText(result: components['schemas']['HsmTestResult']) {
  if (result.ok) return `The token is ${result.token}.`;
  const failure = (result.reason && testFailures[result.reason]) || 'The test failed.';
  return result.token ? `${failure} The token is ${result.token}.` : failure;
}

/** The badge of a profile's state: unchecked until the manager has observed it. */
export function stateBadge(profile: HsmProfile) {
  if (!profile.status) return { tone: 'muted', label: 'Not checked yet' } as const;
  return profile.status.available ? { tone: 'ok', label: 'Available' } as const : { tone: 'bad', label: 'Unavailable' } as const;
}

/** Where a profile runs, in words. */
export function placementText(profile: HsmProfile) {
  const kind = profile.kind === 'usb' ? 'USB' : 'Network';
  const vendor = profile.vendor === 'yubihsm' ? 'YubiHSM' : 'SoftHSM (test token)';
  if (profile.kind === 'usb') return `${kind}, ${vendor}, on node ${profile.node}`;
  const nodes = profile.nodeTag ? 'on nodes tagged ' + profile.nodeTag : 'on any node';
  return `${kind}, ${vendor}, ${nodes}`;
}
