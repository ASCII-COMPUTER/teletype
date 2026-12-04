// Platform-neutral relay logic: connection auth and frame routing. The Durable Object
// adapter (network-relay.ts) and a future Bun/Docker adapter for self-hosting both
// build on this. See proto/teletype/relay/v1/relay.proto for the protocol.
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
// The relay API alone: the full package has TypeScript enums, which Node's type
// stripping (used to run the tests) can't load.
import * as relayv1 from "@teletype/proto/relay";

import type { Admission } from "./env.ts";

export const NODE_ID_PREFIX = "tt1";
export const MAX_CLOCK_SKEW_SECONDS = 5 * 60;
export const MAX_FRAME_BYTES = 1 << 20; // 1 MiB

const NETWORK_ID_RE = /^[a-z0-9][a-z0-9-]{7,63}$/;

/** Decodes RFC 4648 base32 (no padding, case-insensitive). Returns null if invalid. */
export function base32Decode(input: string): Uint8Array | null {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  const s = input.toUpperCase();
  const out = new Uint8Array(Math.floor((s.length * 5) / 8));
  let bits = 0;
  let value = 0;
  let index = 0;
  for (const ch of s) {
    const v = alphabet.indexOf(ch);
    if (v === -1) return null;
    value = (value << 5) | v;
    bits += 5;
    if (bits >= 8) {
      out[index++] = (value >>> (bits - 8)) & 0xff;
      bits -= 8;
    }
  }
  // Leftover bits must be zero padding, otherwise the encoding isn't canonical.
  if (bits >= 5 || (value & ((1 << bits) - 1)) !== 0) return null;
  return out;
}

/** Parses a "tt1…" node ID into its 32-byte Ed25519 public key. */
export function parseNodeId(id: string): Uint8Array | null {
  if (!id.startsWith(NODE_ID_PREFIX) || id !== id.toLowerCase()) return null;
  const key = base32Decode(id.slice(NODE_ID_PREFIX.length));
  return key && key.length === 32 ? key : null;
}

export function isValidNetworkId(id: string): boolean {
  return NETWORK_ID_RE.test(id);
}

/** The exact string a node signs to connect. Must match the runtime's relay client. */
export function connectMessage(networkId: string, nodeId: string, ts: number): string {
  return `teletype-relay-v1\n${networkId}\n${nodeId}\n${ts}`;
}

function base64UrlDecode(s: string): Uint8Array | null {
  if (!/^[A-Za-z0-9_-]*$/.test(s)) return null;
  const b64 = s.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (s.length % 4)) % 4);
  try {
    return Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
  } catch {
    return null;
  }
}

export type AuthResult = { ok: true; nodeId: string } | { ok: false; status: number; reason: string };

/**
 * Verifies a connect request: the node must sign connectMessage() with its key, and the
 * timestamp must be fresh.
 *
 * Whether the key may use this network is the control plane's call (see admission()).
 * TODO: the signed URL can be replayed within the skew window. That can only displace
 * the real node (frames are end-to-end encrypted), but a challenge-response over the
 * socket would close it.
 */
export async function verifyConnect(params: {
  networkId: string;
  nodeId: string | null;
  ts: string | null;
  sig: string | null;
  nowSeconds: number;
}): Promise<AuthResult> {
  const { networkId, nodeId, ts, sig, nowSeconds } = params;
  if (!isValidNetworkId(networkId)) return { ok: false, status: 400, reason: "invalid network id" };
  if (!nodeId || !ts || !sig) return { ok: false, status: 401, reason: "missing node, ts or sig" };
  const key = parseNodeId(nodeId);
  if (!key) return { ok: false, status: 400, reason: "invalid node id" };
  const tsNum = Number(ts);
  if (!/^\d{1,12}$/.test(ts) || Math.abs(nowSeconds - tsNum) > MAX_CLOCK_SKEW_SECONDS) {
    return { ok: false, status: 401, reason: "timestamp outside allowed window" };
  }
  const signature = base64UrlDecode(sig);
  if (!signature || signature.length !== 64) return { ok: false, status: 401, reason: "malformed signature" };

  const publicKey = await crypto.subtle.importKey("raw", key, { name: "Ed25519" }, false, ["verify"]);
  const valid = await crypto.subtle.verify(
    { name: "Ed25519" },
    publicKey,
    signature,
    new TextEncoder().encode(connectMessage(networkId, nodeId, tsNum)),
  );
  return valid ? { ok: true, nodeId } : { ok: false, status: 401, reason: "bad signature" };
}

export type RouteResult =
  | { kind: "forward"; to: string; data: Uint8Array }
  | { kind: "error"; data: Uint8Array };

export function errorFrame(code: string, message: string, peer = ""): Uint8Array {
  const err = toBinary(relayv1.RelayErrorSchema, create(relayv1.RelayErrorSchema, { code, message, peer }));
  return toBinary(relayv1.FrameSchema, create(relayv1.FrameSchema, { peer: "", payload: err }));
}

/**
 * Routes one frame from `from`. `isConnected` reports whether a destination node has a
 * socket on this relay. Returns the bytes to send to the destination (with `peer`
 * rewritten to the sender), or an error frame for the sender.
 */
export function routeFrame(from: string, data: Uint8Array, isConnected: (nodeId: string) => boolean): RouteResult {
  if (data.byteLength > MAX_FRAME_BYTES) {
    return { kind: "error", data: errorFrame("frame_too_large", `frames are limited to ${MAX_FRAME_BYTES} bytes`) };
  }
  let frame: relayv1.Frame;
  try {
    frame = fromBinary(relayv1.FrameSchema, data);
  } catch {
    return { kind: "error", data: errorFrame("bad_frame", "could not decode frame") };
  }
  const to = frame.peer;
  if (!parseNodeId(to)) return { kind: "error", data: errorFrame("bad_peer", "invalid destination node id", to) };
  if (to === from) return { kind: "error", data: errorFrame("bad_peer", "cannot send to yourself", to) };
  if (!isConnected(to)) return { kind: "error", data: errorFrame("peer_offline", "destination is not connected", to) };
  frame.peer = from;
  return { kind: "forward", to, data: toBinary(relayv1.FrameSchema, frame) };
}

/** How long a guest (a key the control plane can't place) may stay connected. */
export const GUEST_SECONDS = 10 * 60;
/** How many guests one network may have connected at once. */
export const MAX_GUESTS = 4;

/**
 * Asks the control plane whether a node may connect. Without one (a self-hosted relay)
 * everyone is a member. If it can't answer, the node is let in as a member too: an
 * outage of the control plane shouldn't cut paying networks off.
 */
export async function admission(
  cloud: { admit(networkId: string, relayId: string): Promise<Admission> } | undefined,
  networkId: string,
  nodeId: string,
  log: (msg: string, err: unknown) => void = (msg, err) => console.error(msg, err),
): Promise<Admission> {
  if (!cloud) return { ok: true, role: "member" };
  try {
    return await cloud.admit(networkId, nodeId);
  } catch (err) {
    log("relay: the control plane didn't answer; letting the node in", err);
    return { ok: true, role: "member" };
  }
}
