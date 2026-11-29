/**
 * The asset cache the published tree carries: each listed entry's `icon.svg`, `README.md`,
 * and `ifaces.json`, read out of the tarball the entry's manifest pins and served with
 * per-asset `sha512` integrity hashes.
 */
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { createHash } from "node:crypto";
import {
  entryKey,
  filesUnder,
  packArchive,
  type Manifest,
} from "@prismshadow/penguin-plugin-index";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { PAGES_BASE_URL, collectAssets } from "./assets.js";

const MANIFEST: Manifest = {
  name: "@acme/widgets",
  version: "1.2.3",
  description: "Widgets.",
  authors: ["Ada <@ada>"],
  license: "MIT",
  repository: "https://github.com/acme/widgets",
  categories: ["software-development"],
  owners: ["ada"],
  integrity: "",
  channels: [],
};

async function tarballOf(files: Record<string, string>): Promise<Buffer> {
  const staging = fs.mkdtempSync(path.join(os.tmpdir(), "penguin-assets-test-"));
  for (const [rel, content] of Object.entries(files)) {
    const abs = path.join(staging, rel);
    fs.mkdirSync(path.dirname(abs), { recursive: true });
    fs.writeFileSync(abs, content);
  }
  const bytes = await packArchive(await filesUnder(staging, "package"));
  fs.rmSync(staging, { recursive: true, force: true });
  return bytes;
}

function serving(body: Buffer): { fetch: typeof fetch; calls: { url: string }[] } {
  const calls: { url: string }[] = [];
  const impl = async (input: string | URL | Request): Promise<Response> => {
    calls.push({ url: input instanceof Request ? input.url : String(input) });
    return new Response(body);
  };
  return { fetch: impl as typeof fetch, calls };
}

const sha512 = (bytes: Uint8Array | string) =>
  `sha512-${createHash("sha512").update(bytes).digest("base64")}`;

describe("collectAssets", () => {
  let cache: string;
  beforeEach(() => {
    cache = fs.mkdtempSync(path.join(os.tmpdir(), "penguin-assets-cache-"));
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    fs.rmSync(cache, { recursive: true, force: true });
  });

  it("extracts icon, readme, and ifaces.json with sha512 integrities keyed by tarball integrity", async () => {
    const iconSvg = "<svg></svg>";
    const readmeMd = "# Widgets";
    const ifacesJson = '{"ifaces":{},"types":{},"modules":{}}\n';
    const bytes = await tarballOf({
      "icon.svg": iconSvg,
      "README.md": readmeMd,
      "ifaces.json": ifacesJson,
      "package.json": '{"name":"@acme/widgets"}',
    });
    const integrity = sha512(bytes);
    const key = entryKey(integrity)!;
    const manifest = { ...MANIFEST, integrity };
    const { fetch, calls } = serving(bytes);
    const assets = await collectAssets(manifest, cache, { fetchImpl: fetch });
    const base = `${PAGES_BASE_URL}/assets/@acme/widgets/1.2.3/${key}`;
    expect(assets).toEqual({
      icon: `${base}/icon.svg`,
      iconIntegrity: sha512(iconSvg),
      readme: `${base}/README.md`,
      readmeIntegrity: sha512(readmeMd),
      ifaces: `${base}/ifaces.json`,
      ifacesIntegrity: sha512(ifacesJson),
    });
    expect(calls).toHaveLength(1);
    expect(
      fs.readFileSync(path.join(cache, "@acme/widgets/1.2.3", key, "ifaces.json"), "utf8"),
    ).toBe(ifacesJson);
  });

  it("caches packages that ship no icon, readme, or ifaces without re-downloading", async () => {
    const bytes = await tarballOf({ "package.json": '{"name":"@acme/widgets"}' });
    const manifest = { ...MANIFEST, integrity: sha512(bytes) };
    const { fetch, calls } = serving(bytes);
    expect(await collectAssets(manifest, cache, { fetchImpl: fetch })).toEqual({});
    expect(await collectAssets(manifest, cache, { fetchImpl: fetch })).toEqual({});
    expect(calls).toHaveLength(1);
  });

  it("refuses a tarball the manifest does not pin, naming the entry", async () => {
    const bytes = await tarballOf({ "README.md": "tampered" });
    const manifest = { ...MANIFEST, integrity: sha512(new Uint8Array([1, 2, 3])) };
    const { fetch } = serving(bytes);
    await expect(collectAssets(manifest, cache, { fetchImpl: fetch })).rejects.toThrow(
      /@acme\/widgets@1\.2\.3/,
    );
    expect(fs.existsSync(path.join(cache, "@acme"))).toBe(false);
  });

  it("refuses a source that answers an error status", async () => {
    const dead = (async () => new Response("gone", { status: 404 })) as typeof fetch;
    await expect(
      collectAssets({ ...MANIFEST, integrity: sha512(new Uint8Array([1])) }, cache, {
        fetchImpl: dead,
      }),
    ).rejects.toThrow(/HTTP 404/);
  });

  it("fetches an npm-only entry's tarball from the registry's address of its version", async () => {
    const bytes = await tarballOf({ "README.md": "# Widgets" });
    const manifest = { ...MANIFEST, integrity: sha512(bytes), channels: [{ kind: "npm" }] };
    const { fetch, calls } = serving(bytes);
    await collectAssets(manifest, cache, { fetchImpl: fetch });
    expect(calls).toEqual([
      { url: "https://registry.npmjs.org/@acme/widgets/-/widgets-1.2.3.tgz" },
    ]);
  });

  it("uses separate cache directories when two entries share name and version with different integrities", async () => {
    const bytesA = await tarballOf({ "README.md": "# A" });
    const bytesB = await tarballOf({ "README.md": "# B" });
    const mA = { ...MANIFEST, integrity: sha512(bytesA) };
    const mB = { ...MANIFEST, integrity: sha512(bytesB) };
    const resA = await collectAssets(mA, cache, { fetchImpl: serving(bytesA).fetch });
    const resB = await collectAssets(mB, cache, { fetchImpl: serving(bytesB).fetch });
    expect(resA.readme).not.toBe(resB.readme);
    expect(resA.readmeIntegrity).toBe(sha512("# A"));
    expect(resB.readmeIntegrity).toBe(sha512("# B"));
  });
});
