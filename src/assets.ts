/**
 * The card, readme, and interface table assets the index server serves for each listed entry.
 *
 * Extracts `icon.svg`, `README.md`, and `ifaces.json` from the integrity-verified tarball
 * into a content-addressed cache directory keyed by `entryKey(manifest.integrity)`, and
 * computes `ifacesIntegrity` (`sha512-...`) so clients can verify `ifaces.json` before
 * consenting to install and match it against the unpacked tarball.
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
const MAX_TARBALL_BYTES = 64 * 1024 * 1024;
const USER_AGENT = "penguin-harness-plugins (index build)";

export const PAGES_BASE_URL = (
  process.env.PAGES_BASE_URL ?? "https://prism-shadow.github.io/penguin-harness-plugins"
).replace(/\/+$/, "");

const WANTED = ["icon.svg", "README.md", "ifaces.json"] as const;
const MARKER = ".extracted";

export type WantedFile = (typeof WANTED)[number];

export interface EntryAssets {
  icon?: string;
  readme?: string;
  ifaces?: string;
  ifacesIntegrity?: string;
}

function integrityOf(bytes: Uint8Array): string {
  return `sha512-${createHash("sha512").update(bytes).digest("base64")}`;
}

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

async function extract(bytes: Uint8Array, dest: string): Promise<void> {
  const staging = await fsp.mkdtemp(path.join(os.tmpdir(), "penguin-index-assets-"));
  try {
    await fsp.writeFile(path.join(staging, "asset.tgz"), bytes);
    await execFileAsync("tar", ["-xzf", "asset.tgz", "package"], { cwd: staging });
    await fsp.mkdir(dest, { recursive: true });
    for (const file of WANTED) {
      const from = path.join(staging, "package", file);
      if (fs.existsSync(from)) await fsp.copyFile(from, path.join(dest, file));
    }
    await fsp.writeFile(path.join(dest, MARKER), "ok\n");
  } finally {
    await fsp.rm(staging, { recursive: true, force: true });
  }
}

export interface AssetOptions {
  fetchImpl?: typeof fetch;
}

export async function collectAssets(
  manifest: Manifest,
  cacheRoot: string,
  { fetchImpl = fetch }: AssetOptions = {},
): Promise<EntryAssets> {
  const key = entryKey(manifest.integrity);
  if (key === null) {
    throw new Error(`${manifest.name}@${manifest.version}: invalid integrity "${manifest.integrity}"`);
  }
  const dir = path.join(cacheRoot, manifest.name, manifest.version, key);
  const have = (file: string) => fs.existsSync(path.join(dir, file));
  if (!have(MARKER)) {
    const bytes = await download(tarballUrl(manifest), fetchImpl);
    if (bytes.byteLength === 0 || integrityOf(bytes) !== manifest.integrity) {
      throw new Error(
        `${manifest.name}@${manifest.version}: the served tarball is not the one the manifest pins`,
      );
    }
    await extract(bytes, dir);
  }
  const base = `${PAGES_BASE_URL}/assets/${manifest.name}/${manifest.version}/${key}`;
  const result: EntryAssets = {};
  if (have("icon.svg")) result.icon = `${base}/icon.svg`;
  if (have("README.md")) result.readme = `${base}/README.md`;
  if (have("ifaces.json")) {
    result.ifaces = `${base}/ifaces.json`;
    result.ifacesIntegrity = integrityOf(await fsp.readFile(path.join(dir, "ifaces.json")));
  }
  return result;
}
