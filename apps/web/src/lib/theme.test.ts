// @vitest-environment jsdom
import { readFileSync } from "node:fs";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import {
  applyThemeToDOM,
  initTheme,
  readThemePreference,
  setThemePreference,
  subscribeTheme,
  themeStorageKey,
} from "./theme";

describe("theme", () => {
  afterEach(() => {
    localStorage.removeItem(themeStorageKey);
    document.body.removeAttribute("theme-mode");
    document.documentElement.style.colorScheme = "";
    document.head.querySelector('meta[name="theme-color"]')?.remove();
  });

  it("switches body theme-mode and colorScheme for light and dark", () => {
    setThemePreference("dark");
    expect(readThemePreference()).toBe("dark");
    expect(localStorage.getItem(themeStorageKey)).toBe("dark");
    expect(document.body.getAttribute("theme-mode")).toBe("dark");
    expect(document.documentElement.style.colorScheme).toBe("dark");

    setThemePreference("light");
    expect(document.body.getAttribute("theme-mode")).toBeNull();
    expect(document.documentElement.style.colorScheme).toBe("light");
  });

  it("notifies subscribers and initializes from localStorage", () => {
    const seen: string[] = [];
    const unsubscribe = subscribeTheme((pref) => seen.push(pref));
    setThemePreference("dark");
    setThemePreference("system");
    unsubscribe();
    setThemePreference("light");
    expect(seen).toEqual(["dark", "system"]);

    localStorage.setItem(themeStorageKey, "dark");
    expect(initTheme()).toBe("dark");
    expect(applyThemeToDOM("dark")).toBe("dark");
  });

  it("loads theme-init.js externally before #root with zero inline scripts in index.html", () => {
    const webRoot = path.resolve(import.meta.dirname, "../..");
    const html = readFileSync(path.join(webRoot, "index.html"), "utf-8");
    const doc = new DOMParser().parseFromString(html, "text/html");
    const scripts = Array.from(doc.querySelectorAll("script"));
    expect(scripts.length).toBeGreaterThan(0);
    for (const script of scripts) {
      expect(script.getAttribute("src")).toBeTruthy();
      expect(script.textContent?.trim()).toBe("");
    }
    const firstBodyChild = doc.body.firstElementChild;
    expect(firstBodyChild?.tagName).toBe("SCRIPT");
    expect(firstBodyChild?.getAttribute("src")).toBe("/theme-init.js");
    expect(firstBodyChild?.nextElementSibling?.id).toBe("root");

    const meta = document.createElement("meta");
    meta.name = "theme-color";
    meta.content = "#ffffff";
    document.head.appendChild(meta);
    localStorage.setItem(themeStorageKey, "dark");

    const initScript = readFileSync(path.join(webRoot, "public/theme-init.js"), "utf-8");
    new Function(initScript)();

    expect(document.documentElement.style.colorScheme).toBe("dark");
    expect(meta.getAttribute("content")).toBe("#16161a");
    expect(document.body.getAttribute("theme-mode")).toBe("dark");
  });
});
