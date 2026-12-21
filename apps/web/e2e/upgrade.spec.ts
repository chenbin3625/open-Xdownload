import { test, expect, type Locator, type Page } from "@playwright/test";

const tweetURL = process.env.OPEN_XDOWNLOAD_PREVIEW_TWEET ?? "https://x.com/Starlink/status/2120206875581186293";
const mutationHeaders = { "X-XDownload-Request": "1" };

async function navigate(page: Page, label: string) {
  const mobile = page.locator(".app-mobile-nav").getByRole("button", { name: label, exact: true });
  if (await mobile.isVisible()) {
    await mobile.click();
  } else {
    const menu = page.getByRole("button", { name: /打开导航菜单|Open navigation menu/ });
    if (await menu.isVisible()) await menu.click();
    await page.getByRole("menuitem", { name: label, exact: true }).click();
  }
  await expect(page.getByRole("dialog")).toHaveCount(0);
}

async function assertLayout(page: Page) {
  await expect(page.locator(".app-header")).toBeInViewport();
  expect(await page.evaluate(() => document.documentElement.scrollHeight - innerHeight)).toBeLessThanOrEqual(2);
  const overflow = await page.evaluate(() => {
    const roots = [document.documentElement, document.body, document.querySelector("main"), document.querySelector(".page-content")].filter(Boolean) as HTMLElement[];
    return roots.filter(node => node.scrollWidth > node.clientWidth + 2).map(node => ({ tag: node.tagName, className: node.className, width: node.clientWidth, scroll: node.scrollWidth }));
  });
  expect(overflow).toEqual([]);
  const controls = await page.locator("button:visible, input:visible, [role=combobox]:visible").evaluateAll(elements => elements.filter(element => {
    const box = element.getBoundingClientRect();
    for (let parent = element.parentElement; parent; parent = parent.parentElement) {
      if (["auto", "scroll"].includes(getComputedStyle(parent).overflowX) && parent.scrollWidth > parent.clientWidth) return false;
    }
    return box.width > 0 && (box.left < -2 || box.right > window.innerWidth + 2);
  }).map(element => element.outerHTML.slice(0, 200)));
  expect(controls).toEqual([]);
}

async function assertWithinViewport(locator: Locator) {
  await expect.poll(() => locator.evaluate(node => {
    const box = node.getBoundingClientRect();
    return box.width > 0 && box.height > 0 && box.left >= -2 && box.top >= -2 && box.right <= innerWidth + 2 && box.bottom <= innerHeight + 2;
  })).toBe(true);
}

async function scrollToFind(page: Page, locator: Locator, maxSteps = 20) {
  for (let step = 0; step < maxSteps && (await locator.count()) === 0; step++) {
    await page.evaluate(() => {
      const scroller = document.querySelector<HTMLElement>(".app-main") ?? document.scrollingElement;
      scroller?.scrollBy(0, 600);
    });
    await page.waitForTimeout(100);
  }
}

async function scrollToTop(page: Page) {
  await page.evaluate(() => {
    const scroller = document.querySelector<HTMLElement>(".app-main") ?? document.scrollingElement;
    if (scroller) scroller.scrollTop = 0;
  });
}

async function cleanupJob(request: Page["request"], jobId: number | undefined) {
  if (jobId === undefined) return;
  await request.post(`/api/jobs/${jobId}/cancel`, { headers: mutationHeaders }).catch(() => {});
  for (let attempt = 0; attempt < 20; attempt++) {
    const res = await request.delete(`/api/jobs/${jobId}`, { headers: mutationHeaders }).catch(() => null);
    if (!res || res.ok() || res.status() === 404) return;
    if (res.status() !== 409) return;
    await new Promise(resolve => setTimeout(resolve, 250));
  }
}

test.beforeEach(async ({ page }, info) => {
  const en = info.project.name.endsWith("-en");
  await page.addInitScript(language => localStorage.setItem("open-xdownload-language", language), en ? "en" : "zh-CN");
  await page.goto("/");
  await expect(page.locator(".app-shell")).toBeVisible();
});

