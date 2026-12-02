// A fake appliance API for the console in the browser: a signed-in session and a cluster that nodes join.
import type { Page, Route } from '@playwright/test';

const GB = 1024 ** 3;
const base = '/appliance/api/v1';

type JoiningNode = { hostName: string; setupAddress: string; address?: string; role?: string; step?: string };
type ClusterNode = Record<string, unknown> & { hostName: string; role: string };

const steps = { voting: ['configure', 'install', 'etcd', 'ready', 'copies', 'done'], worker: ['configure', 'install', 'ready', 'done'] };

function node(hostName: string, address: string, role: string): ClusterNode {
  return {
    hostName, role, address, ready: true, etcdHealthy: role === 'voting', talos: 'v1.14.5', kubernetes: 'v1.37.1', cpus: 4,
    memoryBytes: 16 * GB, dataVolume: { sizeBytes: 100 * GB, freeBytes: 80 * GB, lowSpace: false }, tags: [], copyBehind: false,
    configPending: false,
  };
}

/** The fake appliance's cluster: one node with a virtual and a console address in use until nodes are added. */
export class FakeCluster {
  nodes: ClusterNode[] = [node('ilm1.example.com', '192.0.2.11', 'voting')];
  join?: { startedAt: string; nodes: JoiningNode[] };

  /** Moves the join on by one step of the node whose turn it is, recording a node once it is done. */
  private advance() {
    const current = this.join?.nodes.find((n) => n.step !== 'done');
    if (!current) return;
    current.role ??= this.nodes.filter((n) => n.role === 'voting').length < 3 ? 'voting' : 'worker';
    const order = steps[current.role as keyof typeof steps];
    current.step = order[order.indexOf(current.step ?? '') + 1];
    if (current.step === 'done') {
      this.nodes.push(node(current.hostName, current.address?.split('/')[0] ?? '', current.role));
    }
  }

  state() {
    this.advance();
    return {
      address: { virtual: '192.0.2.100', console: '192.0.2.101' }, holder: 'ilm1.example.com', consoleHolder: 'ilm1.example.com',
      leader: 'ilm1.example.com', databasePrimary: 'ilm1.example.com',
      addressChange: { address: { virtual: '192.0.2.100', console: '192.0.2.101' }, step: 'done', startedAt: '2026-11-30T10:00:00Z' },
      health: { type: 'ClusterHealthy', status: 'True', reason: 'Ready', message: 'every node is ready and in step' },
      nodes: this.nodes, ...(this.join && { join: this.join }),
    };
  }

  add(body: { nodes: { address: string; hostName: string; staticAddress?: string }[] }) {
    this.join = {
      startedAt: new Date().toISOString(),
      nodes: body.nodes.map((n) => ({ hostName: n.hostName, setupAddress: n.address, address: n.staticAddress })),
    };
  }
}

/** The fingerprint and what a fresh appliance at address reports. */
function probe(address: string) {
  const last = address.split('.').pop();
  return {
    fingerprint: `AB:CD:${last}:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC`,
    info: {
      release: '1.4.0', arch: 'amd64', installed: false, cpus: 4, memoryBytes: 16 * GB, link: 'enp0s1',
      disks: [{ devPath: '/dev/vda', sizeBytes: 100 * GB, system: true, empty: true, data: true }],
      network: { hostName: `ilm${last}.example.com`, address: `192.0.2.${last}/24`, gateway: '192.0.2.1' },
    },
  };
}

/** Answers the console's API requests on page from cluster; other requests are answered 404. */
export async function fakeApi(page: Page, cluster: FakeCluster) {
  const json = (route: Route, status: number, body?: unknown) =>
    route.fulfill({ status, contentType: 'application/json', body: body === undefined ? '' : JSON.stringify(body) });
  await page.route(`**${base}/**`, async (route) => {
    const request = route.request();
    const key = `${request.method()} ${new URL(request.url()).pathname.slice(base.length)}`;
    switch (key) {
      case 'GET /session':
        return json(route, 200, { user: 'admin', csrfToken: 'token' });
      case 'GET /cluster':
        return json(route, 200, cluster.state());
      case 'POST /cluster/nodes/fingerprint':
        return json(route, 200, { fingerprint: probe((request.postDataJSON() as { address: string }).address).fingerprint });
      case 'POST /cluster/nodes/probe': {
        const body = request.postDataJSON() as { address: string; fingerprint: string };
        const result = probe(body.address);
        if (body.fingerprint !== result.fingerprint) return json(route, 409, { code: 'fingerprint_changed', message: 'The fingerprint changed.' });
        return json(route, 200, result);
      }
      case 'POST /cluster/nodes':
        cluster.add(request.postDataJSON());
        return json(route, 202);
      default:
        return json(route, 404, { code: 'not_found', message: 'Not found.' });
    }
  });
}
