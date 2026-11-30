# PenguinHarness Plugin Index

[中文版](README.zh.md)

The official plugin catalogue, validation toolchain, and content-addressed blob accelerator
for [PenguinHarness][harness]. Plugin authors submit manifest entries under `index/` via
pull request; CI verifies every submission and publishes static index artifacts mirrored by
`plugins.penguin.ooo`, GitHub Releases, and GitHub Pages.

## Public Endpoints

| Surface                         | URL                                                                                            | Purpose                                                                                                         |
| ------------------------------- | ---------------------------------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------- |
| **Overview**                    | <https://plugins.penguin.ooo/>                                                                 | Live objective summary (`/index/v1/index.json` size, entries, per-package `.tgz` size, ratio, and update time). |
| **Canonical Index (`v1`)**      | <https://plugins.penguin.ooo/index/v1/index.json>                                              | Production plugin index (`v1`, active default).                                                                 |
| **Display Assets**              | `https://plugins.penguin.ooo/assets/<name>/<version>/{icon.svg,README.md}`                     | Verified `icon.svg` and `README.md` extracted solely from SHA-512-verified tarballs.                            |
| **Blob Server (`v1`)**          | `https://plugins.penguin.ooo/blob/v1/sha512:<safeBase64>`                                      | Single canonical content-addressed blob endpoint (`Accept-Ranges: bytes`, no `.tgz` alias).                     |
| **Health & Readiness**          | <https://plugins.penguin.ooo/healthz>                                                          | JSON service health, index freshness, and hot-cache telemetry (`/readyz` for readiness probes).                 |
| **GitHub Pages (Static `v1`)**  | <https://prism-shadow.github.io/penguin-harness-plugins/index/v1/index.json>                   | Pure-static `v1` mirror demonstrating zero-backend self-hosting.                                                |
| **GitHub Releases (`nightly`)** | <https://github.com/Prism-Shadow/penguin-harness-plugins/releases/download/nightly/index.json> | Authoritative release-asset index refreshed on a fixed schedule.                                                |

> **Protocol status:** `v1` (`/index/v1/index.json`) is the active production contract.
> Prototype sparse `v2` endpoints (`/index/v2/catalog.json`, `/index/v2/pkg/<name>.json`,
> `/index/v2/meta/<name>.json`) are exposed on `plugins.penguin.ooo` for evaluation only
> and are not yet enabled as a client default (see `PRFC-0006` in [PenguinHarness][harness]).

## Architecture & Trust Model

This repository is a **verifiable catalogue**, not a package source host. Package tarballs
remain on upstream distribution channels (**GitHub Releases** and/or **npm**); each entry
here records immutable metadata, a content hash, and channel pointers verified by CI:

1. **Single integrity root (`dist.integrity`)**: every release pins an SRI
   `sha512-<base64>` digest computed over the exact `.tgz` bytes. Consumers and mirror
   accelerators refuse any tarball whose SHA-512 differs.
2. **Zero code execution during validation**: CI installs packages with lifecycle scripts
   disabled and inspects static files only; submitted plugin code is never imported or run.
3. **Allowlist-only blob delivery**: `cmd/registry` authorizes every `/blob/*` request
   against one atomic index snapshot (`403` for unlisted or revoked entries, `503` if index
   authority expires) and verifies cold streams incrementally before delivering the final byte.
4. **Immutable entry paths**: once published, an entry path under `index/` is never
   modified or moved; superseded or withdrawn releases are marked `yanked` rather than edited
   in place.
5. **Pure-static compatibility**: `/index/v1/index.json` is published verbatim to GitHub Pages,
   serving as a working proof that any static file server (GitHub Pages, S3/R2, Nginx) can
   host a PenguinHarness registry index without custom backend logic.

## Repository Layout

```text
index/<entry>/manifest.toml          Plugin release manifest (metadata, channels, owners)
index/<entry>/package-lock.json      Frozen lockfile when distributed via npm
packages/penguin-plugin-index/       pnpm workspace package: validator, asset collector, index builder
plugin-index/                        Shared entry schema and parser (@prismshadow/penguin-plugin-index)
cmd/registry/                        Go HTTP index mirror, blob accelerator, and Dockerfile
internal/registry/                   Registry server, SQLite state store, hot-blob cache, and syncers
skills/penguin-plugin-index/         Step-by-step submission skill for harness sessions
docs/                                Normative submission rules, manifest schema, categories, licenses
```

`<entry>` is `[<@scope>/]<bucket>/<name>/<version>` (or
`[<@scope>/]<bucket>/<name>/<version>/<key>` when multiple contents share one version, where
`<key>` is the base64url-encoded SHA-512 digest). The two-level `<bucket>` follows the
crates.io prefix rule (`1` or `2` for 1–2 character names, `3/<c1>` for 3-character names,
`<c1c2>/<c3c4>` otherwise) so directory fanout stays bounded at scale. For example,
`@penguinharness/sandbox-bwrap` `0.2.2` lives under
`index/@penguinharness/sa/nd/sandbox-bwrap/0.2.2/`.

