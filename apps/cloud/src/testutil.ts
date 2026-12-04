// Test helpers: node keys from seeds (as the runtime's identity.FromSeed makes them),
// signed requests, and the fixture the runtime writes (apps/runtime/internal/cloud).

import { readFileSync } from "node:fs";
import { join } from "node:path";

import { requestMessage } from "./api.ts";
import { fromHex, nodeIdFromKey, toHex, type WireEntry } from "./entry.ts";

export interface Fixture {
  networkId: string;
  entries: WireEntry[];
  expect: { founder: string; members: string[]; surfaces: string[]; invalid: number[] };
}

export const fixture = JSON.parse(readFileSync(join(import.meta.dirname, "..", "testdata", "membership.json"), "utf8")) as Fixture;

export interface TestKey {
  id: string;
  hex: string;
  sign(msg: Uint8Array): Promise<Uint8Array>;
}

const PKCS8_ED25519 = fromHex("302e020100300506032b657004220420")!;

/** The node (or device) key whose seed is 32 copies of b. */
export async function key(b: number): Promise<TestKey> {
  const pkcs8 = new Uint8Array(48);
  pkcs8.set(PKCS8_ED25519);
  pkcs8.fill(b, 16);
  const priv = await crypto.subtle.importKey("pkcs8", pkcs8, { name: "Ed25519" }, true, ["sign"]);
  const jwk = (await crypto.subtle.exportKey("jwk", priv)) as JsonWebKey;
  const pub = Uint8Array.from(atob(jwk.x!.replace(/-/g, "+").replace(/_/g, "/")), (c) => c.charCodeAt(0));
  return {
    id: nodeIdFromKey(pub),
    hex: toHex(pub),
    sign: async (msg) => new Uint8Array(await crypto.subtle.sign({ name: "Ed25519" }, priv, msg)),
  };
}

function b64url(b: Uint8Array): string {
  return btoa(String.fromCharCode(...b)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

/** A request signed by k, at unix time ts. base may carry a path, like a relay URL. */
export async function signed(
  k: TestKey,
  method: string,
  path: string,
  opts: { body?: unknown; ts?: number; base?: string } = {},
): Promise<Request> {
  const body = opts.body === undefined ? new Uint8Array() : new TextEncoder().encode(JSON.stringify(opts.body));
  const ts = String(opts.ts ?? Math.floor(Date.now() / 1000));
  const sig = await k.sign(new TextEncoder().encode(await requestMessage(method, path, ts, body)));
  return new Request((opts.base ?? "https://relay.example") + path, {
    method,
    body: body.length ? body : undefined,
    headers: { "X-Teletype-Node": k.id, "X-Teletype-Timestamp": ts, "X-Teletype-Signature": b64url(sig) },
  });
}
