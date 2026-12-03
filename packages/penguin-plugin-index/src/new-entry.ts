/**
 * Writes a new entry for a published package:
 *   - npm channel:     `pnpm new-entry <name>@<version>`
 *   - tarball channel: `pnpm new-entry <https://...tarball.tgz> [--kind <channel>]`
 *
 * Nobody computes an integrity by hand. For an npm package this resolves the lock and reads
 * the registry's `dist.integrity`; for a tarball URL it downloads the tarball, hashes its
 * exact bytes (`sha512-…`), installs with scripts disabled, and writes the entry's keyless
 * directory `index/[<@scope>/]<bucket>/<name>/<version>/` with `manifest.toml` (plus
 * `package-lock.json` for npm channels). `categories` and `owners` are left empty for the
 * submitter to fill in: `pnpm validate` says so until they are.
 *
 * Like the checks, it runs none of the package's code.
 */
import { MANIFEST_FILE } from "@prismshadow/penguin-plugin-index";
import { createNewEntry, parseNewEntryArgs } from "./lib/new-entry.js";

let target;
try {
  target = parseNewEntryArgs(process.argv.slice(2));
} catch (err) {
  console.error(err instanceof Error ? err.message : String(err));
  process.exit(2);
}

try {
  const result = await createNewEntry(target);
  const unit = result.hasLock ? "bytes archived" : "bytes tarball";
  console.log(`Wrote ${result.dir}/ (${result.integrity}, ${result.size} ${unit}).`);
  for (const problem of result.probeProblems) {
    console.warn(`Warning: ${problem}`);
  }
  console.log(`Fill in "categories" and "owners" in ${MANIFEST_FILE}, then run pnpm validate.`);
} catch (err) {
  console.error(err instanceof Error ? err.message : String(err));
  process.exit(1);
}