> **Migration note:** Existing entries have moved from `packages/<entry>/` to `index/<entry>/`.
> **All new pull requests must commit entries under `index/<entry>/`.** Legacy
> `packages/<entry>/` paths remain temporarily accepted by CI so in-flight pull requests are
> not disrupted.

## Submitting a Plugin

Read [CONTRIBUTING.md](CONTRIBUTING.md) and [docs/manifest.md](docs/manifest.md) for the
complete specification. A guided harness workflow is also available via the bundled
submission skill ([docs/submitting-with-a-skill.md](docs/submitting-with-a-skill.md)).

1. **Publish the package**: publish an ESM plugin tarball (or resource-only skill/workbench
   package declaring `ifaces.json`) to **npm** and/or an immutable HTTPS release channel
   (such as **GitHub Releases**) under an [allowed license](docs/licensing.md).
2. **Create the entry under `index/`**:
   - For npm packages, run `pnpm new-entry <name>@<version>` to scaffold
     `index/<entry>/manifest.toml`, `package-lock.json`, and `integrity`.
   - For HTTPS / GitHub Releases channels, author `index/<entry>/manifest.toml` per
     [docs/manifest.md](docs/manifest.md).
   - Fill in `categories` ([docs/categories.md](docs/categories.md)) and `owners`.
3. **Open a pull request**: CI validates schema, path immutability, upstream tarball
   integrity, and compatibility against every supported PenguinHarness index reader.

## Consuming the Index

The `v1` index (`/index/v1/index.json`) is a flat JSON array of release entries:

```json
[
  {
    "name": "@acme/widgets",
    "version": "1.2.3",
    "description": "Widget tools for PenguinHarness.",
    "authors": ["Ada <https://github.com/ada>"],
    "license": "MIT",
    "repository": "https://github.com/acme/widgets",
    "keywords": ["widgets", "linux"],
    "categories": ["software-development"],
    "integrity": "sha512-O7Eu2jwpjbXeJVl/VNkk8uF+eKJq2JU+2CGO5oLwu76QIeLzAJ0VLJEb8fJexoOpAnFBZnZ6+9jlvQ+wEk7Lig==",
    "channels": [
      {
        "kind": "github",
        "url": "https://github.com/acme/widgets/releases/download/v1.2.3/widgets-1.2.3.tgz"
      },
      { "kind": "npm", "url": "https://registry.npmjs.org/@acme/widgets/-/widgets-1.2.3.tgz" }
    ],
    "updatedAt": 1755000000
  }
]
```

Client guidelines:

- Send `Accept-Encoding: zstd, gzip` and conditional `If-None-Match` (`ETag`) headers.
- Ignore unknown optional fields; new optional fields are additive and non-breaking.
- Verify downloaded tarball bytes against `integrity` (SHA-512) before unpacking; reject on
  mismatch.

## Self-Hosting a Registry Mirror

Two self-hosting options are supported out of the box:

- **Static mirror (index only)**: run `pnpm build` and serve `dist/` from any static host
  (GitHub Pages, Nginx, Cloudflare Pages, S3/R2). This serves `/index/v1/index.json` with
  zero runtime compute.
- **Full accelerator (`cmd/registry`)**: Go server providing atomic snapshot serving,
  2-level hex-sharded SSD hot blob caching, O(1)-RAM SHA-512-verified cold streaming,
  adaptive bandwidth yielding, and SQLite state persistence. See
  [cmd/registry/README.md](cmd/registry/README.md) for `config.json` options.

```bash
go test -race ./...
docker build -f cmd/registry/Dockerfile -t penguin-registry:latest .
```

## Development Commands

### Index & Validation (Node / pnpm)

| Command                           | Purpose                                                                                                            |
| --------------------------------- | ------------------------------------------------------------------------------------------------------------------ |
| `pnpm new-entry <name>@<version>` | Scaffold `index/<entry>/manifest.toml`, lockfile, and `integrity` from a published npm package.                    |
| `pnpm validate`                   | Run offline schema, path, ownership, and immutability checks across `index/` (and legacy `packages/`).             |
| `pnpm check-npm`                  | Verify upstream npm / HTTPS channels, tarball hashes, and archive contents (`--all` for full check).               |
| `pnpm build`                      | Build `dist/index/v1/index.json`, `dist/index.json`, and `dist/assets/`.                                           |
| `pnpm check-harness`              | Verify the built index against every supported PenguinHarness release reader (and `HARNESS_MAIN_READER` when set). |
| `pnpm test`                       | Run unit tests for `packages/penguin-plugin-index` and `plugin-index`.                                             |

### Registry & Blob Server (Go)

| Command                                     | Purpose                                                                                |
| ------------------------------------------- | -------------------------------------------------------------------------------------- |
| `go vet ./...`                              | Static analysis for `cmd/registry` and `internal/registry`.                            |
| `go test -race ./...`                       | Run Go unit and concurrency tests with the race detector enabled.                      |
| `docker build -f cmd/registry/Dockerfile .` | Build the non-root (`10001:10001`) container image linked against system `libsqlite3`. |

## License

Tooling and server code in this repository are licensed under [Apache-2.0](LICENSE).
Listed plugins remain licensed by their respective authors under the license declared in
each manifest.

[harness]: https://github.com/Prism-Shadow/penguin-harness
