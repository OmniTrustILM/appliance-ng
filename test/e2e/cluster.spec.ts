// How the Cluster page shows the protection of the node's volumes: run.sh runs it once the recovery kit is confirmed,
// with E2E_ENCRYPTION tpm or node-key, as the node sealed its volumes.
import { expect } from '@playwright/test';
import { input, signIn, test } from './appliance';

const NOT_PROTECTED = 'disk not protected against theft of the virtual disk';

test('node encryption', async ({ console: page }) => {
  const encryption = input('E2E_ENCRYPTION');
  await signIn(page);
  await page.getByRole('navigation', { name: 'Console' }).getByRole('link', { name: 'Cluster', exact: true }).click();
  const toggle = page.getByRole('button', { name: `Show details of ${input('E2E_HOST_NAME')}`, exact: true });
  await toggle.click();
  const details = page.locator(`[id="${await toggle.getAttribute('aria-controls')}"]`);
  if (encryption === 'tpm') {
    await expect(details.getByText('TPM', { exact: true })).toBeVisible();
    await expect(details).not.toContainText(NOT_PROTECTED);
  } else {
    await expect(details.getByText('Node key', { exact: true })).toBeVisible();
    await expect(details).toContainText(NOT_PROTECTED);
  }
});
