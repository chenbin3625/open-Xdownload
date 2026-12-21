// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { writeClipboard } from "./format";

describe("writeClipboard fallback", () => {
  afterEach(() => {
    vi.restoreAllMocks();
    document.body.innerHTML = "";
  });

  it("mounts a readOnly aria-hidden textarea inside an open dialog, restores focus, and removes it", async () => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });
    const dialog = document.createElement("div");
    dialog.setAttribute("role", "dialog");
    const button = document.createElement("button");
    button.textContent = "Copy";
    dialog.appendChild(button);
    document.body.appendChild(dialog);
    button.focus();

    let observedTextarea: HTMLTextAreaElement | null = null;
    let mountedParent: Node | null = null;
    const execCommand = vi.fn(() => {
      observedTextarea = dialog.querySelector("textarea");
      mountedParent = observedTextarea?.parentNode ?? null;
      return true;
    });
    document.execCommand = execCommand;

    const ok = await writeClipboard("hello world");

    expect(ok).toBe(true);
    expect(execCommand).toHaveBeenCalledWith("copy");
    expect(observedTextarea).not.toBeNull();
    expect(mountedParent).toBe(dialog);
    expect(observedTextarea!.readOnly).toBe(true);
    expect(observedTextarea!.getAttribute("aria-hidden")).toBe("true");
    expect(dialog.querySelector("textarea")).toBeNull();
    expect(document.activeElement).toBe(button);
  });

  it("cleans up the fallback textarea and restores focus even if execCommand throws", async () => {
    Object.defineProperty(navigator, "clipboard", { value: undefined, configurable: true });
    const button = document.createElement("button");
    document.body.appendChild(button);
    button.focus();

    document.execCommand = vi.fn(() => {
      throw new Error("copy failed");
    });

    const ok = await writeClipboard("hello");

    expect(ok).toBe(false);
    expect(document.querySelector("textarea")).toBeNull();
    expect(document.activeElement).toBe(button);
  });
});
