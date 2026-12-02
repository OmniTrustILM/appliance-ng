/** What a joining node does at each step. */
const joinSteps: Record<string, string> = {
  configure: 'sending its configuration',
  install: 'installing and starting',
  etcd: 'joining etcd',
  ready: 'getting ready',
  copies: "copying the leader's files",
  sizing: 'sizing the platform for three voting nodes',
};

export function joinStepText(step: string) {
  return joinSteps[step] ?? step;
}

const joinFailures: Record<string, string> = {
  invalidCode: "The setup code was refused. Take it from the node's console and add the node again.",
  fingerprintChanged: 'The node presented another certificate than the confirmed one. Check its console and add it again.',
  nodeTooOld: "The appliance cannot join a cluster. Boot it from an appliance image of the cluster's release.",
  nodeNotFresh: 'The node is not waiting in setup. Reset or reinstall it, then add it again.',
  nodeBusy: "The node's setup is open elsewhere. Close it there, then add the node again.",
  nodeUnreachable: 'The node did not answer at its setup address.',
  releaseMismatch: "The node runs another release. Boot it from the ISO of the cluster's release.",
  configTooLarge:
    'The configuration with the trusted CA certificates and registry credentials is larger than the node takes, so it was not sent. Remove trusted CAs that are not needed, then add the node again.',
  interrupted: "The manager changed before the node's turn and did not keep its setup code. Add the node again.",
  joinTimedOut: 'The node did not join in time and the join was undone. Reset the node (wipe its disk) before adding it again.',
  joinStalledAfterPromotion:
    'The node joined etcd but did not get healthy. It stays in the cluster, which may need it for its majority: bring the node back, or restore the latest backup.',
  notReady: 'The node did not get ready in time.',
  copiesBehind: "The node joined, but the leader's files were not copied to it in time; copying goes on in the background.",
  platformNotSized:
    'The node joined, but the platform was not sized for three voting nodes in time; the manager goes on applying it.',
};

/** Why a node failed to join; a node of another release is told the release the cluster runs, when known. */
export function joinFailureText(failure: string, release?: string) {
  if (failure === 'releaseMismatch' && release) return `The node runs another release. Boot it from the ISO of release ${release}.`;
  return joinFailures[failure] ?? 'The node could not join; the manager log has the details.';
}

const addressSteps: Record<string, string> = {
  announce: 'announcing the address',
  reachable: 'waiting until the addresses answer',
  endpoint: 'giving every node the address, which restarts the API servers',
  ready: 'waiting until the appliance is ready again',
};

export function addressStepText(step: string) {
  return addressSteps[step] ?? step;
}

const addressFailures: Record<string, string> = {
  addressUnreachable: "The virtual or the console address was not announced or did not answer. Check that both are free in the voting nodes' network.",
  noConsoleAddress: 'The virtual address has no console address. Set the cluster address again with a console address.',
  notReady: 'The appliance did not get ready again after the API servers restarted.',
};

export function addressFailureText(failure: string) {
  return addressFailures[failure] ?? 'The change failed; the manager log has the details.';
}
