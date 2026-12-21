import { describe, expect, it } from "vitest";
import { detectQuickInputTab } from "./quickInput";

describe("detectQuickInputTab", () => {
  it("recognizes /status and /statuses URLs case-insensitively", () => {
    expect(detectQuickInputTab("https://x.com/alice/status/123456789")).toBe("tweet_link");
    expect(detectQuickInputTab("https://twitter.com/alice/statuses/123456789")).toBe("tweet_link");
    expect(detectQuickInputTab("https://X.COM/alice/STATUS/123456789")).toBe("tweet_link");
    expect(detectQuickInputTab("https://X.COM/alice/Statuses/123456789")).toBe("tweet_link");
  });

  it("recognizes list URLs case-insensitively", () => {
    expect(detectQuickInputTab("https://x.com/i/lists/987654")).toBe("list");
    expect(detectQuickInputTab("https://X.COM/I/LISTS/987654")).toBe("list");
    expect(detectQuickInputTab("lists/987654")).toBe("list");
    expect(detectQuickInputTab("Lists/987654")).toBe("list");
  });

  it("routes handles, profile URLs, and numeric IDs to user", () => {
    expect(detectQuickInputTab("@openai")).toBe("user");
    expect(detectQuickInputTab("123456")).toBe("user");
    expect(detectQuickInputTab("https://x.com/openai")).toBe("user");
  });
});
