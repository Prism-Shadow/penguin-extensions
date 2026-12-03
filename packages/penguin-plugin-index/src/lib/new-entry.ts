/**
 * Core implementation of `pnpm new-entry`: creates a keyless index entry for either an npm
 * package (`<name>@<version>`) or a direct HTTPS tarball URL (`<https://...tgz>`, e.g. a GitHub
 * release asset, with optional `--kind <channel-kind>`).
 *
 * Neither mode executes package scripts. Both compute or read the exact integrity the store and
 * `pnpm check-npm` verify, and both write `manifest.toml` with empty `categories` and `owners`
 * for the submitter to fill in.
 */
import { createHash } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import {
  archiveIntegrity,
  INDEX_DIR,
  installFromLock,
  isPackageName,
  keylessEntryDir,
  LOCK_FILE,
  MANIFEST_FILE,
  packageFiles,
  resolveLock,
  runNpm,
  type Channel,
  type NpmRunner,
} from "@prismshadow/penguin-plugin-index";
import semver from "semver";
import { stringify as stringifyToml } from "smol-toml";
import { fetchPackument, probePackage, repositoryUrl, type Packument } from "./npm.js";
import { MAX_ENTRY_BYTES } from "./vocabulary.js";

const CHANNEL_KIND_PATTERN = /^[a-z0-9][a-z0-9-]{0,19}$/;
const KEYWORD_PATTERN = /^[a-z0-9][a-z0-9-]{0,19}$/;
const MAX_KEYWORDS = 5;

const TARBALL_INSTALL_FLAGS = [
  "--install-strategy=nested",
  "--ignore-scripts",
  "--omit=dev",
  "--force",
  "--no-audit",
  "--no-fund",
] as const;

export type NewEntryTarget =
  { mode: "npm"; name: string; version: string } | { mode: "url"; url: string; kind: string };

export interface CreateNewEntryDeps {
  indexDir?: string;
  fetchImpl?: typeof fetch;
  npm?: NpmRunner;
  resolveLockFn?: typeof resolveLock;
  installFromLockFn?: typeof installFromLock;
  fetchPackumentFn?: (name: string) => Promise<Packument>;
  log?: (line: string) => void;
}

export interface CreateNewEntryResult {
  name: string;
  version: string;
  dir: string;
  integrity: string;
  size: number;
  hasLock: boolean;
  probeProblems: string[];
}

export const NEW_ENTRY_USAGE =
  "Usage: pnpm new-entry <npm name>@<exact version> | <https://...tarball.tgz> [--kind <channel>]";

/** Infers a sensible default channel kind from a tarball URL host. */
export function inferChannelKind(rawUrl: string): string {
  try {
    const host = new URL(rawUrl).hostname.toLowerCase();
    if (host === "github.com" || host === "objects.githubusercontent.com") return "github";
  } catch {
    // Caller validates URL before using the kind.
  }
  return "tarball";
}

/** Parses CLI arguments after `new-entry.ts`. Throws an Error with usage text on invalid input. */
export function parseNewEntryArgs(argv: readonly string[]): NewEntryTarget {
  let positional: string | undefined;
  let urlFlag: string | undefined;
  let kindFlag: string | undefined;

  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i]!;
    if (arg === "--url") {
      const next = argv[++i];
      if (next === undefined || next.startsWith("--")) {
        throw new Error(`--url requires an https URL.\n${NEW_ENTRY_USAGE}`);
      }
      urlFlag = next;
    } else if (arg.startsWith("--url=")) {
      urlFlag = arg.slice("--url=".length);
    } else if (arg === "--kind") {
      const next = argv[++i];
      if (next === undefined || next.startsWith("--")) {
        throw new Error(`--kind requires a channel kind.\n${NEW_ENTRY_USAGE}`);
      }
      kindFlag = next;
    } else if (arg.startsWith("--kind=")) {
      kindFlag = arg.slice("--kind=".length);
    } else if (arg.startsWith("--")) {
      throw new Error(`Unknown option "${arg}".\n${NEW_ENTRY_USAGE}`);
    } else if (positional === undefined) {
      positional = arg;
    } else {
      throw new Error(`Unexpected extra argument "${arg}".\n${NEW_ENTRY_USAGE}`);
    }
  }

  const rawUrl =
    urlFlag ??
    (positional !== undefined && /^https?:\/\//i.test(positional) ? positional : undefined);

  if (rawUrl !== undefined) {
    if (urlFlag !== undefined && positional !== undefined) {
      throw new Error(`Do not pass both a positional spec and --url.\n${NEW_ENTRY_USAGE}`);
    }
    let parsed: URL;
    try {
      parsed = new URL(rawUrl);
    } catch {
      throw new Error(`Invalid URL "${rawUrl}".\n${NEW_ENTRY_USAGE}`);
    }
    if (parsed.protocol !== "https:") {
      throw new Error(`Tarball channel URL must use https:// (got "${rawUrl}").`);
    }
    const kind = kindFlag ?? inferChannelKind(rawUrl);
    if (kind === "npm") {
      throw new Error(
        `Channel kind "npm" is reserved for the npm registry; pass <name>@<version> instead.`,
      );
    }
    if (!CHANNEL_KIND_PATTERN.test(kind)) {
      throw new Error(
        `Channel kind "${kind}" must be 1–20 lowercase alphanumeric characters or hyphens.`,
      );
    }
    return { mode: "url", url: rawUrl, kind };
  }

  if (kindFlag !== undefined) {
    throw new Error(`--kind can only be used with a tarball URL.\n${NEW_ENTRY_USAGE}`);
  }

  const spec = positional ?? "";
  const at = spec.lastIndexOf("@");
  const name = at > 0 ? spec.slice(0, at) : "";
  const version = at > 0 ? spec.slice(at + 1) : "";
  if (!isPackageName(name) || semver.valid(version) !== version) {
    throw new Error(NEW_ENTRY_USAGE);
  }
  return { mode: "npm", name, version };
}

