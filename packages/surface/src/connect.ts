// Pairing a surface with a node, and connecting to it afterwards: straight to one of
// its addresses when the surface can reach it, otherwise through its relay.

import { fromBinary } from "@bufbuild/protobuf";
import { type Client, createClient, type Transport } from "@connectrpc/connect";
import { type SurfacePairing, SurfacePairingSchema, SurfaceService } from "@teletype/proto/surface";

import { base64UrlDecode } from "./bytes.ts";
import { SurfaceClient } from "./client.ts";
import { nodeKey, nodeLinkKey, type SurfaceKeys } from "./keys.ts";
import { Link, type MsgConn } from "./link.ts";
import { relayConn } from "./relay.ts";
import { createSurfaceTransport } from "./transport.ts";
import { directUrl, webSocketConn, type WebSocketConstructor } from "./websocket.ts";

/** Starts every pairing code (and QR code). */
export const PAIRING_PREFIX = "tt-pair-";

/** What a surface keeps about a node it's paired with. Not secret. */
export interface NodeRecord {
  nodeId: string;
  nodeName: string;
  networkId: string;
  /** Peer addresses ("host:port") to try directly. */
  addrs: string[];
  /** Relay URLs to fall back on. */
  relays: string[];
}

export class PairingError extends Error {
  override name = "PairingError";
}

/** Parses and checks a pairing code. Whitespace is ignored. */
export function decodePairing(code: string, now = Date.now()): SurfacePairing {
  const raw = code.replace(/\s+/g, "");
  if (!raw.startsWith(PAIRING_PREFIX)) throw new PairingError(`not a pairing code (it should start with "${PAIRING_PREFIX}")`);
  let p: SurfacePairing;
  try {
    p = fromBinary(SurfacePairingSchema, base64UrlDecode(raw.slice(PAIRING_PREFIX.length)));
    nodeKey(p.nodeId);
  } catch {
    throw new PairingError("invalid pairing code");
  }
  if (p.secret.length !== 32) throw new PairingError("invalid pairing code: bad secret");
  if (p.addrs.length === 0 && p.relays.length === 0) throw new PairingError("invalid pairing code: no way to reach the node");
  if (Math.floor(now / 1000) > Number(p.expiresUnix)) throw new PairingError("this pairing code has expired; make a new one");
  return p;
}

export type Route = { kind: "direct"; addr: string } | { kind: "relay"; relay: string };

/** A live connection to a node. */
export interface Connection {
  readonly node: NodeRecord;
  readonly route: Route;
  readonly client: SurfaceClient;
  /** For generated Connect clients: createClient(NodeService, conn.transport). */
  readonly transport: Transport;
  close(): void;
}

export interface ConnectOptions {
  WebSocket?: WebSocketConstructor;
  /** How long to try each direct address before moving on (default 3s). */
  directTimeoutMs?: number;
  /** Skip direct addresses (a page on https can't open ws:// to them anyway). */
  relayOnly?: boolean;
}

/** Connects to a paired node, trying its addresses directly, then its relays. */
export async function connect(node: NodeRecord, keys: SurfaceKeys, opts: ConnectOptions = {}): Promise<Connection> {
  const linkKey = nodeLinkKey(node.nodeId);
  const errors: string[] = [];
  const attempt = async (route: Route, open: () => Promise<MsgConn>): Promise<Connection | null> => {
    try {
      const link = await Link.dial(await open(), keys, linkKey);
      const client = new SurfaceClient(link);
      return { node, route, client, transport: createSurfaceTransport(client), close: () => client.close() };
    } catch (e) {
      errors.push(`${route.kind === "direct" ? route.addr : route.relay}: ${e instanceof Error ? e.message : String(e)}`);
      return null;
    }
  };
  if (!opts.relayOnly) {
    for (const addr of node.addrs) {
      const c = await attempt({ kind: "direct", addr }, () =>
        withDeadline(webSocketConn(directUrl(addr), opts.WebSocket), opts.directTimeoutMs ?? 3000),
      );
      if (c) return c;
    }
  }
  for (const relay of node.relays) {
    const c = await attempt({ kind: "relay", relay }, () =>
      relayConn({ relay, networkId: node.networkId, node: node.nodeId, keys, WebSocket: opts.WebSocket }),
    );
    if (c) return c;
  }
  throw new Error(`couldn't reach ${node.nodeName || node.nodeId}:\n  ${errors.join("\n  ") || "it has no addresses or relays"}`);
}

/** Closes a connection that opens too late, so a slow address doesn't leak. */
function withDeadline(p: Promise<MsgConn>, ms: number): Promise<MsgConn> {
  return new Promise((resolve, reject) => {
    let late = false;
    const timer = setTimeout(() => {
      late = true;
      reject(new Error("timed out"));
    }, ms);
    p.then(
      (c) => {
        clearTimeout(timer);
        if (late) c.close();
        else resolve(c);
      },
      (e) => {
        clearTimeout(timer);
        reject(e);
      },
    );
  });
}

export interface PairOptions extends ConnectOptions {
  /** The device's name as the node lists it, e.g. "Pixel 9". */
  name: string;
  /** e.g. "ios", "android", "macos", "windows", "web". */
  platform: string;
}

/**
 * Pairs this surface with the node in a pairing code. Keep the returned record (and
 * the keys' seed) to connect again later; the connection stays open for use.
 */
export async function pair(code: string, keys: SurfaceKeys, opts: PairOptions): Promise<Connection> {
  const p = decodePairing(code);
  const node: NodeRecord = { nodeId: p.nodeId, nodeName: p.nodeName, networkId: p.networkId, addrs: p.addrs, relays: p.relays };
  const conn = await connect(node, keys, opts);
  try {
    const surfaces: Client<typeof SurfaceService> = createClient(SurfaceService, conn.transport);
    const res = await surfaces.pair({ secret: p.secret, surfaceId: keys.id, name: opts.name, platform: opts.platform });
    return { ...conn, node: { ...node, nodeName: res.nodeName || node.nodeName, networkId: res.networkId || node.networkId } };
  } catch (e) {
    conn.close();
    throw e;
  }
}
