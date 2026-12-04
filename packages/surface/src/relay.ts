// The relayed route. A surface connects to its node's relay much as a node does (with
// a signed URL, under its own key), opens a stream to the node, and runs the link on
// it. The relay forwards ciphertext it can't read. See proto/teletype/relay/v1.

import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
import { FrameSchema, RelayErrorSchema } from "@teletype/proto/relay";

import { base64UrlEncode, concat, Queue, utf8 } from "./bytes.ts";
import type { SurfaceKeys } from "./keys.ts";
import { LinkClosedError, type MsgConn } from "./link.ts";
import { MAX_MESSAGE } from "./noise.ts";
import { defaultWebSocket, openWebSocket, type WebSocketConstructor } from "./websocket.ts";

/** Starts a surface link on a relayed stream, telling it apart from a peer's TLS. */
export const STREAM_MAGIC = utf8.encode("TTS1");

// Mux messages inside Frame.payload: [type | 0x80 if from the opener][stream u32 BE][data].
const MUX_OPEN = 1;
const MUX_DATA = 2;
const MUX_CLOSE = 3;
const FROM_OPENER = 0x80;
const STREAM_ID = 1; // one stream per relay connection

/** The string signed to connect; must match the relay (apps/relay/src/core.ts). */
export function connectMessage(networkId: string, nodeId: string, ts: number): string {
  return `teletype-relay-v1\n${networkId}\n${nodeId}\n${ts}`;
}

/** The signed WebSocket URL for joining a network on a relay. */
export function connectUrl(relay: string, networkId: string, keys: SurfaceKeys, now = Date.now()): string {
  const u = new URL(relay);
  if (u.protocol === "https:" || u.protocol === "wss:") u.protocol = "wss:";
  else if (u.protocol === "http:" || u.protocol === "ws:") u.protocol = "ws:";
  else throw new Error(`relay url ${JSON.stringify(relay)}: scheme must be https, wss, http or ws`);
  const ts = Math.floor(now / 1000);
  const sig = keys.sign(utf8.encode(connectMessage(networkId, keys.relayId, ts)));
  u.pathname = u.pathname.replace(/\/+$/, "") + `/v1/networks/${encodeURIComponent(networkId)}/connect`;
  u.search = new URLSearchParams({ node: keys.relayId, ts: String(ts), sig: base64UrlEncode(sig) }).toString();
  return u.toString();
}

function mux(type: number, data?: Uint8Array): Uint8Array {
  const b = new Uint8Array(5 + (data?.length ?? 0));
  b[0] = type | FROM_OPENER;
  new DataView(b.buffer).setUint32(1, STREAM_ID);
  if (data) b.set(data, 5);
  return b;
}

/**
 * Opens a stream to node through the relay. Messages are length-prefixed (two bytes,
 * big-endian) on the stream, after STREAM_MAGIC.
 */
export async function relayConn(opts: {
  relay: string;
  networkId: string;
  node: string;
  keys: SurfaceKeys;
  WebSocket?: WebSocketConstructor;
}): Promise<MsgConn> {
  const q = new Queue<Uint8Array>();
  let buf: Uint8Array = new Uint8Array(0);
  let closed = false;

  const onFrame = (data: Uint8Array) => {
    let f;
    try {
      f = fromBinary(FrameSchema, data);
    } catch {
      return;
    }
    if (f.peer === "") {
      try {
        const re = fromBinary(RelayErrorSchema, f.payload);
        if (re.code === "peer_offline" && re.peer === opts.node) {
          q.fail(new LinkClosedError("the node isn't connected to the relay"));
          ws.close();
        }
      } catch {
        // Not a relay error we understand.
      }
      return;
    }
    const p = f.payload;
    // Only the node's replies on our stream: not from the opener, stream 1.
    if (f.peer !== opts.node || p.length < 5 || p[0]! & FROM_OPENER) return;
    if (new DataView(p.buffer, p.byteOffset, p.byteLength).getUint32(1) !== STREAM_ID) return;
    switch (p[0]) {
      case MUX_DATA:
        buf = concat(buf, p.subarray(5));
        while (buf.length >= 2) {
          const n = (buf[0]! << 8) | buf[1]!;
          if (buf.length < 2 + n) break;
          q.push(buf.slice(2, 2 + n));
          buf = buf.subarray(2 + n);
        }
        break;
      case MUX_CLOSE:
        q.fail(new LinkClosedError());
        ws.close();
        break;
    }
  };

  const ws = await openWebSocket(connectUrl(opts.relay, opts.networkId, opts.keys), opts.WebSocket ?? defaultWebSocket(), {
    onMessage: onFrame,
    onClose: (err) => q.fail(err),
  });
  const send = (payload: Uint8Array) => ws.send(toBinary(FrameSchema, create(FrameSchema, { peer: opts.node, payload })));
  send(mux(MUX_OPEN));
  send(mux(MUX_DATA, STREAM_MAGIC));

  return {
    send(message) {
      if (closed || q.done) throw new LinkClosedError();
      if (message.length > MAX_MESSAGE) throw new Error("surface link: message too long");
      const data = new Uint8Array(2 + message.length);
      data[0] = message.length >> 8;
      data[1] = message.length & 0xff;
      data.set(message, 2);
      send(mux(MUX_DATA, data));
    },
    read: () => q.next(),
    close() {
      if (closed) return;
      closed = true;
      q.fail(new LinkClosedError());
      try {
        send(mux(MUX_CLOSE));
      } catch {
        // Already gone.
      }
      ws.close();
    },
  };
}
