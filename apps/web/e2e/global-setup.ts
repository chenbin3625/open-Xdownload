import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { request, type FullConfig } from "@playwright/test";

export default async function setup(config: FullConfig) {
  const password = process.env.OPEN_XDOWNLOAD_PREVIEW_PASSWORD;
  if (!password) {
    throw new Error("OPEN_XDOWNLOAD_PREVIEW_PASSWORD is required to run E2E tests");
  }
  const username = process.env.OPEN_XDOWNLOAD_PREVIEW_USER ?? "preview";
  const allowSetup = process.env.OPEN_XDOWNLOAD_PREVIEW_ALLOW_SETUP === "1";

  const storageStatePath =
    typeof config.projects[0]?.use.storageState === "string"
      ? config.projects[0].use.storageState
      : process.env.OPEN_XDOWNLOAD_E2E_STORAGE_STATE ??
        path.join(os.tmpdir(), `open-xdownload-playwright-auth-${process.pid}.json`);

  const context = await request.newContext({ baseURL: config.projects[0]?.use.baseURL });
  try {
    const sessionResponse = await context.get("/api/auth/session");
    if (!sessionResponse.ok()) {
      throw new Error(`Failed to query auth session: HTTP ${sessionResponse.status()} ${await sessionResponse.text()}`);
    }
    const state = (await sessionResponse.json()) as { configured?: boolean };
    if (!state.configured && !allowSetup) {
      throw new Error(
        "Preview server is not configured; set OPEN_XDOWNLOAD_PREVIEW_ALLOW_SETUP=1 to opt in to automatic /api/auth/setup",
      );
    }
    const response = await context.post(state.configured ? "/api/auth/login" : "/api/auth/setup", {
      data: { username, password },
      headers: { "X-XDownload-Request": "1" },
    });
    if (!response.ok()) {
      throw new Error(`Preview authentication failed: HTTP ${response.status()} ${await response.text()}`);
    }
    const storageState = await context.storageState();
    await fs.writeFile(storageStatePath, JSON.stringify(storageState), { mode: 0o600 });
    await fs.chmod(storageStatePath, 0o600);
  } finally {
    await context.dispose();
  }
}
