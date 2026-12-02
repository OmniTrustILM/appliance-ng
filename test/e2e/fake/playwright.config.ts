import { defineConfig } from '@playwright/test';

// The console served by Vite against a fake API that each test routes in the browser; no appliance is needed.
const port = 5199;

export default defineConfig({
  testDir: '.',
  forbidOnly: true,
  retries: 0,
  workers: 1,
  reporter: 'list',
  // A join moves on by one step per read of the page, every five seconds.
  timeout: 3 * 60_000,
  outputDir: '../test-results/fake',
  use: {
    browserName: 'chromium',
    baseURL: `http://localhost:${port}`,
    trace: 'off',
    video: 'off',
    screenshot: 'off',
  },
  webServer: {
    command: `npm run dev -- --port ${port} --strictPort`,
    cwd: '../../../web',
    url: `http://localhost:${port}/appliance/`,
    reuseExistingServer: false,
  },
});
