import path from 'node:path';
import { defineConfig, devices } from '@playwright/test';
import { BACKEND_PORT, DTS_ADMIN_WEB_PORT, DTS_PORT, DTS_WEB_PORT, MOCK_PORT, MOCK_URL, MARATHON_KEY, WEB_PORT } from './e2e/env';

const ci = !!process.env['CI'];
const srcRoot = path.resolve(__dirname, '..');

// Runs the whole stack: Go mockserver (replaying the committed fixtures), Go backend,
// and the Angular dev server proxying /ws to that backend.
export default defineConfig({
  testDir: './e2e',
  testMatch: '**/*.e2e.ts',
  fullyParallel: false,
  workers: 1,
  timeout: 60_000,
  expect: { timeout: 15_000 },
  retries: ci ? 1 : 0,
  reporter: ci ? [['list'], ['html', { open: 'never' }]] : 'list',
  use: { baseURL: `http://localhost:${WEB_PORT}`, trace: 'retain-on-failure' },
  projects: [
    { name: 'chromium', use: { ...devices['Desktop Chrome'] } },
    // The DTS pages run in every browser and on a phone, on demand: DTS_BROWSERS=1 npx playwright test dts- --project=firefox
    ...(process.env['DTS_BROWSERS']
      ? [
          { name: 'dts-phone', testMatch: '**/dts-*.e2e.ts', use: { ...devices['Pixel 7'] } },
          { name: 'firefox', testMatch: '**/dts-*.e2e.ts', use: { ...devices['Desktop Firefox'] } },
          { name: 'webkit', testMatch: '**/dts-*.e2e.ts', use: { ...devices['Desktop Safari'] } },
          { name: 'iphone', testMatch: '**/dts-*.e2e.ts', use: { ...devices['iPhone 14'] } },
          { name: 'msedge', testMatch: '**/dts-*.e2e.ts', use: { ...devices['Desktop Edge'], channel: 'msedge' } },
        ]
      : []),
  ],
  webServer: [
    {
      command: 'go run .',
      cwd: path.join(srcRoot, 'mockserver'),
      url: `${MOCK_URL}/api/matches`,
      reuseExistingServer: !ci,
      env: {
        MOCKSERVER_LISTEN_ADDR: `:${MOCK_PORT}`,
        MOCKSERVER_DATA_SAMPLE_DIRECTORY: path.join(__dirname, 'e2e/fixtures/matches'),
        MOCKSERVER_DATA_GENERATE: 'false', // only the fixtures, whatever the shell or the container sets
        MOCKSERVER_DATA_SAMPLE_INTERVAL: '1.5',
        MOCKSERVER_DATA_EXPIRE_AFTER: '0', // the tests keep the last sample of a competition for as long as they need
      },
    },
    {
      command: 'go run ./cmd/server',
      cwd: path.join(srcRoot, 'backend/src'),
      port: BACKEND_PORT,
      reuseExistingServer: !ci,
      env: {
        BACKEND_LISTEN_ADDR: `:${BACKEND_PORT}`,
        BACKEND_LIVE_RESULTS_BASE_URL: MOCK_URL,
        BACKEND_LIVE_RESULTS_INTERVAL_NOT_STARTED: '0.5',
        BACKEND_LIVE_RESULTS_INTERVAL_MASS_START: '0.5',
        BACKEND_LIVE_RESULTS_INTERVAL_DISTANCE: '0.5',
        BACKEND_IDLE_GRACE_SECONDS: '0.5',
        BACKEND_LIVE_RESULTS_HOLD_SECONDS: '0', // a test that restarts a replay sees the reset after a few replies
        BACKEND_MAX_CLIENTS_PER_IP: '1000', // every test page connects from this one address
        BACKEND_CONNECTS_PER_MINUTE: '100000',
        BACKEND_CONNECT_BURST: '1000',
        BACKEND_MARATHON_LIVE_RESULTS_API_KEY: MARATHON_KEY,
      },
    },
    {
      command: 'go run ./cmd/dts',
      cwd: path.join(srcRoot, 'dts'),
      port: DTS_PORT,
      reuseExistingServer: !ci,
      env: {
        DTS_LISTEN_ADDR: `:${DTS_PORT}`,
        DTS_DATA_DIR: path.join(__dirname, 'test-results/dts-data'),
        DTS_TIMEZONE: 'Local',
        DTS_ADMIN_SECRET: 'dev-admin-secret',
        DTS_CREATES_PER_HOUR: '100000',
        DTS_CREATES_BURST: '100000',
      },
    },
    {
      // the DTS pages are their own application; the dashboard dev server proxies /dts/ to it
      command: `npx ng serve dts --host 127.0.0.1 --port ${DTS_WEB_PORT}`,
      cwd: __dirname,
      url: `http://127.0.0.1:${DTS_WEB_PORT}/dts/`,
      reuseExistingServer: !ci,
      timeout: 180_000,
    },
    {
      // the management pages are another application; the dashboard dev server proxies /dts-admin/ to it
      command: `npx ng serve dts-admin --host 127.0.0.1 --port ${DTS_ADMIN_WEB_PORT}`,
      cwd: __dirname,
      url: `http://127.0.0.1:${DTS_ADMIN_WEB_PORT}/dts-admin/`,
      reuseExistingServer: !ci,
      timeout: 180_000,
    },
    {
      command: `npx ng serve dashboard --port ${WEB_PORT} --proxy-config e2e/proxy.conf.json`,
      cwd: __dirname,
      url: `http://localhost:${WEB_PORT}`,
      reuseExistingServer: !ci,
      timeout: 180_000,
    },
  ],
});
