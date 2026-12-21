import { describe, expect, it } from "vitest";
import {
  cancelableStatuses,
  dashboardStatsWithJobStatusChange,
  isJobTerminal,
  jobStatusBucket,
  retryableStatuses,
} from "./jobStatus";
import type { DashboardStats } from "./api";

const baseStats: DashboardStats = { total: 10, active: 3, completed: 4, failed: 2, withErrors: 0 };

describe("jobStatus buckets", () => {
  it("classifies each status into the right bucket", () => {
    expect(cancelableStatuses).toEqual(["pending", "resolving", "downloading"]);
    expect(retryableStatuses).toEqual(["failed", "canceled", "completed", "completed_with_errors"]);
    expect(jobStatusBucket("pending")).toBe("active");
    expect(jobStatusBucket("downloading")).toBe("active");
    expect(jobStatusBucket("completed")).toBe("completed");
    expect(jobStatusBucket("failed")).toBe("failed");
    expect(jobStatusBucket("completed_with_errors")).toBe("with_errors");
    expect(jobStatusBucket("canceled")).toBe("idle");
  });

  it("marks terminal statuses", () => {
    for (const status of ["completed", "completed_with_errors", "failed", "canceled"] as const) {
      expect(isJobTerminal(status)).toBe(true);
    }
    for (const status of ["pending", "resolving", "downloading"] as const) {
      expect(isJobTerminal(status)).toBe(false);
    }
  });
});
describe("dashboardStatsWithJobStatusChange", () => {
  it("moves a job between buckets", () => {
    const next = dashboardStatsWithJobStatusChange(baseStats, "downloading", "completed");
    expect(next).toEqual({ total: 10, active: 2, completed: 5, failed: 2, withErrors: 0 });
  });

  it("moves a job into failed", () => {
    const next = dashboardStatsWithJobStatusChange(baseStats, "resolving", "failed");
    expect(next).toEqual({ total: 10, active: 2, completed: 4, failed: 3, withErrors: 0 });
  });

  it("tracks completed_with_errors separately from failed", () => {
    const next = dashboardStatsWithJobStatusChange(baseStats, "downloading", "completed_with_errors");
    expect(next).toEqual({ total: 10, active: 2, completed: 4, failed: 2, withErrors: 1 });
  });

  it("returns the same stats object when bucket is unchanged", () => {
    const next = dashboardStatsWithJobStatusChange(baseStats, "pending", "downloading");
    expect(next).toBe(baseStats);
  });

  it("never goes below zero", () => {
    const empty: DashboardStats = { total: 1, active: 0, completed: 0, failed: 0, withErrors: 0 };
    const next = dashboardStatsWithJobStatusChange(empty, "pending", "completed");
    expect(next.active).toBe(0);
  });
});
