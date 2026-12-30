import { defineConfig } from "@playwright/test";

// Connect only to an already-running yumme-server; never spawn a dev server or save credentialed artifacts.
export default defineConfig({
  testDir: "./e2e",
  fullyParallel: false,
  workers: 1,
  use: {
    baseURL: process.env.YUMME_E2E_BASE_URL ?? "http://127.0.0.1:8080",
    screenshot: "off",
    video: "off",
    trace: "off",
  },
  projects: [
    // Bare-instance specs expect oauth_enabled=true and zero configured environments.
    {
      name: "chromium",
      use: { browserName: "chromium" },
      testIgnore: [/admin-settings-oidc\.spec\.ts/, /environments-deployments\.spec\.ts/, /(?:^|[\\/])v040-[^\\/]*\.spec\.ts$/],
    },
    // Toggles global OAuth/OIDC runtime settings and restores defaults before the next stage.
    {
      name: "chromium-global-settings",
      use: { browserName: "chromium" },
      testMatch: /admin-settings-oidc\.spec\.ts/,
      dependencies: ["chromium"],
    },
    // Registers cluster/registry and creates environments (default environment cannot be deleted).
    {
      name: "chromium-environments",
      use: { browserName: "chromium" },
      testMatch: /environments-deployments\.spec\.ts/,
      dependencies: ["chromium-global-settings"],
    },
    {
      name: "chromium-v040",
      use: { browserName: "chromium", extraHTTPHeaders: { "X-Forwarded-For": "198.51.100.40" } },
      testMatch: /(?:^|[\\/])v040-[^\\/]*\.spec\.ts$/,
      dependencies: ["chromium-environments"],
    },
  ],
});
