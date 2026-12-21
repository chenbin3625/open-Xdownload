import type { DownloadRecord } from "../../lib/api";

export interface MediaSourceCandidate {
  url: string;
  remote: boolean;
}

const CONTROL_CHAR_RE = /[\u0000-\u001f\u007f]/;

/**
 * Returns true only for absolute http:// or https:// URLs.
 * Rejects javascript:, data:, vbscript:, blob:, protocol-relative //, etc.
 */
export function isSafeHttpUrl(raw?: string | null): boolean {
  const trimmed = raw?.trim();
  if (!trimmed || CONTROL_CHAR_RE.test(trimmed)) return false;
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === "http:" || parsed.protocol === "https:";
  } catch {
    return false;
  }
}

/**
 * Validates a media or avatar URL for safe use in <img src>, <video src>, or <a href>.
 * Accepts same-origin paths beginning with a single "/" (rejecting "//" and "/\\")
 * or absolute http(s) URLs. Rejects javascript:, data:, protocol-relative //, and control characters.
 */
export function sanitizeMediaSrc(raw: string | null | undefined): MediaSourceCandidate | undefined {
  const trimmed = raw?.trim();
  if (!trimmed || CONTROL_CHAR_RE.test(trimmed)) return undefined;
  if (trimmed.startsWith("/")) {
    if (trimmed.startsWith("//") || trimmed.startsWith("/\\")) return undefined;
    return { url: trimmed, remote: false };
  }
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol === "http:" || parsed.protocol === "https:") {
      return { url: parsed.toString(), remote: true };
    }
  } catch {
    return undefined;
  }
  return undefined;
}

/**
 * Resolves a safe download/media URL for a DownloadRecord.
 * Uses sanitized record.fileUrl when safe; otherwise falls back to
 * `/api/library/downloads/${id}/file` when id > 0, or undefined when unsafe and id <= 0.
 */
export function resolveSafeDownloadUrl(
  item: Pick<DownloadRecord, "id" | "fileUrl">,
): MediaSourceCandidate | undefined {
  const safe = sanitizeMediaSrc(item.fileUrl);
  if (safe) return safe;
  if (item.id > 0) {
    return { url: `/api/library/downloads/${item.id}/file`, remote: false };
  }
  return undefined;
}
