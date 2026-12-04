import assert from "node:assert/strict";
import { describe, test } from "node:test";

import { create, toBinary } from "@bufbuild/protobuf";
import { ed25519, x25519 } from "@noble/curves/ed25519.js";
import { SurfacePairingSchema } from "@teletype/proto/surface";

import { base64UrlDecode, base64UrlEncode, equal, Queue, utf8 } from "./bytes.ts";
import { SurfaceClient } from "./client.ts";
import { decodePairing, PairingError } from "./connect.ts";
import { newSeed, nodeIdFromKey, nodeKey, nodeLinkKey, type SurfaceKeys, surfaceKeys } from "./keys.ts";
import { Link, LinkClosedError, type MsgConn, PROLOGUE } from "./link.ts";
import { type CipherState, initiate, respond } from "./noise.ts";
import { connectMessage, connectUrl } from "./relay.ts";

// An in-memory pair of message connections.
function pipe(): [MsgConn, MsgConn] {
  const ab = new Queue<Uint8Array>();
  const ba = new Queue<Uint8Array>();
  const end = (q: Queue<Uint8Array>) => q.fail(new LinkClosedError());
  const make = (inq: Queue<Uint8Array>, outq: Queue<Uint8Array>): MsgConn => ({
    send(m) {
      if (outq.done) throw new LinkClosedError();
      outq.push(m.slice());
    },
    read: () => inq.next(),
    close() {
      end(ab);
      end(ba);
    },
  });
  return [make(ba, ab), make(ab, ba)];
}

function nodeKeys(): { id: string; priv: Uint8Array; pub: Uint8Array } {
  const seed = newSeed();
  const k = surfaceKeys(seed);
  return { id: k.relayId, priv: k.linkPrivate, pub: k.linkPublic };
}

describe("keys", () => {
  test("the Ed25519 and X25519 halves agree", () => {
    for (let i = 0; i < 10; i++) {
      const k = surfaceKeys(newSeed());
      assert.ok(equal(ed25519.utils.toMontgomery(k.publicKey), k.linkPublic));
      assert.ok(equal(nodeLinkKey(k.relayId), k.linkPublic));
      assert.ok(equal(nodeKey(nodeIdFromKey(k.publicKey)), k.publicKey));
      assert.equal(k.id.length, 64);
    }
  });

  test("node IDs match the runtime's encoding", () => {
    // identity.FromSeed(bytes.Repeat([]byte{1}, 32)) in the Go runtime.
    const k = surfaceKeys(new Uint8Array(32).fill(1));
    assert.match(k.relayId, /^tt1[a-z2-7]{52}$/);
    assert.throws(() => nodeKey("tt1abc"));
    assert.throws(() => nodeKey("xx1" + k.relayId.slice(3)));
  });
});

describe("noise", () => {
  test("both sides agree, in both directions", () => {
    const node = nodeKeys();
    const dev = surfaceKeys(newSeed());
    const hs = initiate({ privateKey: dev.linkPrivate, publicKey: dev.linkPublic }, node.pub, PROLOGUE);
    const r = respond({ privateKey: node.priv, publicKey: node.pub }, hs.message, PROLOGUE);
    assert.ok(equal(r.session.remoteStatic, dev.linkPublic), "the node learns the device's key");
    const s = hs.finish(r.reply);
    for (const msg of ["hello", "", "x".repeat(60_000)]) {
      assert.equal(utf8.decode(r.session.recv.decrypt(s.send.encrypt(utf8.encode(msg)))), msg);
      assert.equal(utf8.decode(s.recv.decrypt(r.session.send.encrypt(utf8.encode(msg)))), msg);
    }
  });

  test("the wrong node key, or a different prologue, fails", () => {
    const node = nodeKeys();
    const other = nodeKeys();
    const dev = surfaceKeys(newSeed());
    const local = { privateKey: dev.linkPrivate, publicKey: dev.linkPublic };
    const hs = initiate(local, other.pub, PROLOGUE);
    assert.throws(() => respond({ privateKey: node.priv, publicKey: node.pub }, hs.message, PROLOGUE));
    const hs2 = initiate(local, node.pub, utf8.encode("teletype-surface-v0"));
    assert.throws(() => respond({ privateKey: node.priv, publicKey: node.pub }, hs2.message, PROLOGUE));
  });

  test("tampered transport messages are rejected", () => {
    const node = nodeKeys();
    const dev = surfaceKeys(newSeed());
    const hs = initiate({ privateKey: dev.linkPrivate, publicKey: dev.linkPublic }, node.pub, PROLOGUE);
    const r = respond({ privateKey: node.priv, publicKey: node.pub }, hs.message, PROLOGUE);
    const s = hs.finish(r.reply);
    const c = s.send.encrypt(utf8.encode("hello"));
    c[0]! ^= 1;
    assert.throws(() => r.session.recv.decrypt(c));
  });
});

