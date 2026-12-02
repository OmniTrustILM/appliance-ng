// The Cluster page against the fake API: two fresh appliances join one after the other.
import { expect, test, type Locator } from '@playwright/test';
import { fakeApi, FakeCluster } from './api';

async function enterNode(dialog: Locator, address: string) {
  await dialog.getByLabel('Setup address').fill(address);
  await dialog.getByRole('button', { name: 'Reach the node' }).click();
  await expect(dialog.getByText(/presents the certificate fingerprint/)).toBeVisible();
  await dialog.getByLabel('Setup code').fill('ABCDE-FGHJK');
  await expect(dialog.getByRole('button', { name: 'Continue' })).toBeDisabled();
  await dialog.getByLabel(/the fingerprint matches/i).check();
  await dialog.getByRole('button', { name: 'Continue' }).click();
}

test('add two nodes', async ({ page }, info) => {
  const cluster = new FakeCluster();
  await fakeApi(page, cluster);
  await page.goto('/appliance/cluster');
  await expect(page.getByRole('heading', { name: 'Cluster', exact: true })).toBeVisible();
  await expect(page.getByRole('row')).toHaveCount(2);
  await expect(page.getByRole('region', { name: 'Cluster address' }))
    .toContainText("Point ILM's host name at 192.0.2.100 and the console's own host name at 192.0.2.101");
  await page.screenshot({ path: info.outputPath('cluster-one-node.png'), fullPage: true });

  await page.getByRole('button', { name: 'Add node' }).click();
  const dialog = page.getByRole('dialog', { name: 'Add nodes' });
  await enterNode(dialog, '192.0.2.12');
  await expect(dialog.getByLabel('Host name')).toHaveValue('ilm12.example.com');
  await expect(dialog.getByText(/joins as the second voting node/)).toBeVisible();
  await dialog.getByRole('button', { name: 'Add another node' }).click();
  await enterNode(dialog, '192.0.2.13');
  await expect(dialog.getByText(/joins as the third voting node/)).toBeVisible();
  await expect(dialog.getByText(/interrupts ILM for about a minute/)).toBeVisible();
  await page.screenshot({ path: info.outputPath('add-node-details.png') });
  await dialog.getByRole('button', { name: 'Add 2 nodes' }).click();

  // The page reads the cluster every five seconds; each read moves the fake join on by one step.
  await expect(dialog.getByText('ilm13.example.com (voting node) joined the cluster.')).toBeVisible({ timeout: 90_000 });
  await expect(dialog.getByText('ilm12.example.com (voting node) joined the cluster.')).toBeVisible();
  await page.screenshot({ path: info.outputPath('add-node-progress.png') });
  await dialog.getByRole('button', { name: 'Close' }).click();
  await expect(page.getByRole('row')).toHaveCount(4);
  await expect(page.getByText(/two voting nodes/)).toHaveCount(0);
  await page.screenshot({ path: info.outputPath('cluster-three-nodes.png'), fullPage: true });
});
