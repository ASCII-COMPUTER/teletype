// WebSocket transports. Browsers, React Native and Node (22+) all have a global
// WebSocket; pass another constructor to use something else.

import { Queue } from "./bytes.ts";
import { LinkClosedError, type MsgConn } from "./link.ts";
import { MAX_MESSAGE } from "./noise.ts";

/** Where a node serves surface links on its peer port. */
export const WEBSOCKET_PATH = "/v1/surface";

/** The bits of the WebSocket API used here. */
export interface WebSocketLike {
  binaryType: string;
  readonly readyState: number;
  send(data: Uint8Array | ArrayBuffer): void;
  close(code?: number, reason?: string): void;
  onopen: ((ev: unknown) => void) | null;
  onmessage: ((ev: { data: unknown }) => void) | null;
  onclose: ((ev: { code?: number; reason?: string }) => void) | null;
  onerror: ((ev: unknown) => void) | null;
}

export type WebSocketConstructor = new (url: string) => WebSocketLike;

export function defaultWebSocket(): WebSocketConstructor {
  const ws = (globalThis as { WebSocket?: WebSocketConstructor }).WebSocket;
  if (!ws) throw new Error("no WebSocket implementation; pass one in the options");
  return ws;
}

const OPEN = 1;

/**
 * Opens a WebSocket and resolves once it's open. Binary messages are delivered to
 * onMessage; the socket's end (or failing to open) to onClose.
 */
export function openWebSocket(
  url: string,
  WebSocket: WebSocketConstructor,
  handlers: { onMessage(data: Uint8Array): void; onClose(err: Error): void },
  timeoutMs = 10_000,
): Promise<WebSocketLike> {
  return new Promise((resolve, reject) => {
    let ws: WebSocketLike;
    try {
      ws = new WebSocket(url);
    } catch (e) {
      reject(e);
      return;
    }
    ws.binaryType = "arraybuffer";
    let opened = false;
    const timer = setTimeout(() => {
      if (!opened) {
        ws.onclose = null;
        ws.close();
        reject(new Error(`connecting to ${redact(url)} timed out`));
      }
    }, timeoutMs);
    ws.onopen = () => {
      opened = true;
      clearTimeout(timer);
      resolve(ws);
    };
    ws.onmessage = (ev) => {
      const d = ev.data;
      if (d instanceof ArrayBuffer) handlers.onMessage(new Uint8Array(d));
      else if (ArrayBuffer.isView(d)) handlers.onMessage(new Uint8Array(d.buffer, d.byteOffset, d.byteLength));
      // Text messages aren't part of either protocol; they're ignored.
    };
    ws.onerror = () => {};
    ws.onclose = (ev) => {
      clearTimeout(timer);
      const why = ev?.reason ? `: ${ev.reason}` : ev?.code ? ` (code ${ev.code})` : "";
      if (!opened) reject(new Error(`couldn't connect to ${redact(url)}${why}`));
      else handlers.onClose(new LinkClosedError(`connection closed${why}`));
    };
  });
}

/** Strips the query (the relay URL carries a signature) from URLs in errors. */
function redact(url: string): string {
  const i = url.indexOf("?");
  return i < 0 ? url : url.slice(0, i);
}

/** A link transport over a WebSocket straight to a node: one message per WebSocket message. */
export async function webSocketConn(url: string, WebSocket: WebSocketConstructor = defaultWebSocket()): Promise<MsgConn> {
  const q = new Queue<Uint8Array>();
  const ws = await openWebSocket(url, WebSocket, {
    onMessage: (b) => (b.length > MAX_MESSAGE ? q.fail(new Error("surface link: message too long")) : q.push(b)),
    onClose: (err) => q.fail(err),
  });
  return {
    send(message) {
      if (q.done || ws.readyState !== OPEN) throw new LinkClosedError();
      ws.send(message);
    },
    read: () => q.next(),
    close() {
      q.fail(new LinkClosedError());
      ws.close();
    },
  };
}

/** The surface URL on a node's peer address ("host:port"). */
export function directUrl(addr: string): string {
  return `ws://${addr}${WEBSOCKET_PATH}`;
}
