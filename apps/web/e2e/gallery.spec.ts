import { test, expect } from "@playwright/test";

const posterSvg = `<svg xmlns="http://www.w3.org/2000/svg" width="1600" height="900">
  <rect width="1600" height="900" fill="#2c7a7b"/>
  <circle cx="800" cy="450" r="260" fill="#f6ad55"/>
</svg>`;

test("media thumbnails fill their cover instead of collapsing to a strip", async ({ page }) => {
  const items = [
    {
      id: 1,
      jobId: 1,
      tweetId: "video-1",
      mediaUrl: "https://video.twimg.com/clip.mp4",
      filePath: "/downloads/clip.mp4",
      bytes: 34_400_000,
      createdAt: "2026-12-16T12:00:00Z",
      userName: "Tester",
      userScreenName: "tester",
    },
    {
      id: 2,
      jobId: 1,
      tweetId: "photo-1",
      mediaUrl: "https://pbs.twimg.com/media/photo.jpg",
      filePath: "/downloads/photo.jpg",
      bytes: 2_200_000,
      createdAt: "2026-12-15T12:00:00Z",
      userName: "Tester",
      userScreenName: "tester",
    },
  ];

  await page.route("**/api/library/downloads?*", route => route.fulfill({
    status: 200,
    contentType: "application/json",
    body: JSON.stringify({
      items,
      pagination: { page: 1, pageSize: 60, total: items.length, totalPages: 1 },
      counts: { all: items.length, videos: 1, images: 1, gifs: 0 },
      users: [],
      truncated: false,
    }),
  }));
  await page.route("**/api/library/downloads/*/preview", route => route.fulfill({
    status: 200,
    contentType: "image/svg+xml",
    body: posterSvg,
  }));
  await page.route("**/api/library/downloads/*/thumbnail", route => route.fulfill({
    status: 200,
    contentType: "image/svg+xml",
    body: posterSvg,
  }));
  await page.route("**/api/events", route => route.abort());

  await page.goto("/gallery", { waitUntil: "domcontentloaded" });
  await expect(page.locator(".gallery-entry")).toHaveCount(items.length);
  await expect(page.locator(".gallery-card-cover img")).toHaveCount(items.length);

  const boxes = await page.locator(".gallery-entry").evaluateAll(entries => entries.map(entry => {
    const rect = (selector: string) => {
      const node = entry.querySelector(selector);
      if (!node) throw new Error(`Missing ${selector}`);
      const box = node.getBoundingClientRect();
      return { top: box.top, bottom: box.bottom, width: box.width, height: box.height };
    };
    return {
      cover: rect(".gallery-card-cover"),
      button: rect(".gallery-card-cover .semi-button"),
      content: rect(".gallery-card-cover .semi-button-content"),
      image: rect(".gallery-card-cover img"),
    };
  }));

  for (const box of boxes) {
    expect(box.button.height).toBeGreaterThan(box.cover.height - 2);
    expect(box.button.width).toBeCloseTo(box.cover.width, 0);
    expect(box.content.height).toBeCloseTo(box.button.height, 0);
    expect(box.image.height).toBeCloseTo(box.button.height, 0);
    expect(box.image.top).toBeGreaterThanOrEqual(box.cover.top - 1);
    expect(box.image.bottom).toBeLessThanOrEqual(box.cover.bottom + 1);
  }
});