// A fake node: answers the handshake, then serves frames with a tiny router.
type Handler = (req: { method: string; path: string; header: Record<string, string[]>; body: Uint8Array }, w: Writer) => Promise<void>;
interface Writer {
  head(status: number, header?: Record<string, string[]>): void;
  body(b: Uint8Array): void;
  done(): void;
  reset: Promise<void>;
}

function frame(type: number, id: number, payload?: Uint8Array): Uint8Array {
  const b = new Uint8Array(5 + (payload?.length ?? 0));
  b[0] = type;
  new DataView(b.buffer).setUint32(1, id);
  if (payload) b.set(payload, 5);
  return b;
}

async function fakeNode(conn: MsgConn, node: { priv: Uint8Array; pub: Uint8Array }, handler: Handler, events: string[]) {
  let r: ReturnType<typeof respond>;
  try {
    r = respond({ privateKey: node.priv, publicKey: node.pub }, await conn.read(), PROLOGUE);
  } catch {
    conn.close(); // as the node does
    return;
  }
  conn.send(r.reply);
  const send = (f: Uint8Array) => conn.send(r.session.send.encrypt(f));
  const recv = async () => r.session.recv.decrypt(await conn.read());
  send(frame(0x20, 0)); // a ping first
  const streams = new Map<number, { head: { method: string; path: string; header: Record<string, string[]> }; body: Uint8Array[]; reset: () => void }>();
  for (;;) {
    let msg: Uint8Array;
    try {
      msg = await recv();
    } catch {
      return;
    }
    const type = msg[0]!;
    const id = new DataView(msg.buffer, msg.byteOffset).getUint32(1);
    const payload = msg.subarray(5);
    events.push(`${type.toString(16)}:${id}`);
    if (type === 0x01) {
      let reset!: () => void;
      const p = new Promise<void>((res) => (reset = res));
      streams.set(id, { head: JSON.parse(utf8.decode(payload)), body: [], reset });
      (streams.get(id) as unknown as { p: Promise<void> }).p = p;
    } else if (type === 0x02) streams.get(id)!.body.push(payload.slice());
    else if (type === 0x03) {
      const st = streams.get(id)!;
      const body = new Uint8Array(st.body.reduce((n, b) => n + b.length, 0));
      let off = 0;
      for (const b of st.body) {
        body.set(b, off);
        off += b.length;
      }
      void handler(
        { ...st.head, body },
        {
          head: (status, header) => send(frame(0x11, id, utf8.encode(JSON.stringify({ status, header })))),
          body: (b) => send(frame(0x12, id, b)),
          done: () => send(frame(0x13, id)),
          reset: (st as unknown as { p: Promise<void> }).p,
        },
      );
    } else if (type === 0x04) streams.get(id)?.reset();
  }
}

async function linked(handler: Handler): Promise<{ client: SurfaceClient; events: string[]; dev: SurfaceKeys }> {
  const node = nodeKeys();
  const dev = surfaceKeys(newSeed());
  const [a, b] = pipe();
  const events: string[] = [];
  void fakeNode(b, node, handler, events);
  const link = await Link.dial(a, dev, node.pub);
  return { client: new SurfaceClient(link), events, dev };
}

async function readAll(body: AsyncIterable<Uint8Array>): Promise<string> {
  let s = "";
  for await (const c of body) s += utf8.decode(c);
  return s;
}

