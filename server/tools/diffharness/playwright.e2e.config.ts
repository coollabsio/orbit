// The web e2e tests with the API behind the diffharness recording proxy. record-e2e.sh runs it.
import { defineConfig, devices } from '@playwright/test'

const web = process.env.DIFFH_WEB_PORT ?? '25830'
const proxy = process.env.DIFFH_PROXY_PORT ?? '25831'

export default defineConfig({
  testDir: '../../../apps/web/e2e',
  timeout: 90_000,
  outputDir: process.env.DIFFH_E2E_OUTPUT ?? '/tmp/diffh-e2e-results',
  // One worker: the scenario is one timeline, and parallel tests would interleave in it.
  workers: 1,
  use: {
    baseURL: `http://127.0.0.1:${web}`,
    permissions: ['clipboard-read', 'clipboard-write'],
    launchOptions: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE
      ? { executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE }
      : undefined,
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
  webServer: {
    command: `VITE_API_PROXY=http://127.0.0.1:${proxy} bun run dev -- --host 127.0.0.1 --port ${web} --strictPort`,
    cwd: '../../../apps/web',
    url: `http://127.0.0.1:${web}`,
    reuseExistingServer: false,
  },
})
