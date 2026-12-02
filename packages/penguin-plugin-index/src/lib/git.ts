/**
 * The repository's own history is metadata: it tells us when an entry last changed
 * (which becomes `updatedAt` in the index, as in typst/packages) and which entries a pull
 * request touches (which is what the expensive npm checks are scoped to, as in zed's
 * `changedExtensionIds`).
 *
 * All of it needs full history, so CI must check out with `fetch-depth: 0`.
 */
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import {
  ENTRY_ROOTS,
  INDEX_DIR,
  LOCK_FILE,
  MANIFEST_FILE,
  PACKAGE_DIR,
  nameDir,
  PACKAGES_DIR,
  parseEntryPath,
  STORED_FILE,
} from "@prismshadow/penguin-plugin-index";

function git(args: string[]): string {
  return execFileSync("git", args, {
    encoding: "utf8",
    maxBuffer: 64 * 1024 * 1024,
    stdio: ["ignore", "pipe", "pipe"],
  });
}

/** The files an entry directory may hold in this repository. */
const ENTRY_FILES = new Set([MANIFEST_FILE, LOCK_FILE]);

/** Workspace package directories under `packages/` that are tooling code, not plugin entries. */
const WORKSPACE_PACKAGE_DIRS = new Set(["penguin-plugin-index", "plugin-index"]);

/** Strips `index/` or legacy `packages/` (excluding workspace packages) from a repo-relative path. */
export function stripEntryRoot(file: string): { rootDir: string; rel: string } | null {
  for (const rootDir of ENTRY_ROOTS) {
    if (!file.startsWith(`${rootDir}/`)) continue;
    const rel = file.slice(rootDir.length + 1);
    if (rootDir === PACKAGES_DIR) {
      const top = rel.split("/")[0] ?? "";
      if (WORKSPACE_PACKAGE_DIRS.has(top)) return null;
    }
    return { rootDir, rel };
  }
  return null;
}

/**
 * Every entry-tree file under `index/` and legacy `packages/`, repo-relative and sorted —
 * except what the repository ignores in an entry (`package/`, `.stored`) and workspace
 * tooling packages under `packages/`.
 */
function pluginTreeFiles(root: string): string[] {
  const files: string[] = [];
  for (const rootDir of ENTRY_ROOTS) {
    const dir = path.join(root, rootDir);
    if (!fs.existsSync(dir)) continue;
    const walk = (current: string, top: boolean): void => {
      for (const entry of fs.readdirSync(current, { withFileTypes: true })) {
        const full = path.join(current, entry.name);
        if (entry.isDirectory()) {
          if (entry.name === PACKAGE_DIR) continue;
          if (top && rootDir === PACKAGES_DIR && WORKSPACE_PACKAGE_DIRS.has(entry.name)) continue;
          walk(full, false);
        } else if (entry.isFile() && entry.name !== STORED_FILE) {
          files.push(path.relative(root, full).split(path.sep).join("/"));
        }
      }
    };
    walk(dir, true);
  }
  return files.sort();
}

/** Every manifest file in the working tree (`index/` and legacy `packages/`), repo-relative and sorted. */
export function listManifestFiles(root: string): string[] {
  return pluginTreeFiles(root).filter((file) => path.posix.basename(file) === MANIFEST_FILE);
}

/**
 * Files under `index/` (or legacy entry subtrees under `packages/`) that are not an entry's
 * manifest or lock: a stray file, or an entry directory at the wrong depth.
 */
export function strayFiles(root: string): string[] {
  return pluginTreeFiles(root).filter((file) => {
    const stripped = stripEntryRoot(file);
    if (stripped === null) return false;
    const entry = parseEntryPath(stripped.rel);
    return entry === null || !ENTRY_FILES.has(entry.file);
  });
}

/** An entry's directory (`index/…/<name>/<version>/[<key>]` or legacy `packages/…`), or null. */
export function entryDirOf(file: string): string | null {
  const stripped = stripEntryRoot(file);
  if (stripped === null) return null;
  const entry = parseEntryPath(stripped.rel);
  if (entry === null) return null;
  const scope = entry.name.startsWith("@") ? [entry.name.split("/")[0]!] : [];
  const bare = entry.name.split("/").pop()!;
  return [
    stripped.rootDir,
    ...scope,
    ...entry.bucket,
    bare,
    entry.version,
    ...(entry.key !== undefined ? [entry.key] : []),
  ].join("/");
}

