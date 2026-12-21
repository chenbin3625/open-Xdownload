import type { DashboardStats, Job } from "./api";

export const cancelableStatuses: Job["status"][] = ["pending", "resolving", "downloading"];
export const retryableStatuses: Job["status"][] = ["failed", "canceled", "completed", "completed_with_errors"];

export function jobStatusBucket(status: Job["status"]) {
  if (cancelableStatuses.includes(status)) return "active";
  if (status === "completed") return "completed";
  if (status === "failed") return "failed";
  if (status === "completed_with_errors") return "with_errors";
  return "idle";
}

export type JobStatusBucket = ReturnType<typeof jobStatusBucket>;

export interface BucketCounts {
  active: number;
  completed: number;
  failed: number;
  withErrors: number;
}

export function adjustBucketCounts<T extends BucketCounts>(
  counts: T,
  prevBucket?: JobStatusBucket,
  nextBucket?: JobStatusBucket,
): T {
  if (prevBucket === nextBucket) return counts;
  const next = { ...counts };
  if (prevBucket === "active") next.active = Math.max(0, next.active - 1);
  if (prevBucket === "completed") next.completed = Math.max(0, next.completed - 1);
  if (prevBucket === "failed") next.failed = Math.max(0, next.failed - 1);
  if (prevBucket === "with_errors") next.withErrors = Math.max(0, next.withErrors - 1);
  if (nextBucket === "active") next.active += 1;
  if (nextBucket === "completed") next.completed += 1;
  if (nextBucket === "failed") next.failed += 1;
  if (nextBucket === "with_errors") next.withErrors += 1;
  return next;
}

export function isJobTerminal(status: Job["status"]) {
  return status === "completed" || status === "completed_with_errors" || status === "failed" || status === "canceled";
}

export function dashboardStatsWithJobStatusChange(
  stats: DashboardStats,
  previousStatus: Job["status"],
  nextStatus: Job["status"],
) {
  return adjustBucketCounts(stats, jobStatusBucket(previousStatus), jobStatusBucket(nextStatus));
}