test("archive, storage and task workflows use the real backend", async ({ page }, info) => {
  const en = info.project.name.endsWith("-en");
  const errors: string[] = [];
  let createdJobId: number | undefined;
  page.on("pageerror", error => errors.push(error.message));
  try {
    await assertLayout(page);
    await navigate(page, en ? "Tweet Archive" : "推文归档");
    await expect(page.locator(".tweet-entry").first()).toBeVisible();
    await expect(page.locator(".tweet-body").first()).not.toBeEmpty();
    await expect(page.getByRole("combobox", { name: en ? "Media type" : "媒体类型", exact: true })).toContainText(en ? "All" : "全部");
    const archivedResponse = await page.request.get("/api/archive/tweets?pageSize=30");
    expect(archivedResponse.ok()).toBe(true);
    const archived = await archivedResponse.json();
    const longTweet = archived.items.find((tweet: { text: string }) => tweet.text.length > 280);
    expect(longTweet, "the preview must contain a real long tweet").toBeTruthy();
    const longBody = page.locator(".tweet-body").filter({ hasText: longTweet.text.slice(0, 40) }).first();
    await scrollToFind(page, longBody);
    await expect.poll(() => longBody.textContent()).toBe(longTweet.text);
    await scrollToTop(page);
    await assertLayout(page);
    const search = page.getByRole("textbox", { name: en ? "Search text" : "搜索正文", exact: true });
    await search.fill("no-match-upgrade-acceptance");
    await expect(page).toHaveURL(/search=no-match-upgrade-acceptance/);
    await expect(page.locator(".tweet-entry")).toHaveCount(0);
    await search.clear();
    await expect(page.locator(".tweet-entry").first()).toBeVisible();
    const image = page.locator(".tweet-media img").first();
    await scrollToFind(page, image);
    await expect(image).toBeVisible();
    {
      await image.scrollIntoViewIfNeeded();
      await expect.poll(() => image.evaluate((node: HTMLImageElement) => node.complete && node.naturalWidth > 0)).toBe(true);
      await image.click();
      const preview = page.getByRole("dialog");
      await expect(preview).toBeVisible();
      await expect.poll(() => preview.evaluate(node => node.contains(document.activeElement))).toBe(true);
      await expect.poll(() => preview.locator("img").evaluate((node: HTMLImageElement) => node.complete && node.naturalWidth > 0)).toBe(true);
      for (let n = 0; n < 6; n++) { await page.keyboard.press("Tab"); expect(await preview.evaluate(node => node.contains(document.activeElement))).toBe(true); }
      await page.keyboard.press("Shift+Tab"); expect(await preview.evaluate(node => node.contains(document.activeElement))).toBe(true);
      await assertWithinViewport(preview);
      await page.screenshot({ path: info.outputPath("image-modal.png"), fullPage: true });
      await page.keyboard.press("Escape"); await expect(preview).toHaveCount(0);
      await expect(image.locator("..")).toBeFocused();
    }
    const playVideo = page.getByRole("button", { name: new RegExp(en ? "^Play video" : "^播放视频") }).first();
    await scrollToFind(page, playVideo);
    await playVideo.click();
    const video = page.getByRole("dialog").locator("video");
    await expect(video).toBeVisible();
    {
      await video.scrollIntoViewIfNeeded();
      await video.evaluate((node: HTMLVideoElement) => node.play());
      await expect.poll(() => video.evaluate((node: HTMLVideoElement) => node.currentTime)).toBeGreaterThan(0);
      expect(await video.evaluate((node: HTMLVideoElement) => node.videoWidth)).toBeGreaterThan(0);
      await video.evaluate((node: HTMLVideoElement) => new Promise<void>(resolve => {
        node.requestVideoFrameCallback(() => resolve());
        node.currentTime = node.duration / 2;
      }));
      const poster = await page.request.get((await video.getAttribute("poster"))!);
      expect(poster.status()).toBe(200);
      expect(poster.headers()["content-type"]).toMatch(/^image\//);
      await video.screenshot({ path: info.outputPath("video-playback.png") });
      await video.evaluate((node: HTMLVideoElement) => node.pause());
    }
    await page.keyboard.press("Escape");
    await expect(page.locator(".tweet-entry footer")).toHaveCount(0);
    await scrollToTop(page);
    const sort = page.getByRole("combobox", { name: en ? "Sort order" : "排序顺序", exact: true });
    await sort.click();
    await page.getByRole("option", { name: en ? "Oldest first" : "最早发布优先", exact: true }).click();
    await expect(page).toHaveURL(/sort=asc/);
    await navigate(page, en ? "Media library" : "媒体归档");
    await expect(page.getByRole("main")).toBeVisible(); await assertLayout(page);
    const userNav = page.getByRole("complementary", { name: en ? "Media library users" : "媒体库用户导航", exact: true });
    await expect(userNav).toBeVisible();
    await expect(page.getByRole("combobox", { name: en ? "Filter by user..." : "按用户筛选...", exact: true })).toHaveCount(0);
    await expect(userNav.getByRole("button", { name: en ? "All users" : "全部用户", exact: true })).toBeVisible();
    await navigate(page, en ? "Schedules" : "归档计划");
    await assertLayout(page);
    await navigate(page, en ? "Settings" : "系统配置");
    await expect(page.getByRole("heading", { name: en ? "Storage settings" : "存储设置", exact: true })).toBeVisible();
    await assertLayout(page);
    const pathPreview = page.getByRole("button", { name: en ? "Original images Preview path" : "图片原文件 预览实际路径", exact: true });
    await pathPreview.scrollIntoViewIfNeeded(); await pathPreview.click();
    await expect(page.locator(".storage-path-preview").first()).not.toBeEmpty();
    await page.getByRole("button", { name: en ? "Expand default rules" : "展开默认规则", exact: true }).click();
    await expect(page.getByRole("combobox", { name: en ? "Folder organization" : "分类存储策略", exact: true })).toBeVisible();
    await expect(page.getByRole("combobox", { name: en ? "File naming" : "命名策略", exact: true })).toBeVisible();
    const selectDirectory = page.getByRole("button", { name: en ? "Select directory" : "选择目录", exact: true });
    await selectDirectory.click();
    const targetModal = page.getByRole("dialog"); await expect(targetModal).toBeVisible();
    await expect(targetModal.getByRole("textbox", { name: en ? "Download directory" : "下载目录", exact: true })).toBeVisible();
    for (let n = 0; n < 12; n++) { await page.keyboard.press("Tab"); expect(await targetModal.evaluate(node => node.contains(document.activeElement))).toBe(true); }
    await page.keyboard.press("Shift+Tab"); expect(await targetModal.evaluate(node => node.contains(document.activeElement))).toBe(true);
    await assertWithinViewport(targetModal);
    await page.screenshot({ path: info.outputPath("storage-modal.png"), fullPage: true });
    await targetModal.getByRole("textbox", { name: en ? "Download directory" : "下载目录", exact: true }).focus();
    await page.keyboard.press("Escape"); await expect(targetModal).toHaveCount(0);
    await expect(selectDirectory).toBeFocused();
    await page.screenshot({ path: info.outputPath("settings.png"), fullPage: true });
    await page.getByRole("tab", { name: en ? "Account security" : "账号安全", exact: true }).click();
    await assertWithinViewport(page.locator("#settings-panel-security").getByRole("button").last());
    await assertLayout(page);
    await page.screenshot({ path: info.outputPath("settings-bottom.png"), fullPage: true });
    await navigate(page, en ? "Tasks" : "任务中心");
    const create = page.getByRole("button", { name: /新建任务|New task/ }).first();
    await create.click();
    const modal = page.getByRole("dialog"); await expect(modal).toBeVisible();
    for (const key of ["Tab", "Tab", "Shift+Tab"]) { await page.keyboard.press(key); expect(await modal.evaluate(node => node.contains(document.activeElement))).toBe(true); }
    await assertWithinViewport(modal);
    await page.screenshot({ path: info.outputPath("create-modal.png"), fullPage: true });
    await page.keyboard.press("Escape"); await expect(modal).toHaveCount(0);
    await expect(create).toBeFocused();
    await create.click(); await expect(modal).toBeVisible();
    await modal.getByRole("tab", { name: /单条推文|Single tweet/ }).click();
    await modal.getByRole("combobox", { name: en ? "Archive content" : "归档内容", exact: true }).click();
    await page.getByRole("option", { name: en ? "Tweets only" : "仅推文", exact: true }).click();
    await modal.getByPlaceholder(/https:\/\/x.com\/username\/status/).fill(tweetURL);
    const createdJobPromise = page.waitForResponse(response => response.url().endsWith("/api/jobs") && response.request().method() === "POST");
    await modal.getByRole("button", { name: en ? "Download now" : "立即下载", exact: true }).click();
    const createdJobResponse = await createdJobPromise;
    expect(createdJobResponse.ok()).toBe(true);
    const createdJob = await createdJobResponse.json();
    createdJobId = createdJob.id;
    await expect(modal).toHaveCount(0);
    const success = page.locator(".semi-toast").last();
    await expect(success).toBeVisible();
    await assertWithinViewport(success);
    await assertLayout(page);
    await page.screenshot({ path: info.outputPath("tasks.png"), fullPage: true });
    if (!info.project.name.startsWith("mobile")) {
      const row = page.getByRole("treegrid").locator("tbody tr").first();
      const actions = row.locator("td").last();
      await actions.scrollIntoViewIfNeeded();
      await assertWithinViewport(actions);
      await page.screenshot({ path: info.outputPath("task-actions.png"), fullPage: true });
    }
    await navigate(page, en ? "Tweet Archive" : "推文归档");
    const archiveURL = page.url();
    await page.reload();
    await expect(page).toHaveURL(archiveURL);
    await expect(page.locator(".tweet-entry").first()).toBeVisible();
    await page.screenshot({ path: info.outputPath("tweets.png"), fullPage: true });
    expect(errors).toEqual([]);
  } finally {
    await cleanupJob(page.request, createdJobId);
  }
});

test("recurring batches preserve archive mode and support pause and delete", async ({ page }, info) => {
  const en = info.project.name.endsWith("-en");
  const name = `acceptance-${info.project.name}-${Date.now()}`;
  let createdScheduleId: number | undefined;
  try {
    await navigate(page, en ? "Schedules" : "归档计划");
    await page.getByRole("button", { name: en ? "New archive schedule" : "新建归档计划", exact: true }).click();
    const modal = page.getByRole("dialog");
    const mode = modal.getByRole("combobox", { name: en ? "Archive content" : "归档内容", exact: true });
    await mode.click();
    await page.getByRole("option", { name: en ? "Tweets only" : "仅推文", exact: true }).click();
    await modal.getByRole("textbox", { name: en ? "User archive" : "用户归档", exact: true }).fill("jack\n@Starlink\njack");
    await modal.getByRole("tab", { name: /列表归档|List archive/ }).click();
    await expect(mode).toContainText(en ? "Tweets only" : "仅推文");
    await modal.getByRole("tab", { name: /用户归档|User archive/ }).click();
    await expect(modal.getByRole("textbox", { name: en ? "User archive" : "用户归档", exact: true })).toHaveValue("jack\n@Starlink\njack");
    await expect(modal.getByRole("checkbox", { name: /是否保存为自动归档计划|Save as a recurring archive schedule/ })).toBeChecked();
    await modal.getByRole("textbox", { name: en ? "Schedule name" : "计划名称", exact: true }).fill(name);
    await modal.getByRole("spinbutton", { name: /调度频率|Interval \(minutes\)/ }).fill("5");
    const saved = page.waitForResponse(response => response.url().endsWith("/api/archive-schedules") && response.request().method() === "POST");
    await modal.getByRole("button", { name: /保存定时计划|Save schedule/, exact: true }).click();
    const response = await saved;
    expect(response.ok()).toBe(true);
    const schedule = await response.json();
    createdScheduleId = schedule.id;
    expect(schedule.items).toHaveLength(2);
    expect(schedule.items.every((item: { archiveMode: string }) => item.archiveMode === "tweets")).toBe(true);
    await expect(modal).toHaveCount(0);
    const card = page.locator(".semi-card").filter({ has: page.getByText(name, { exact: true }) });
    await expect(card).toBeVisible();
    await assertLayout(page);
    const toggle = card.getByRole("switch");
    await expect(toggle).toBeChecked();
    const paused = page.waitForResponse(response => response.url().endsWith(`/api/archive-schedules/${schedule.id}`) && response.request().method() === "PUT");
    await toggle.click();
    await expect(toggle).not.toBeChecked();
    const pausedResponse = await paused;
    expect(pausedResponse.ok()).toBe(true);
    const state = await pausedResponse.json();
    expect(state.items.every((item: { archiveMode: string }) => item.archiveMode === "tweets")).toBe(true);
    await card.getByRole("button", { name: en ? "Delete schedule" : "删除计划", exact: true }).click();
    const confirm = page.getByRole("alertdialog");
    await expect(confirm).toBeVisible();
    await confirm.getByRole("button", { name: en ? "Delete" : "删除", exact: true }).click();
    await expect(card).toHaveCount(0);
    createdScheduleId = undefined;
  } finally {
    if (createdScheduleId !== undefined) {
      await page.request.delete(`/api/archive-schedules/${createdScheduleId}`, { headers: mutationHeaders }).catch(() => {});
    }
  }
});

test("stored bodies and assets remain available while X is unreachable", async ({ page }, info) => {
  const originalResponse = await page.request.get("/api/config");
  expect(originalResponse.ok()).toBe(true);
  const original = await originalResponse.json();
  let retryJobId: number | undefined;
  try {
    const changed = await page.request.put("/api/config", { headers: mutationHeaders, data: { proxyUrl: "http://127.0.0.1:1" } });
    expect(changed.ok(), await changed.text()).toBe(true);
    await navigate(page, info.project.name.endsWith("-en") ? "Tweet Archive" : "推文归档");
    await expect(page.locator(".tweet-entry").first()).toBeVisible();
    const archiveResponse = await page.request.get("/api/archive/tweets?pageSize=30");
    expect(archiveResponse.ok()).toBe(true);
    const archive = await archiveResponse.json();
    const tweet = archive.items.find((item: { downloads: unknown[] }) => item.downloads.length > 0);
    expect(tweet).toBeTruthy();
    const file = await page.request.get(tweet.downloads[0].fileUrl, { headers: { Range: "bytes=0-31" } });
    expect(file.status()).toBe(206);
    expect((await file.body()).length).toBe(32);
    const retryResponse = await page.request.post(`/api/archive/tweets/${tweet.id}/retry-media`, { headers: mutationHeaders });
    expect(retryResponse.ok()).toBe(true);
    const retry = await retryResponse.json();
    retryJobId = retry.id;
    await expect.poll(async () => {
      const jobResponse = await page.request.get(`/api/jobs/${retry.id}`);
      expect(jobResponse.ok()).toBe(true);
      return (await jobResponse.json()).status;
    }, { timeout: 20_000 }).toBe("completed");
    const afterResponse = await page.request.get(`/api/archive/tweets/${tweet.id}`);
    expect(afterResponse.ok()).toBe(true);
    const after = await afterResponse.json();
    expect(after.text).toBe(tweet.text);
    await assertLayout(page);
  } finally {
    await cleanupJob(page.request, retryJobId);
    const restored = await page.request.put("/api/config", { headers: mutationHeaders, data: { proxyUrl: original.proxyUrl } });
    expect(restored.ok(), await restored.text()).toBe(true);
  }
});

test("polling continues after the event stream is unavailable", async ({ page }, info) => {
  await page.route("**/api/events**", route => route.abort("connectionfailed"));
  const polls: number[] = [];
  page.on("response", response => { if (/\/api\/jobs\?/.test(response.url()) && response.ok()) polls.push(Date.now()); });
  await page.reload();
  await expect(page.locator(".app-shell")).toBeVisible();
  await expect.poll(() => polls.length).toBeGreaterThan(0);
  const loadedAt = Date.now();
  if (!info.project.name.startsWith("mobile")) await expect(page.getByRole("button", { name: /实时更新已断开|Live updates disconnected/ })).toBeVisible();
  await expect.poll(() => polls.filter(time => time > loadedAt + 4000).length, { timeout: 40_000, intervals: [1000] }).toBeGreaterThan(0);
  await assertLayout(page);
  await page.screenshot({ path: info.outputPath("poll-fallback.png"), fullPage: true });
});
