// Bundles harness-host and its dependencies into one file for releases:
// dist/teletype-harness-host.mjs, which runs with plain `node` (22 or newer).
import { build } from "esbuild";

const outfile = process.argv[2] ?? "dist/teletype-harness-host.mjs";
await build({
  entryPoints: ["src/main.ts"],
  bundle: true,
  platform: "node",
  format: "esm",
  target: "node22",
  outfile,
  legalComments: "eof",
  // Bundled CommonJS dependencies call require(); give ESM one.
  banner: { js: "import { createRequire as __teletypeRequire } from 'node:module'; const require = __teletypeRequire(import.meta.url);" },
  logLevel: "warning",
});
console.log(`bundled ${outfile}`);
