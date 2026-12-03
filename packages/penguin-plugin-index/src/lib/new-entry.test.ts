import { createHash } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import {
  LOCK_FILE,
  MANIFEST_FILE,
  parseManifest,
  type NpmRunner,
} from "@prismshadow/penguin-plugin-index";
import { describe, expect, it } from "vitest";
import { createNewEntry, inferChannelKind, parseNewEntryArgs } from "./new-entry.js";

function serving(body: Buffer | number): typeof fetch {
  return (async () =>
    typeof body === "number"
      ? new Response(null, { status: body })
      : new Response(new Uint8Array(body), { status: 200 })) as typeof fetch;
}

describe("parseNewEntryArgs", () => {
  it("parses npm package specs", () => {
    expect(parseNewEntryArgs(["@acme/widgets@1.2.3"])).toEqual({
      mode: "npm",
      name: "@acme/widgets",
      version: "1.2.3",
    });
    expect(parseNewEntryArgs(["widgets@0.1.0-rc.1"])).toEqual({
      mode: "npm",
      name: "widgets",
      version: "0.1.0-rc.1",
    });
  });

  it("parses positional https tarball URLs and infers github vs tarball kind", () => {
    expect(
      parseNewEntryArgs([
        "https://github.com/Prism-Shadow/penguin-harness/releases/download/plugins/2026-12/pkg-0.1.0.tgz",
      ]),
    ).toEqual({
      mode: "url",
      url: "https://github.com/Prism-Shadow/penguin-harness/releases/download/plugins/2026-12/pkg-0.1.0.tgz",
      kind: "github",
    });
    expect(parseNewEntryArgs(["https://cdn.example.com/pkg-0.1.0.tgz"])).toEqual({
      mode: "url",
      url: "https://cdn.example.com/pkg-0.1.0.tgz",
      kind: "tarball",
    });
    expect(
      parseNewEntryArgs(["--url", "https://cdn.example.com/pkg-0.1.0.tgz", "--kind", "mirror"]),
    ).toEqual({
      mode: "url",
      url: "https://cdn.example.com/pkg-0.1.0.tgz",
      kind: "mirror",
    });
  });

  it("rejects non-https URLs, reserved npm kind, and malformed specs", () => {
    expect(() => parseNewEntryArgs(["http://example.com/pkg.tgz"])).toThrow(/https:\/\//);
    expect(() => parseNewEntryArgs(["https://example.com/pkg.tgz", "--kind", "npm"])).toThrow(
      /reserved/,
    );
    expect(() => parseNewEntryArgs(["@acme/widgets@1.2.3", "--kind", "github"])).toThrow(
      /--kind can only be used/,
    );
    expect(() => parseNewEntryArgs(["not-valid"])).toThrow(/Usage:/);
  });

  it("infers channel kinds cleanly", () => {
    expect(inferChannelKind("https://github.com/a/b/releases/download/v1/x.tgz")).toBe("github");
    expect(inferChannelKind("https://mirror.example.org/x.tgz")).toBe("tarball");
  });
});

describe("createNewEntry (url channel)", () => {
  it("downloads tarball, computes sha512 integrity, writes manifest without lockfile", async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "new-entry-url-test-"));
    const indexDir = path.join(tmp, "index");
    const tarballBytes = Buffer.from("deterministic-tarball-bytes");
    const expectedIntegrity = `sha512-${createHash("sha512").update(tarballBytes).digest("base64")}`;
    const url =
      "https://github.com/Prism-Shadow/penguin-harness/releases/download/plugins/2026-12/penguinharness-agent-state-gix-0.1.0.tgz";

    const fakeNpm: NpmRunner = async (args, cwd) => {
      expect(args[0]).toBe("install");
      expect(args).toContain("--ignore-scripts");
      fs.writeFileSync(
        path.join(cwd, "package.json"),
        JSON.stringify({ dependencies: { "@penguinharness/agent-state-gix": "file:package.tgz" } }),
      );
      const pkgDir = path.join(cwd, "node_modules", "@penguinharness", "agent-state-gix");
      fs.mkdirSync(path.join(pkgDir, "dist"), { recursive: true });
      fs.writeFileSync(
        path.join(pkgDir, "package.json"),
        JSON.stringify({
          name: "@penguinharness/agent-state-gix",
          version: "0.1.0",
          type: "module",
          main: "./dist/index.js",
          description: "gitoxide engine for Agent State history.",
          license: "Apache-2.0",
          author: { name: "Prism-Shadow", url: "https://github.com/Prism-Shadow" },
          repository: {
            type: "git",
            url: "git+https://github.com/Prism-Shadow/penguin-harness.git",
          },
          keywords: ["git", "gitoxide", "Invalid_Keyword_Over_Twenty_Chars", "agent-state"],
        }),
      );
      fs.writeFileSync(path.join(pkgDir, "dist", "index.js"), "export default {};\n");
    };

    try {
      const result = await createNewEntry(
        { mode: "url", url, kind: "github" },
        { indexDir, fetchImpl: serving(tarballBytes), npm: fakeNpm, log: () => {} },
      );

      expect(result.name).toBe("@penguinharness/agent-state-gix");
      expect(result.version).toBe("0.1.0");
      expect(result.integrity).toBe(expectedIntegrity);
      expect(result.hasLock).toBe(false);
      expect(result.probeProblems).toEqual([]);

      const manifestPath = path.join(result.dir, MANIFEST_FILE);
      expect(fs.existsSync(manifestPath)).toBe(true);
      expect(fs.existsSync(path.join(result.dir, LOCK_FILE))).toBe(false);

      // Filling in categories and owners yields a fully valid manifest.
      const written = fs
        .readFileSync(manifestPath, "utf8")
        .replace("categories = []", 'categories = ["utilities"]')
        .replace("owners = []", 'owners = ["Myriad-Dreamin"]');
      const relPath = path.posix.join(
        "index",
        "@penguinharness",
        "ag",
        "en",
        "agent-state-gix",
        "0.1.0",
        MANIFEST_FILE,
      );
      const parsed = parseManifest(written, relPath);
      expect(parsed.integrity).toBe(expectedIntegrity);
      expect(parsed.channels).toEqual([{ kind: "github", url }]);
      expect(parsed.keywords).toEqual(["git", "gitoxide", "agent-state"]);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("fails cleanly on HTTP error from tarball URL", async () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "new-entry-err-test-"));
    try {
      await expect(
        createNewEntry(
          { mode: "url", url: "https://github.com/a/b/releases/download/v1/x.tgz", kind: "github" },
          { indexDir: tmp, fetchImpl: serving(404), npm: async () => {}, log: () => {} },
        ),
      ).rejects.toThrow(/HTTP 404/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});