/** An author as this index writes one: a display name, optionally `<contact>`. */
function authorOf(value: unknown): string | null {
  if (typeof value === "string") return value.trim() === "" ? null : value.trim();
  if (value === null || typeof value !== "object") return null;
  const a = value as { name?: unknown; email?: unknown; url?: unknown };
  if (typeof a.name !== "string" || a.name.trim() === "") return null;
  const contact = typeof a.email === "string" ? a.email : typeof a.url === "string" ? a.url : null;
  return contact === null ? a.name.trim() : `${a.name.trim()} <${contact}>`;
}

function buildManifestObject(
  pkg: Record<string, unknown>,
  {
    name,
    version,
    integrity,
    channels,
  }: { name: string; version: string; integrity: string; channels: Channel[] },
): Record<string, unknown> {
  const authors = [pkg.author, ...(Array.isArray(pkg.contributors) ? pkg.contributors : [])]
    .map(authorOf)
    .filter((a): a is string => a !== null);
  const repository = repositoryUrl(pkg.repository) ?? undefined;
  const keywords = Array.isArray(pkg.keywords)
    ? [
        ...new Set(
          pkg.keywords
            .filter((k): k is string => typeof k === "string")
            .map((k) => k.trim().toLowerCase())
            .filter((k) => KEYWORD_PATTERN.test(k)),
        ),
      ].slice(0, MAX_KEYWORDS)
    : [];
  const penguin =
    typeof pkg.penguin === "object" && pkg.penguin !== null
      ? (pkg.penguin as Record<string, unknown>)
      : {};
  const title =
    typeof penguin.title === "string" && penguin.title.trim() !== "" ? penguin.title : undefined;
  const titleZh =
    typeof penguin.title_zh === "string" && penguin.title_zh.trim() !== ""
      ? penguin.title_zh
      : undefined;
  const descriptionZh =
    typeof penguin.description_zh === "string" && penguin.description_zh.trim() !== ""
      ? penguin.description_zh
      : undefined;

  return {
    name,
    version,
    description: typeof pkg.description === "string" ? pkg.description : "",
    authors,
    license: typeof pkg.license === "string" ? pkg.license : "",
    ...(repository !== undefined ? { repository } : {}),
    ...(typeof pkg.homepage === "string" ? { homepage: pkg.homepage } : {}),
    ...(title !== undefined ? { title } : {}),
    ...(titleZh !== undefined ? { title_zh: titleZh } : {}),
    ...(descriptionZh !== undefined ? { description_zh: descriptionZh } : {}),
    ...(keywords.length > 0 ? { keywords } : {}),
    categories: [],
    owners: [],
    integrity,
    channels,
  };
}

/**
 * Resolves a package from either npm or an HTTPS tarball URL and writes its keyless index entry.
 */
