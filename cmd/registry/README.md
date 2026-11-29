# Penguin Registry (`cmd/registry`)

Lightweight Go binary serving the PenguinHarness plugin index (`/index/`), allowlisted
release blob mirror (`/blob/`), and static landing-page puller via a single `config.json`.

## Configuration (`config.json`)

Pass `--config /path/to/config.json` (all fields have defaults):

```json
{
  "listenAddr": "127.0.0.1:8787",
  "dataDir": "/srv/penguin",
  "indexSourceUrl": "https://github.com/Prism-Shadow/penguin-harness-plugins/releases/download/nightly/index.json",
  "indexSyncInterval": "10m",
  "assetsPublicBaseUrl": "https://plugins.penguin.ooo/index",
  "hotVersionsPerPkg": 2,
  "hotMaxFileBytes": 134217728,
  "hotDiskBudgetBytes": 12884901888,
  "hotRedirectBase": "/blob",
  "maxColdConcurrency": 16,
  "maxColdPerIP": 2,
  "hotPriorityWindow": "5s",
  "contendedColdBytesPerSec": 8388608,
  "dailyColdLimitBytes": 0
}
```

## Adaptive Bandwidth Policy

- **Idle / solo large downloads (e.g. 30 GB model binaries):** `rate.Inf` (**unlimited**,
  full line speed). Packages larger than `hotMaxFileBytes` bypass hot disk and stream
  directly in O(1) RAM.
- **Hot small packages active:** When a hot package is served within `hotPriorityWindow`
  (default `5s`), the shared `golang.org/x/time/rate` limiter yields cold streams down to
  `contendedColdBytesPerSec` (default `8 MiB/s`, well above PenguinHarness's 30s stall
  threshold), then automatically restores full speed once hot traffic subsides.
- **Abuse guardrails:** Strict `index.json` exact-URL allowlist (`403` for unlisted URLs)
  plus `maxColdPerIP` / `maxColdConcurrency` caps (`429` + `Retry-After`).

## Build & Test

```bash
go vet ./...
go test -race ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/penguin-registry ./cmd/registry
```
