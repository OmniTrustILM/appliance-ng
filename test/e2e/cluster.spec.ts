// How the Cluster page shows the protection of the node's volumes: run.sh runs it once the recovery kit is confirmed,
// with E2E_ENCRYPTION tpm or node-key, as the node sealed its volumes.
import { expect } from '@playwright/test';
import { input, signIn, test } from './appliance';

const NOT_PROTECTED = 'disk not protected against theft of the virtual disk';

test('node encryption', async ({ console: page }) => {
  const encryption = input('E2E_ENCRYPTION');
  await signIn(page);
  await page.getByRole('navigation', { name: 'Console' }).getByRole('link', { name: 'Cluster', exact: true }).click();
  const row = page.getByRole('row').filter({ hasText: input('E2E_HOST_NAME') });
  if (encryption === 'tpm') {
    await expect(row.getByText('TPM', { exact: true })).toBeVisible();
    await expect(row).not.toContainText(NOT_PROTECTED);
  } else {
    await expect(row.getByText('Node key', { exact: true })).toBeVisible();
    await expect(row).toContainText(NOT_PROTECTED);
  }
});
