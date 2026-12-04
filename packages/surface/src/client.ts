// HTTP requests over a link, framed as the node expects (apps/runtime/internal/surface/
// frames.go). Each request is a stream: open, data, end; the node answers head, body,
// done (or abort). Either side can reset. The node pings idle links; we answer.

import { Queue, utf8 } from "./bytes.ts";
import { type Link, LinkClosedError, MAX_PLAINTEXT } from "./link.ts";

const OPEN = 0x01;
const DATA = 0x02;
const END = 0x03;
const RESET = 0x04;
const HEAD = 0x11;
const BODY = 0x12;
const DONE = 0x13;
const ABORT = 0x14;
const PING = 0x20;
const PONG = 0x21;
const HEADER_LEN = 5;
const MAX_CHUNK = MAX_PLAINTEXT - HEADER_LEN;

function frame(type: number, stream: number, payload?: Uint8Array): Uint8Array {
  const b = new Uint8Array(HEADER_LEN + (payload?.length ?? 0));
  b[0] = type;
  new DataView(b.buffer).setUint32(1, stream);
  if (payload) b.set(payload, HEADER_LEN);
  return b;
}

export interface SurfaceRequest {
  method: string;
  /** The path and query, e.g. "/teletype.v1.NodeService/GetNodeInfo". */
  path: string;
  header?: Headers;
  body?: Uint8Array;
  signal?: AbortSignal;
}

export interface SurfaceResponse {
  status: number;
  header: Headers;
  body: AsyncIterable<Uint8Array>;
}

interface Stream {
  head: { resolve(h: { status: number; header: Headers }): void; reject(e: unknown): void };
  body: Queue<Uint8Array>;
}

/** Sends requests to the node over a link. */
export class SurfaceClient {
  private link: Link;
  private streams = new Map<number, Stream>();
  private nextId = 0;
  private error: Error | null = null;
  private closeListeners: ((err: Error) => void)[] = [];

  constructor(link: Link) {
    this.link = link;
    void this.readLoop();
  }

  /** Whether the link has ended. */
  get closed(): boolean {
    return this.error !== null;
  }

  /** Calls f once the link ends. */
  onClose(f: (err: Error) => void): void {
    if (this.error) f(this.error);
    else this.closeListeners.push(f);
  }

  close(): void {
    this.link.close();
    this.end(new LinkClosedError());
  }

  private end(err: Error): void {
    if (this.error) return;
    this.error = err;
    for (const s of this.streams.values()) {
      s.head.reject(err);
      s.body.fail(err);
    }
    this.streams.clear();
    for (const f of this.closeListeners.splice(0)) f(err);
  }

  private async readLoop(): Promise<void> {
    for (;;) {
      let msg: Uint8Array;
      try {
        msg = await this.link.recv();
      } catch (e) {
        this.end(e instanceof Error ? e : new LinkClosedError());
        return;
      }
      if (msg.length < HEADER_LEN) {
        this.link.close();
        this.end(new LinkClosedError("surface link: malformed frame"));
        return;
      }
      const type = msg[0]!;
      const id = new DataView(msg.buffer, msg.byteOffset, msg.byteLength).getUint32(1);
      const payload = msg.subarray(HEADER_LEN);
      if (type === PING) {
        this.trySend(frame(PONG, 0));
        continue;
      }
      const s = this.streams.get(id);
      if (!s) continue;
      switch (type) {
        case HEAD: {
          let h: { status?: number; header?: Record<string, string[]> };
          try {
            h = JSON.parse(utf8.decode(payload));
          } catch {
            this.fail(id, new Error("surface link: malformed response head"));
            break;
          }
          const header = new Headers();
          for (const [k, vs] of Object.entries(h.header ?? {})) for (const v of vs) header.append(k, v);
          s.head.resolve({ status: h.status ?? 0, header });
          break;
        }
        case BODY:
          s.body.push(payload.slice());
          break;
        case DONE:
          this.streams.delete(id);
          s.body.fail(DONE_SIGNAL);
          s.head.reject(new Error("surface link: response ended before its head"));
          break;
        case ABORT:
          this.fail(id, new Error(`surface request failed: ${utf8.decode(payload)}`));
          break;
      }
    }
  }

  private fail(id: number, err: Error): void {
    const s = this.streams.get(id);
    if (!s) return;
    this.streams.delete(id);
    s.head.reject(err);
    s.body.fail(err);
  }

  private trySend(f: Uint8Array): boolean {
    try {
      this.link.send(f);
      return true;
    } catch {
      return false;
    }
  }

  /** Sends a request and resolves once the response's head arrives. */
  async request(req: SurfaceRequest): Promise<SurfaceResponse> {
    if (this.error) throw this.error;
    req.signal?.throwIfAborted();
    const id = ++this.nextId;
    const body = new Queue<Uint8Array>();
    let resolveHead!: (h: { status: number; header: Headers }) => void;
    let rejectHead!: (e: unknown) => void;
    const head = new Promise<{ status: number; header: Headers }>((res, rej) => {
      resolveHead = res;
      rejectHead = rej;
    });
    head.catch(() => {}); // a stream can fail before anyone awaits its head
    this.streams.set(id, { head: { resolve: resolveHead, reject: rejectHead }, body });

    const header: Record<string, string[]> = {};
    req.header?.forEach((v, k) => {
      // Headers joins repeated values with ", "; the node only needs them as given.
      (header[canonical(k)] ??= []).push(v);
    });
    this.link.send(frame(OPEN, id, utf8.encode(JSON.stringify({ method: req.method, path: req.path, header }))));
    const b = req.body ?? new Uint8Array(0);
    for (let off = 0; off < b.length; off += MAX_CHUNK) this.link.send(frame(DATA, id, b.subarray(off, off + MAX_CHUNK)));
    this.link.send(frame(END, id));

    const onAbort = () => {
      if (this.streams.has(id)) this.trySend(frame(RESET, id));
      this.fail(id, req.signal!.reason instanceof Error ? req.signal!.reason : new Error("aborted"));
    };
    req.signal?.addEventListener("abort", onAbort, { once: true });
    const release = () => req.signal?.removeEventListener("abort", onAbort);

    let h;
    try {
      h = await head;
    } catch (e) {
      release();
      throw e;
    }
    const client = this;
    async function* read(): AsyncGenerator<Uint8Array> {
      let finished = false;
      try {
        for (;;) {
          let chunk: Uint8Array;
          try {
            chunk = await body.next();
          } catch (e) {
            if (e === DONE_SIGNAL) {
              finished = true;
              return;
            }
            throw e;
          }
          yield chunk;
        }
      } finally {
        release();
        // Stopped reading early: cancel the response on the node.
        if (!finished && client.streams.has(id)) {
          client.trySend(frame(RESET, id));
          client.fail(id, new LinkClosedError("response cancelled"));
        }
      }
    }
    return { status: h.status, header: h.header, body: read() };
  }
}

const DONE_SIGNAL = Symbol("done");

/** Go's canonical header form ("content-type" becomes "Content-Type"). */
function canonical(k: string): string {
  return k.replace(/(^|-)([a-z])/g, (_, d: string, c: string) => d + c.toUpperCase());
}
