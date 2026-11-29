/**
 * The closed vocabularies a manifest is checked against.
 *
 * Every list here is deliberately short and deliberately closed: an open set of
 * categories degenerates into free-form tags that the Web App cannot group, and an
 * open set of licenses means the index recommends software nobody vetted. Widening a
 * list is a normal PR against this file — inventing a value in a plugin manifest is
 * not.
 */

/**
 * The plugin page groups by audience, and this list mirrors the harness's own
 * `PLUGIN_CATEGORIES` one for one — same ids, same order, same intent. The two lists
 * must stay in sync: a category the index accepts but the page does not know lands the
 * plugin in Other, and one the page knows but the index rejects is unlistable. Widening
 * either is a pull request against both files at once.
 */
export const CATEGORIES = [
  "rsi",
  "office-productivity",
  "software-development",
  "ai-app-development",
  "learning-life",
  "utilities",
  "entertainment",
  "sandbox",
] as const;

/** A plugin declares at least one and at most this many categories. */
export const MAX_CATEGORIES = 3;

/** Keywords are free-form or flat atomic `ns:value` labels (PRFC-0027), never boolean expressions. */
export const MAX_KEYWORDS = 10;
export const MAX_KEYWORD_LENGTH = 20;
export const MAX_NAMESPACED_KEYWORD_LENGTH = 64;

/** Matches crates.io's cap; a description is a one-liner, not a README. */
export const MAX_DESCRIPTION_LENGTH = 1000;

/**
 * Distribution channels a manifest declares — at least one, at most this many. Channels
 * are peers: `kind = "npm"` is the registry, anything else a source beyond it (a GitHub
 * release, a vendor's mirror), each pinned by the hash of the tarball it serves.
 */
export const MAX_CHANNELS = 8;

/** A channel's kind: lowercase alphanumeric with hyphens, at most 20 characters. */
export const CHANNEL_NAME = /^[a-z0-9][a-z0-9-]{0,19}$/;

/**
 * SPDX identifiers a listed plugin may use. OSI-approved permissive and copyleft
 * licenses plus CC0 — the same shape as typst's rule (OSI-approved or an allowed CC
 * license), spelled out as an explicit list because we validate without an SPDX
 * database.
 */
export const LICENSES = [
  "MIT",
  "Apache-2.0",
  "BSD-2-Clause",
  "BSD-3-Clause",
  "ISC",
  "MPL-2.0",
  "LGPL-3.0-only",
  "LGPL-3.0-or-later",
  "GPL-3.0-only",
  "GPL-3.0-or-later",
  "AGPL-3.0-only",
  "AGPL-3.0-or-later",
  "BlueOak-1.0.0",
  "Unlicense",
  "CC0-1.0",
] as const;

const KEYWORD_NS = /^[a-z][a-z0-9-]{0,31}$/;
const KEYWORD_VALUE = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const KEYWORD_RESERVED_NS = new Set(["and", "or", "not", "true", "false"]);

/** Validates a flat atomic namespaced keyword (`ns:value`, e.g. `target:x86_64-unknown-linux-gnu`). */
export function isValidNamespacedKeyword(keyword: string): boolean {
  if (keyword.length > MAX_NAMESPACED_KEYWORD_LENGTH) return false;
  const sep = keyword.indexOf(":");
  if (sep <= 0 || keyword.indexOf(":", sep + 1) !== -1) return false;
  const ns = keyword.slice(0, sep);
  const value = keyword.slice(sep + 1);
  return KEYWORD_NS.test(ns) && !KEYWORD_RESERVED_NS.has(ns) && KEYWORD_VALUE.test(value);
}
