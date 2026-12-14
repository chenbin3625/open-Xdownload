import type { CollectionRecord, TagRecord } from "../../lib/api";

export function safeTagList(data: unknown): TagRecord[] {
  if (!Array.isArray(data)) return [];
  return data.filter((item): item is TagRecord => Boolean(item && typeof item === "object" && typeof (item as TagRecord).name === "string"));
}

export function safeCollectionList(data: unknown): CollectionRecord[] {
  if (!Array.isArray(data)) return [];
  return data.filter((item): item is CollectionRecord => Boolean(item && typeof item === "object" && typeof (item as CollectionRecord).name === "string"));
}
