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

/** What a node action is called while it runs. */
const actionVerbs: Record<string, string> = {
  drain: 'Draining',
  undrain: 'Undraining',
  reboot: 'Rebooting',
  shutdown: 'Shutting down',
  remove: 'Removing',
  replace: 'Replacing',
  shutdownCluster: 'Shutting down the cluster',
};

export function actionVerbText(action: string) {
  return actionVerbs[action] ?? action;
}

/** What a finished node action did to its node. */
const actionDone: Record<string, string> = {
  drain: 'is drained',
  undrain: 'is back in service',
  reboot: 'was restarted',
  shutdown: 'is shut down',
  remove: 'was removed from the cluster',
  replace: 'was replaced: its etcd member and Kubernetes node are gone. Add the new node to take its place',
};

export function actionDoneText(action: string) {
  return actionDone[action] ?? 'is done';
}

/** What a node action does at each step. */
const actionSteps: Record<string, string> = {
  switchover: 'moving the database primary to another node',
  cordon: 'marking the node unschedulable',
  evict: 'evicting the pods',
  copies: "moving the platform's copies away",
  etcd: 'removing the etcd member',
  reset: 'resetting the node',
  reboot: 'waiting for the node to restart',
  shutdown: 'shutting the node down',
  node: 'deleting the Kubernetes node',
  entry: 'removing the node from the cluster',
  uncordon: 'making the node schedulable again',
  workers: 'shutting the workers down',
  voting: 'shutting the voting nodes down',
};

export function actionStepText(step: string) {
  return actionSteps[step] ?? step;
}

const actionFailures: Record<string, string> = {
  majorityAtRisk: 'Another voting node went down meanwhile, so going on would stop the cluster. Bring that node back, then try again.',
  switchoverFailed: 'The database primary did not move to a replica in time. Check that a database replica is ready on another node, then try again.',
  drainTimedOut: 'Pods were not evicted within 10 minutes, so a PodDisruptionBudget may hold them. The node stays cordoned: free the pods, then try again.',
  nodeUnreachable: 'The node did not answer. Check that it is up and reachable, or replace it if it will not come back.',
  notReady: 'The node did not get ready again in time. Check its console.',
  resetFailed: 'The node could not be reset. If it will not come back, replace it.',
  copiesFailed: "The platform's copies could not be moved off the node. Check the database and the message broker, then try again.",
};

/** Why a node action stopped at its step. */
export function actionFailureText(failure: string) {
  return actionFailures[failure] ?? 'The action failed; the manager log has the details.';
}

const actionRefusals: Record<string, string> = {
  majority_at_risk: 'Another voting node is down, or this would leave too few voting nodes to keep the cluster running. Bring the other node back first.',
  node_action: 'Another action on a node is running. Wait until it is done.',
  busy: 'Another long operation is running, such as a backup, a restore or an update. Wait until it is done.',
  address_changing: 'The cluster address is changing. Wait until it is done.',
  joining: 'Nodes are joining the cluster. Wait until they have joined.',
  node_up: 'The node is up. Replace is for a node that is down and will not come back; remove it instead.',
  database_on_node:
    'The node holds the only database instance, which cannot move off it. Remove the other node instead, or, if the node is lost, restore a backup onto a fresh appliance.',
  cbom_store_on_node:
    'The node holds the CBOM store, whose data would be lost with it, and the appliance cannot move it. Take a backup and switch the CBOM repository to external storage first.',
  hsm_key_data_on_node:
    'The node holds the key data of an nShield HSM profile, which backups do not include and which would be lost with it. To go on, remove the nShield profile first, giving up its key data.',
  replacement_pending:
    'A voting node was replaced and its replacement has not joined yet. Add it first; until then the cluster keeps its size for it.',
  talos_unavailable: 'Talos did not answer, so the cluster cannot be checked. Try again in a few minutes.',
  unknown_node: 'The node is no longer in the cluster. Reload the page.',
  not_bootstrapped: 'The appliance is not a cluster yet.',
};

/** Why an action was refused, by the code of the refusal; without text for it, the message the appliance gave. */
export function actionRefusalText(code: string | undefined, message?: string) {
  return (code && actionRefusals[code]) || message || 'The appliance could not process the request.';
}
