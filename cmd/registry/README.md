# Penguin Registry (`cmd/registry`)

Lightweight Go binary implementing the PRFC-0006 Index Server (`/index/v1/index.json`,
`/assets/<name>/<version>/{icon.svg,README.md}`), content-addressed Blob Server
(`/blob/v1/<alg>:<safeBase64>`), and immutable static landing-page puller via a single
`config.json`.

## Architecture & Guarantees

- **Single authoritative publisher (decoupled from warming):** One background loop
  fetches and validates `index.json` (`encoding/json/v2`, rejecting duplicate/case-variant
  keys, supporting explicit empty `[]` deny-all generations), persists it into SQLite (`<dataDir>/state/registry.db`, along with blob GC marks) scoped to `indexSourceUrl`, and atomically swaps one
  `Snapshot` serving both `/index/v1/index.json` and `/blob/*` authorization. A separate
  goroutine warms hot blobs and runs GC so revocation polls are never blocked by blob
  downloads.
- **No allowlist bypass & fail-closed staleness:** Every `/blob/v1/<alg>:<safeBase64>`
  and `/assets/*` request is authorized against the active `Snapshot` before touching disk
  or upstream (`403` for unlisted or revoked entries). If index authority exceeds
  `indexMaxAge`, `/readyz` and `/blob/*` fail closed with `503`.
- **Cold SHA-512 binding & unlimited streaming:** Cold streams impose no object-size cap
  (streaming 30 GB+ binaries in O(1) RAM with rolling stall deadlines and direct upstream
  request cancellation). The router hashes every streamed cold response incrementally and
  holds back the final byte until exact `Content-Length` and SHA-512 match the active
  index entry, aborting 1 byte short on mismatch so a tampered origin can never produce a
  complete `200 OK`. _(Note: the Go router itself has no 64 MiB limit; listing >64 MiB
  artifacts in the repository's separate TypeScript nightly index builder is tracked
  independently.)_
- **Adaptive bandwidth policy (`golang.org/x/time/rate`):**
  - **Idle / solo large downloads:** `rate.Inf` (**unlimited**, full line speed).
  - **Active hot GET progress:** Only when a `200`/`206` hot GET write succeeds with
    `n > 0` bytes (never on `HEAD`, `304`, or blocked/failed writes), a monotonic
    progress timestamp advances; within `hotHysteresis`, the shared cold `rate.Limiter`
    yields to `contendedColdBytesPerSec`, then automatically restores `rate.Inf`.
  - **Full-object cold delivery:** Hot blobs support `Range`; cold streams deliver full
    objects (`200 OK`, exact positive `Content-Length`, zero `Content-Encoding`,
    `application/octet-stream`) matching PenguinHarness PR #1952.
- **Graceful shutdown & restarts:** On `SIGTERM`/`SIGINT`, the server stops accepting
  new connections immediately and drains in-flight transfers for up to `shutdownTimeout`
  (default `30s`). Long cold downloads active past `shutdownTimeout` will be interrupted
  and require a client retry.

## Configuration (`--config config.json`)

Unknown fields are rejected strictly (`encoding/json/v2` `RejectUnknownMembers`). Always run
`penguin-registry check-config --config /path/to/config.json` before starting or
upgrading the service.

```json
{
  "listenAddr": "127.0.0.1:8787",
  "dataDir": "/srv/penguin",
  "indexSourceUrl": "https://github.com/Prism-Shadow/penguin-harness-plugins/releases/download/nightly/index.json",
  "indexSyncInterval": "10m",
  "indexMaxAge": "2h",
  "hotVersionsPerPkg": 2,
  "hotMaxFileBytes": 134217728,
  "hotDiskBudgetBytes": 12884901888,
  "minFreeDiskBytes": 2147483648,
  "gcGracePeriod": "24h",
  "syncTimeout": "15m",
  "landingRoot": "/srv/penguin/landing",
  "landingTarballUrl": "",
  "landingSyncInterval": "15m",
  "trustProxyHeaders": true,
  "maxRedirects": 10,
  "upstreamHeaderTimeout": "15s",
  "streamStallTimeout": "25s",
  "maxIndexConcurrency": 16,
  "maxHotConcurrency": 64,
  "maxHotPerIP": 8,
  "maxColdConcurrency": 16,
  "maxColdPerIP": 2,
  "hotHysteresis": "3s",
  "contendedColdBytesPerSec": 4194304,
  "shutdownTimeout": "30s"
}
```

## Build & Test

```bash
go vet ./...
go test -race ./...
CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/penguin-registry ./cmd/registry
# Or dynamically link system libsqlite3.so (requires libsqlite3-dev at build time, libsqlite3-0 at runtime):
# CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -tags libsqlite3 -trimpath -ldflags="-s -w" -o bin/penguin-registry ./cmd/registry
./bin/penguin-registry check-config --config /path/to/config.json
```

## Container Image (Non-Root, System `libsqlite3`)

```bash
docker build -f cmd/registry/Dockerfile -t penguin-registry:latest .
docker run --rm penguin-registry:latest version
```

Runs as non-root user `penguin-srv` (`10001:10001`) on `debian:bookworm-slim`, dynamically
linked against Debian's `libsqlite3-0` (`-tags libsqlite3`) so SQLite CVEs are patched via
base-image security updates.