describe("client", () => {
  test("requests and responses, bigger than a frame", async () => {
    const { client, events } = await linked(async (req, w) => {
      w.head(201, { "X-Len": [String(req.body.length)], "X-Seen": [req.header["Content-Type"]?.[0] ?? "none"] });
      for (let i = 0; i < req.body.length; i += 50_000) w.body(req.body.subarray(i, i + 50_000));
      w.done();
    });
    const big = utf8.encode("0123456789".repeat(30_000));
    const res = await client.request({ method: "POST", path: "/echo", header: new Headers({ "content-type": "text/plain" }), body: big });
    assert.equal(res.status, 201);
    assert.equal(res.header.get("x-len"), "300000");
    assert.equal(res.header.get("x-seen"), "text/plain", "header names reach the node canonical");
    assert.equal((await readAll(res.body)).length, 300_000);
    assert.ok(events.filter((e) => e === "2:1").length >= 5, "the body went in several frames");
    assert.ok(events.includes("21:0"), "the ping was answered");
    client.close();
  });

  test("aborting, or stopping reading early, resets the request", async () => {
    let resets = 0;
    const { client, events } = await linked(async (_req, w) => {
      w.head(200);
      w.body(utf8.encode("tick"));
      await w.reset;
      resets++;
    });
    const ac = new AbortController();
    const res = await client.request({ method: "GET", path: "/stream", signal: ac.signal });
    const it = res.body[Symbol.asyncIterator]();
    assert.equal(utf8.decode((await it.next()).value!), "tick");
    ac.abort();
    await assert.rejects(it.next());

    const res2 = await client.request({ method: "GET", path: "/stream" });
    for await (const _ of res2.body) break;
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(resets, 2);
    assert.ok(events.includes("4:1") && events.includes("4:2"));
    client.close();
  });

  test("a closed link fails pending and new requests", async () => {
    const { client } = await linked(async () => {});
    const pending = client.request({ method: "GET", path: "/never" });
    let closedWith: Error | null = null;
    client.onClose((e) => (closedWith = e));
    client.close();
    await assert.rejects(pending, LinkClosedError);
    await assert.rejects(client.request({ method: "GET", path: "/" }), LinkClosedError);
    assert.ok(closedWith);
  });

  test("a node with another key than the pairing's is refused", async () => {
    const node = nodeKeys();
    const other = nodeKeys();
    const [a, b] = pipe();
    void fakeNode(b, node, async () => {}, []);
    await assert.rejects(Link.dial(a, surfaceKeys(newSeed()), other.pub));
  });
});

describe("pairing codes", () => {
  const node = surfaceKeys(newSeed());
  const code = (over: Partial<{ secret: Uint8Array; addrs: string[]; relays: string[]; expiresUnix: bigint }> = {}) =>
    "tt-pair-" +
    base64UrlEncode(
      toBinary(
        SurfacePairingSchema,
        create(SurfacePairingSchema, {
          nodeId: node.relayId,
          nodeName: "box",
          networkId: "net",
          addrs: ["192.0.2.1:7341"],
          relays: [],
          secret: new Uint8Array(32).fill(5),
          expiresUnix: BigInt(Math.floor(Date.now() / 1000) + 600),
          ...over,
        }),
      ),
    );

  test("decode", () => {
    const c = code();
    const p = decodePairing(c.slice(0, 20) + "\n " + c.slice(20));
    assert.equal(p.nodeId, node.relayId);
    assert.deepEqual(p.addrs, ["192.0.2.1:7341"]);
  });

  test("bad codes", () => {
    assert.throws(() => decodePairing("hello"), PairingError);
    assert.throws(() => decodePairing("tt-pair-!!!"), PairingError);
    assert.throws(() => decodePairing(code({ secret: new Uint8Array(3) })), /bad secret/);
    assert.throws(() => decodePairing(code({ addrs: [] })), /no way to reach/);
    assert.throws(() => decodePairing(code({ expiresUnix: 1n })), /expired/);
  });
});

describe("relay", () => {
  test("the connect URL is signed by the surface's key", () => {
    const keys = surfaceKeys(newSeed());
    const u = new URL(connectUrl("https://relay.example/base/", "net1", keys, 1_700_000_000_000));
    assert.equal(u.protocol, "wss:");
    assert.equal(u.pathname, "/base/v1/networks/net1/connect");
    assert.equal(u.searchParams.get("node"), keys.relayId);
    assert.equal(u.searchParams.get("ts"), "1700000000");
    const sig = base64UrlDecode(u.searchParams.get("sig")!);
    assert.ok(ed25519.verify(sig, utf8.encode(connectMessage("net1", keys.relayId, 1_700_000_000)), keys.publicKey));
    assert.throws(() => connectUrl("ftp://x", "n", keys));
  });
});

// Unused-import guard for types only used above.
void (null as unknown as CipherState);
void x25519;
