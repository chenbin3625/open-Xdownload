import crypto from "node:crypto";
import os from "node:os";
import path from "node:path";
import { defineConfig } from "@playwright/test";

const storageStatePath =
  process.env.OPEN_XDOWNLOAD_E2E_STORAGE_STATE ||
  (process.env.OPEN_XDOWNLOAD_E2E_STORAGE_STATE = path.join(
    os.tmpdir(),
    `open-xdownload-playwright-auth-${process.pid}-${crypto.randomUUID()}.json`,
  ));
const useNoSandbox = Boolean(process.env.CI) || process.getuid?.() === 0;

export default defineConfig({
  testDir: "e2e",
  timeout: 60_000,
  expect: { timeout: 10_000 },
  fullyParallel: false,
  workers: 1,
  globalSetup: "./e2e/global-setup.ts",
  globalTeardown: "./e2e/global-teardown.ts",
  reporter: [["list"], ["html", { outputFolder: "playwright-report", open: "never" }]],
  use: {
    baseURL: process.env.OPEN_XDOWNLOAD_PREVIEW_URL ?? "http://127.0.0.1:8787",
    trace: "retain-on-failure",
    storageState: storageStatePath,
    screenshot: "only-on-failure",
    ...(useNoSandbox ? { launchOptions: { args: ["--no-sandbox"] } } : {}),
  },
  projects: [
    { name: "desktop-zh", use: { viewport: { width: 1440, height: 1000 }, locale: "zh-CN" } },
    { name: "desktop-en", use: { viewport: { width: 1440, height: 1000 }, locale: "en-US" } },
    { name: "tablet-zh", use: { viewport: { width: 820, height: 1180 }, locale: "zh-CN" } },
    { name: "tablet-en", use: { viewport: { width: 820, height: 1180 }, locale: "en-US" } },
    { name: "mobile-zh", use: { viewport: { width: 390, height: 844 }, locale: "zh-CN", isMobile: true, hasTouch: true } },
    { name: "mobile-en", use: { viewport: { width: 390, height: 844 }, locale: "en-US", isMobile: true, hasTouch: true } },
  ],
});
