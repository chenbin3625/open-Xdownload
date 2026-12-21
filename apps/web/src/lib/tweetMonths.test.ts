import { expect, it } from "vitest";
import { findMonthIndex, groupTweetMonths, tweetMonthOf } from "./tweetMonths";

it("derives the UTC month of a tweet", () => {
  expect(tweetMonthOf("2026-03-01T02:00:00+08:00")).toBe("2026-02");
  expect(tweetMonthOf("2026-03-01T00:00:00Z")).toBe("2026-03");
  expect(tweetMonthOf("invalid")).toBe("");
  expect(tweetMonthOf(undefined)).toBe("");
});

it("finds the first item at or past a month in either direction", () => {
  const desc = [{ createdAt: "2026-03-02T00:00:00Z" }, { createdAt: "2026-01-09T00:00:00Z" }, { createdAt: "2025-12-01T00:00:00Z" }];
  expect(findMonthIndex(desc, "2026-01", false)).toBe(1);
  expect(findMonthIndex(desc, "2026-02", false)).toBe(1);
  expect(findMonthIndex(desc, "2025-01", false)).toBe(-1);
  const asc = [...desc].reverse();
  expect(findMonthIndex(asc, "2026-01", true)).toBe(1);
  expect(findMonthIndex(asc, "2027-01", true)).toBe(-1);
});

it("groups months by year in the timeline direction", () => {
  const months = [{ month: "2026-03", count: 2 }, { month: "2025-12", count: 4 }, { month: "2026-01", count: 1 }, { month: "bad", count: 3 }];
  expect(groupTweetMonths(months, false)).toEqual([
    { year: "2026", count: 3, months: [{ month: "2026-03", count: 2 }, { month: "2026-01", count: 1 }] },
    { year: "2025", count: 4, months: [{ month: "2025-12", count: 4 }] },
  ]);
  expect(groupTweetMonths(months, true).map(group => group.year)).toEqual(["2025", "2026"]);
  expect(groupTweetMonths(months, true)[1].months.map(item => item.month)).toEqual(["2026-01", "2026-03"]);
});

it("encodes month anchors as page params", async () => {
  const { anchorMonthOf, anchorPageParam, formatTweetMonth } = await import("./tweetMonths");
  expect(anchorMonthOf(anchorPageParam("2026-01"))).toBe("2026-01");
  expect(anchorMonthOf("")).toBe("");
  expect(anchorMonthOf("eyJ2IjoxfQ")).toBe("");
  expect(anchorMonthOf("at:2026-1")).toBe("");
  expect(anchorMonthOf("at:2026-00")).toBe("");
  expect(anchorMonthOf("at:2026-13")).toBe("");
  expect(anchorMonthOf(undefined)).toBe("");

  expect(groupTweetMonths([
    { month: "2026-00", count: 5 },
    { month: "2026-13", count: 5 },
    { month: "2026-12", count: 2 },
  ], false)).toEqual([
    { year: "2026", count: 2, months: [{ month: "2026-12", count: 2 }] },
  ]);

  expect(formatTweetMonth("2026-13", "en", "long")).toBe("2026-13");
  expect(formatTweetMonth("invalid", "en", "short")).toBe("invalid");
  expect(formatTweetMonth("2026-01", "en", "short")).toBe("Jan");
});
