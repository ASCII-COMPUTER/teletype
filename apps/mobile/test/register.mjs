// Lets `node --test` load the app's pure modules. Node only strips types, and the
// generated protobuf code uses TS enums (which Metro compiles for the app), so this
// rewrites those (simple, numeric) enums into plain objects as they load.
import { registerHooks } from "node:module";

registerHooks({
  load(url, context, nextLoad) {
    const r = nextLoad(url, context);
    if (!url.endsWith("_pb.ts")) return r;
    const src = String(r.source).replace(
      /export enum (\w+) \{([\s\S]*?)\n\}/g,
      (_, name, body) => `export const ${name} = {${body.replace(/^(\s*)(\w+) = (-?\d+),?$/gm, "$1$2: $3,")}\n};`,
    );
    return { ...r, source: src };
  },
});