/**
 * Commit time of the last change to `file`, in Unix seconds. Falls back to the file's
 * mtime so a shallow clone or a dirty working tree still produces an index.
 */
export function lastCommitTimestamp(file: string): number {
  try {
    const out = git(["--no-pager", "log", "-1", "--format=%ct", "--", file]).trim();
    const seconds = Number.parseInt(out, 10);
    if (Number.isFinite(seconds) && seconds > 0) return seconds;
  } catch {
    // Fall through to the filesystem.
  }
  return Math.floor(fs.statSync(file).mtimeMs / 1000);
}

export type ChangeStatus = "added" | "modified" | "deleted" | "renamed";

/** A change to one entry, named by its manifest's path. */
export interface EntryChange {
  status: ChangeStatus;
  /** The entry's manifest: `index/…/<name>/<version>/[<key>]/manifest.toml` (or legacy `packages/…`). */
  file: string;
  /** Only set for renames: where the manifest used to live. */
  from?: string;
}

/** Whether `ref` resolves in this clone — false in a fork checkout without the base. */
export function hasRef(ref: string): boolean {
  try {
    git(["rev-parse", "--verify", "--quiet", `${ref}^{commit}`]);
    return true;
  } catch {
    return false;
  }
}

/**
 * Entries changed between the merge base with `baseRef` and the working tree, one change
 * per entry across both `index/` and legacy `packages/`.
 */
export function changedEntries(baseRef: string): EntryChange[] {
  const mergeBaseRef = git(["merge-base", "HEAD", baseRef]).trim();
  const byEntry = new Map<string, EntryChange>();
  const note = (status: ChangeStatus, file: string, from?: string) => {
    const dir = entryDirOf(file);
    if (dir === null) return;
    const manifest = `${dir}/${MANIFEST_FILE}`;
    const own = path.posix.basename(file) === MANIFEST_FILE;
    const known = byEntry.get(manifest);
    if (own) {
      byEntry.set(manifest, { status, file: manifest, ...(from !== undefined ? { from } : {}) });
    } else if (known === undefined) {
      byEntry.set(manifest, { status: "modified", file: manifest });
    }
  };
  const roots = ENTRY_ROOTS.map((r) => `${r}/`);
  for (const file of git(["ls-files", "--others", "--exclude-standard", "--", ...roots])
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line !== "")) {
    note("added", file);
  }
  const out = git(["diff", "--name-status", "-M", mergeBaseRef, "--", ...roots]);
  for (const line of out.split("\n")) {
    if (line.trim() === "") continue;
    const parts = line.split("\t");
    const code = parts[0] as string;
    if (code.startsWith("R")) {
      note("renamed", parts[2] as string, parts[1] as string);
      continue;
    }
    const file = parts[1] as string;
    if (code.startsWith("A")) note("added", file);
    else if (code.startsWith("D")) note("deleted", file);
    else note("modified", file);
  }
  return [...byEntry.values()].sort((a, b) => (a.file < b.file ? -1 : a.file > b.file ? 1 : 0));
}

/** File contents at a ref, or null when the file did not exist there. */
export function readAtRef(ref: string, file: string): string | null {
  try {
    return git(["--no-pager", "show", `${ref}:${file}`]);
  } catch {
    return null;
  }
}

/** Manifests under a name's directory at a ref across `index/` and legacy `packages/`. */
export function manifestsAtRef(ref: string, name: string): string[] {
  const dirs = [INDEX_DIR, PACKAGES_DIR].map((r) => `${r}/${nameDir(name)}/`);
  try {
    return git(["ls-tree", "-r", "--name-only", ref, "--", ...dirs])
      .split("\n")
      .filter((file) => path.posix.basename(file) === MANIFEST_FILE);
  } catch {
    return [];
  }
}

/** Merge base of HEAD and `baseRef`, for reading the pre-PR state of a manifest. */
export function mergeBase(baseRef: string): string {
  return git(["merge-base", "HEAD", baseRef]).trim();
}