export async function createNewEntry(
  target: NewEntryTarget,
  {
    indexDir = INDEX_DIR,
    fetchImpl = fetch,
    npm = runNpm,
    resolveLockFn = resolveLock,
    installFromLockFn = installFromLock,
    fetchPackumentFn = (name) => fetchPackument(name, fetchImpl),
    log = console.log,
  }: CreateNewEntryDeps = {},
): Promise<CreateNewEntryResult> {
  const scratch = fs.mkdtempSync(path.join(os.tmpdir(), "penguin-new-entry-"));
  try {
    let name: string;
    let version: string;
    let integrity: string;
    let size: number;
    let pkgDir: string;
    let channels: Channel[];
    let lock: string | undefined;

    if (target.mode === "npm") {
      const resolveDir = path.join(scratch, "resolve");
      const installDir = path.join(scratch, "install");
      fs.mkdirSync(resolveDir);
      fs.mkdirSync(installDir);
      name = target.name;
      version = target.version;
      log(`Resolving ${name}@${version}…`);
      lock = await resolveLockFn(resolveDir, name, version);
      log("Installing from the lock…");
      pkgDir = await installFromLockFn(installDir, name, version, lock);
      log("Reading the registry's integrity…");
      const packument = await fetchPackumentFn(name);
      const published = packument.versions?.[version];
      if (typeof published?.dist?.integrity !== "string") {
        throw new Error(`the registry reports no integrity for ${name}@${version}`);
      }
      integrity = published.dist.integrity;
      ({ size } = await archiveIntegrity(await packageFiles(pkgDir, installDir)));
      channels = [{ kind: "npm" }];
    } else {
      const installDir = path.join(scratch, "install");
      fs.mkdirSync(installDir);
      log(`Fetching ${target.url}…`);
      const res = await fetchImpl(target.url);
      if (!res.ok) {
        throw new Error(`fetching ${target.url} answered HTTP ${res.status}`);
      }
      const tarball = Buffer.from(await res.arrayBuffer());
      if (tarball.length > MAX_ENTRY_BYTES) {
        throw new Error(
          `tarball is ${tarball.length} bytes, over the ${MAX_ENTRY_BYTES} byte limit`,
        );
      }
      integrity = `sha512-${createHash("sha512").update(tarball).digest("base64")}`;
      size = tarball.length;
      const tarballFile = path.join(installDir, "package.tgz");
      fs.writeFileSync(tarballFile, tarball);
      log("Installing tarball (scripts disabled)…");
      await npm(["install", tarballFile, ...TARBALL_INSTALL_FLAGS], installDir);

      const rootPkgPath = path.join(installDir, "package.json");
      if (!fs.existsSync(rootPkgPath)) {
        throw new Error(`installing ${target.url} produced no package.json in scratch prefix`);
      }
      const rootPkg = JSON.parse(fs.readFileSync(rootPkgPath, "utf8")) as {
        dependencies?: Record<string, string>;
      };
      const installedNames = Object.keys(rootPkg.dependencies ?? {});
      if (installedNames.length !== 1) {
        throw new Error(
          `expected installing ${target.url} to record 1 dependency, found ${installedNames.length}`,
        );
      }
      name = installedNames[0]!;
      pkgDir = path.join(installDir, "node_modules", ...name.split("/"));
      const pkgJsonPath = path.join(pkgDir, "package.json");
      if (!fs.existsSync(pkgJsonPath)) {
        throw new Error(`installing ${target.url} produced no ${name}/package.json`);
      }
      const installedPkg = JSON.parse(fs.readFileSync(pkgJsonPath, "utf8")) as {
        name?: unknown;
        version?: unknown;
      };
      if (typeof installedPkg.name === "string" && installedPkg.name !== name) {
        name = installedPkg.name;
      }
      version = typeof installedPkg.version === "string" ? installedPkg.version : "";
      if (!isPackageName(name)) {
        throw new Error(`tarball package.json has invalid package name "${name}"`);
      }
      if (semver.valid(version) !== version) {
        throw new Error(`tarball package.json has invalid exact semver version "${version}"`);
      }
      channels = [{ kind: target.kind, url: target.url }];
    }

    const pkg = JSON.parse(fs.readFileSync(path.join(pkgDir, "package.json"), "utf8")) as Record<
      string,
      unknown
    >;
    const probeProblems = probePackage(pkgDir);
    const manifest = buildManifestObject(pkg, { name, version, integrity, channels });

    const dir = path.join(indexDir, ...keylessEntryDir(name, version).split("/"));
    if (fs.existsSync(path.join(dir, MANIFEST_FILE))) {
      throw new Error(
        `${dir}/${MANIFEST_FILE} already exists — ${name}@${version} is already entered`,
      );
    }
    if (fs.existsSync(dir)) {
      throw new Error(
        `${dir} already holds keyed entries — several contents share ${name}@${version}, and a keyless entry may not sit beside them (pnpm validate would refuse it)`,
      );
    }
    fs.mkdirSync(dir, { recursive: true });
    fs.writeFileSync(path.join(dir, MANIFEST_FILE), stringifyToml(manifest) + "\n");
    if (lock !== undefined) {
      fs.writeFileSync(path.join(dir, LOCK_FILE), lock);
    }

    return {
      name,
      version,
      dir,
      integrity,
      size,
      hasLock: lock !== undefined,
      probeProblems,
    };
  } finally {
    fs.rmSync(scratch, { recursive: true, force: true });
  }
}
