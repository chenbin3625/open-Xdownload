import fs from "node:fs/promises";
import { request, type FullConfig } from "@playwright/test";

export default async function teardown(config: FullConfig) {
  const storageStatePath =
    typeof config.projects[0]?.use.storageState === "string"
      ? config.projects[0].use.storageState
      : process.env.OPEN_XDOWNLOAD_E2E_STORAGE_STATE;
  if (!storageStatePath) return;

  try {
    await fs.access(storageStatePath);
  } catch {
    return;
  }

  const context = await request.newContext({
    baseURL: config.projects[0]?.use.baseURL,
    storageState: storageStatePath,
  });
  try {
    await context.post("/api/auth/logout", {
      headers: { "X-XDownload-Request": "1" },
    });
  } catch {
    // Best-effort logout during teardown; always remove the ephemeral state file below.
  } finally {
    await context.dispose();
    await fs.rm(storageStatePath, { force: true });
  }
}
