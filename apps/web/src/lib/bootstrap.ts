import type { QueryClient } from "@tanstack/react-query";
import {
  archiveScheduleQueryRoot,
  configQueryRoot,
  dashboardMetaQueryRoot,
  jobsQueryRoot,
  type AppConfig,
  type ArchiveSchedule,
  type DashboardMeta,
  type JobsPage,
  type LoginSession,
} from "./api";

export type AppBootstrap = {
  jobs?: JobsPage;
  meta?: DashboardMeta;
  schedules?: ArchiveSchedule[];
  config?: AppConfig;
  session?: LoginSession;
};

function isLoginSession(value: unknown): value is LoginSession {
  if (!value || typeof value !== "object") {
    return false;
  }
  const session = value as Partial<LoginSession>;
  return typeof session.configured === "boolean" && typeof session.authenticated === "boolean";
}

function isJobsPage(value: unknown): value is JobsPage {
  if (!value || typeof value !== "object") {
    return false;
  }
  const page = value as Partial<JobsPage>;
  return Array.isArray(page.items) && typeof page.page === "number" && typeof page.pageSize === "number";
}
function isFiniteNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value);
}

export function isDashboardMeta(value: unknown): value is DashboardMeta {
  if (!value || typeof value !== "object") {
    return false;
  }
  const meta = value as Partial<DashboardMeta>;
  const stats = meta.stats;
  if (!stats || typeof stats !== "object") {
    return false;
  }
  return (
    isFiniteNumber(stats.total) &&
    isFiniteNumber(stats.active) &&
    isFiniteNumber(stats.completed) &&
    isFiniteNumber(stats.failed) &&
    isFiniteNumber(stats.withErrors) &&
    isFiniteNumber(meta.failedTweetCount)
  );
}

function isAppConfig(value: unknown): value is AppConfig {
  return Boolean(value && typeof value === "object" && typeof (value as AppConfig).downloadDir === "string");
}

export function parseAppBootstrap(text: string | null | undefined): AppBootstrap | null {
  if (!text) {
    return null;
  }
  try {
    const parsed = JSON.parse(text) as AppBootstrap;
    if (!parsed || typeof parsed !== "object") {
      return null;
    }
    const jobs = isJobsPage(parsed.jobs) ? parsed.jobs : undefined;
    const meta = isDashboardMeta(parsed.meta) ? parsed.meta : undefined;
    const config = isAppConfig(parsed.config) ? parsed.config : undefined;
    const schedules = Array.isArray(parsed.schedules) ? parsed.schedules : undefined;
    const session = isLoginSession(parsed.session) ? parsed.session : undefined;
    if (!jobs && !meta && !schedules && !config && !session) {
      return null;
    }
    return session ? { jobs, meta, schedules, config, session } : { jobs, meta, schedules, config };
  } catch {
    return null;
  }
}

export function takeAppBootstrap(): AppBootstrap | null {
  if (typeof document === "undefined") {
    return null;
  }
  const node = document.getElementById("app-bootstrap");
  const parsed = parseAppBootstrap(node?.textContent);
  node?.remove();
  return parsed;
}

export function hydrateAppQueries(
  client: QueryClient,
  bootstrap: AppBootstrap,
  page: number,
  pageSize: number,
) {
  if (bootstrap.config) {
    client.setQueryData(configQueryRoot, bootstrap.config);
  }
  if (bootstrap.meta) {
    client.setQueryData(dashboardMetaQueryRoot, bootstrap.meta);
  }
  if (bootstrap.schedules) {
    client.setQueryData(archiveScheduleQueryRoot, bootstrap.schedules);
  }
  if (bootstrap.jobs && bootstrap.jobs.page === page && bootstrap.jobs.pageSize === pageSize) {
    client.setQueryData([...jobsQueryRoot, page, pageSize, "all", "all", ""], bootstrap.jobs);
  }
}
