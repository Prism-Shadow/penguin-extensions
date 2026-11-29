/**
 * The card, readme, and interface table assets the index serves for each listed entry.
 *
 * Extracts `icon.svg`, `README.md`, and `ifaces.json` from the tarball pinned by the
 * entry's `integrity` into a content-addressed cache directory keyed by
 * `entryKey(manifest.integrity)`, and computes a `sha512` integrity pin for every
 * extracted asset (`iconIntegrity`, `readmeIntegrity`, `ifacesIntegrity`) so servers
 * verify every fetched asset rather than trusting raw URLs.
 */
import { createHash } from "node:crypto";
import { execFile } from "node:child_process";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { promisify } from "node:util";
import { entryKey, type Manifest } from "@prismshadow/penguin-plugin-index";
import { npmTarballUrl } from "./lib/channels.js";

const execFileAsync = promisify(execFile);

const FETCH_TIMEOUT_MS = 60_000;
/** A tarball worth opening: at most the size CI already accepts for a whole entry. */
const MAX_TARBALL_BYTES = 64 * 1024 * 1024;

/** The user agent the index repository's own fetches go out as (see lib/npm.ts's registry reads). */
const USER_AGENT = "penguin-harness-plugins (index build)";

/** The site's own base URL: where the published tree is served. */
export const PAGES_BASE_URL = (
  process.env.PAGES_BASE_URL ?? "https://prism-shadow.github.io/penguin-harness-plugins"
).replace(/\/+$/, "");

/** Package-root files extracted into the published asset tree. */
const WANTED = ["icon.svg", "README.md", "ifaces.json"] as const;
const EXTRACTED_MARKER = ".extracted";

export type WantedFile = (typeof WANTED)[number];

export interface EntryAssets {
  /** URL and sha512 integrity of the served `icon.svg`, when the package carries one. */
  icon?: string;
  iconIntegrity?: string;
  /** URL and sha512 integrity of the served `README.md`, when the package carries one. */
  readme?: string;
  readmeIntegrity?: string;
  /** URL and sha512 integrity of the served `ifaces.json`, when the package carries one. */
  ifaces?: string;
  ifacesIntegrity?: string;
}

/** sha512 as npm's integrity spells it, of the bytes the channel serves. */
function integrityOf(bytes: Uint8Array): string {
  return `sha512-${createHash("sha512").update(bytes).digest("base64")}`;
}

/** The tarball URL: the channel's own when one is listed, else the registry's. */
function tarballUrl(manifest: Manifest): string {
  const channel = manifest.channels.find((c) => c.url !== undefined);
  if (channel !== undefined) return channel.url as string;
  return npmTarballUrl(manifest.name, manifest.version);
}

async function download(url: string, fetchImpl: typeof fetch): Promise<Uint8Array> {
  const res = await fetchImpl(url, {
    headers: { "user-agent": USER_AGENT },
    redirect: "follow",
    signal: AbortSignal.timeout(FETCH_TIMEOUT_MS),
  });
  if (!res.ok) throw new Error(`${url} answered HTTP ${res.status}`);
  const bytes = new Uint8Array(await res.arrayBuffer());
  if (bytes.byteLength > MAX_TARBALL_BYTES) throw new Error(`${url} is over the size limit`);
  return bytes;
}

/** Opens the tarball and copies the wanted package-root files into `dest`. */
async function extract(bytes: Uint8Array, dest: string): Promise<void> {
  const staging = await fsp.mkdtemp(path.join(os.tmpdir(), "penguin-index-assets-"));
  try {
    // Relative file names and a cwd: a Windows path carries a drive letter, which GNU tar
    // reads as a remote host name.
    await fsp.writeFile(path.join(staging, "asset.tgz"), bytes);
    await execFileAsync("tar", ["-xzf", "asset.tgz", "package"], { cwd: staging });
    await fsp.mkdir(dest, { recursive: true });
    for (const file of WANTED) {
      const from = path.join(staging, "package", file);
      if (fs.existsSync(from)) await fsp.copyFile(from, path.join(dest, file));
    }
    await fsp.writeFile(path.join(dest, EXTRACTED_MARKER), "ok\n");
  } finally {
    await fsp.rm(staging, { recursive: true, force: true });
  }
}

export interface AssetOptions {
  fetchImpl?: typeof fetch;
}

/**
 * Fills the published tree's asset cache for one entry and answers the URLs and sha512
 * integrities it will be served with. The cache directory is content-addressed by
 * `entryKey(manifest.integrity)`, so an unchanged entry fetches nothing (even when it ships
 * no icon or README) and a changed tarball lands in a separate directory.
 */
export async function collectAssets(
  manifest: Manifest,
  cacheRoot: string,
  { fetchImpl = fetch }: AssetOptions = {},
): Promise<EntryAssets> {
  const key = entryKey(manifest.integrity);
  if (key === null) {
    throw new Error(
      `${manifest.name}@${manifest.version}: invalid integrity "${manifest.integrity}"`,
    );
  }
  const dir = path.join(cacheRoot, manifest.name, manifest.version, key);
  const have = (file: string) => fs.existsSync(path.join(dir, file));
  if (!have(EXTRACTED_MARKER)) {
    const bytes = await download(tarballUrl(manifest), fetchImpl);
    if (bytes.byteLength === 0 || integrityOf(bytes) !== manifest.integrity) {
      throw new Error(
        `${manifest.name}@${manifest.version}: the served tarball is not the one the manifest pins`,
      );
    }
    await extract(bytes, dir);
  }
  const base = `${PAGES_BASE_URL}/assets/${manifest.name}/${manifest.version}/${key}`;
  const out: EntryAssets = {};
  if (have("icon.svg")) {
    out.icon = `${base}/icon.svg`;
    out.iconIntegrity = integrityOf(await fsp.readFile(path.join(dir, "icon.svg")));
  }
  if (have("README.md")) {
    out.readme = `${base}/README.md`;
    out.readmeIntegrity = integrityOf(await fsp.readFile(path.join(dir, "README.md")));
  }
  if (have("ifaces.json")) {
    out.ifaces = `${base}/ifaces.json`;
    out.ifacesIntegrity = integrityOf(await fsp.readFile(path.join(dir, "ifaces.json")));
  }
  return out;
}
