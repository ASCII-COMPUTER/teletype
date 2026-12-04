import assert from "node:assert/strict";
import { describe, test } from "node:test";

import { type Attempt, type Connection, firstToConnect, type NodeRecord } from "./connect.ts";
import { Fleet, nodeTransport } from "./fleet.ts";
import { newSeed, surfaceKeys } from "./keys.ts";
import { requestPath } from "./transport.ts";

const rec = (id: string, extra: Partial<NodeRecord> = {}): NodeRecord => ({
  nodeId: id,
  nodeName: id,
  networkId: "net1",
  addrs: [`${id}:7341`],
  relays: [],
  ...extra,
});

// fakeConn is a Connection whose link can be dropped.
function fakeConn(node: NodeRecord): Connection & { drop(): void } {
  let closed = false;
  const listeners: ((e: Error) => void)[] = [];
  const drop = () => {
    if (closed) return;
    closed = true;
    for (const f of listeners) f(new Error("link closed"));
  };
  const client = {
    get closed() {
      return closed;
    },
    onClose(f: (e: Error) => void) {
      if (closed) f(new Error("link closed"));
      else listeners.push(f);
    },
    close: drop,
  };
  return { node, route: { kind: "direct", addr: node.addrs[0]! }, client, transport: {}, close: drop, drop } as unknown as Connection & {
    drop(): void;
  };
}

// dialer fakes connect: nodes in down fail; it counts attempts and keeps the
// connections it made.
function dialer(down = new Set<string>()) {
  const attempts = new Map<string, number>();
  const made: (Connection & { drop(): void })[] = [];
  const connect = async (node: NodeRecord) => {
    attempts.set(node.nodeId, (attempts.get(node.nodeId) ?? 0) + 1);
    await new Promise((r) => setTimeout(r, 5));
    if (down.has(node.nodeId)) throw new Error(`couldn't reach ${node.nodeId}`);
    const c = fakeConn(node);
    made.push(c);
    return c;
  };
  return { connect, attempts, made, down };
}

const keys = surfaceKeys(newSeed());

describe("fleet", () => {
  test("shares attempts and reuses connections", async () => {
    const d = dialer();
    const fleet = new Fleet(keys, [rec("a"), rec("b")], { connect: d.connect });
    const [c1, c2] = await Promise.all([fleet.connection("a"), fleet.connection("a")]);
    assert.equal(c1, c2);
    assert.equal(d.attempts.get("a"), 1);
    assert.equal(await fleet.connection("a"), c1);
    assert.equal(fleet.state("a").state, "connected");
    assert.equal(fleet.state("b").state, "idle");
    await assert.rejects(fleet.connection("zzz"), /unknown node/);
  });

  test("reconnects after a link drops", async () => {
    const d = dialer();
    const fleet = new Fleet(keys, [rec("a")], { connect: d.connect });
    let changes = 0;
    fleet.subscribe(() => changes++);
    const c1 = await fleet.connection("a");
    d.made[0]!.drop();
    assert.equal(fleet.state("a").state, "idle");
    const c2 = await fleet.connection("a");
    assert.notEqual(c1, c2);
    assert.equal(d.attempts.get("a"), 2);
    assert.ok(changes >= 4); // connecting, connected, idle, connecting, connected
  });

  test("fails fast after a failure, until retried or the wait is over", async () => {
    let now = 1000;
    const d = dialer(new Set(["a"]));
    const fleet = new Fleet(keys, [rec("a")], { connect: d.connect, now: () => now, retryAfterMs: 5000 });
    await assert.rejects(fleet.connection("a"), /couldn't reach a/);
    await assert.rejects(fleet.connection("a"), /couldn't reach a/);
    assert.equal(d.attempts.get("a"), 1);
    const s = fleet.state("a");
    assert.equal(s.state, "offline");
    d.down.clear();
    now += 6000;
    await fleet.connection("a");
    assert.equal(d.attempts.get("a"), 2);
    // retry skips the wait.
    d.made[0]!.drop();
    d.down.add("a");
    await assert.rejects(fleet.connection("a"));
    d.down.clear();
    await fleet.connection("a", { retry: true });
    assert.equal(d.attempts.get("a"), 4);
  });

  test("any and all", async () => {
    const d = dialer(new Set(["a"]));
    const fleet = new Fleet(keys, [rec("a"), rec("b"), rec("c")], { connect: d.connect });
    const any = await fleet.any();
    assert.equal(any.node.nodeId, "b");
    const { connections, errors } = await fleet.all({ retry: true });
    assert.deepEqual(
      connections.map((c) => c.node.nodeId),
      ["b", "c"],
    );
    assert.deepEqual([...errors.keys()], ["a"]);
    // An open connection is preferred over trying again.
    assert.equal(await fleet.any(), any);
    d.down.add("b").add("c");
    fleet.disconnect();
    await assert.rejects(fleet.any(), /couldn't reach a\ncouldn't reach b\ncouldn't reach c/);
  });

  test("refresh follows the network's membership", async () => {
    const d = dialer();
    let members: NodeRecord[] = [rec("a", { addrs: [] }), rec("b", { nodeName: "server" }), rec("c")];
    const fleet = new Fleet(keys, [rec("a"), rec("old")], { connect: d.connect, members: async () => members });
    const conn = await fleet.connection("old");
    await fleet.refresh();
    assert.deepEqual(
      fleet.nodes.map((n) => n.nodeId),
      ["a", "b", "c"],
    );
    assert.deepEqual(fleet.node("a")!.addrs, ["a:7341"], "kept a's known address");
    assert.equal(fleet.node("b")!.nodeName, "server");
    assert.ok(conn.client.closed, "the departed member's connection was closed");
    // Another network's answer (or none) changes nothing.
    members = [rec("x", { networkId: "other" })];
    await fleet.refresh();
    assert.equal(fleet.nodes.length, 3);
    members = [];
    await fleet.refresh();
    assert.equal(fleet.nodes.length, 3);
  });

  test("close", async () => {
    const d = dialer();
    const fleet = new Fleet(keys, [rec("a")], { connect: d.connect });
    const c = await fleet.connection("a");
    fleet.close();
    assert.ok(c.client.closed);
    await assert.rejects(fleet.connection("a"), /closed/);
    assert.throws(() => new Fleet(keys, []), /at least one node/);
  });
});

test("requestPath", () => {
  assert.equal(requestPath("http://surface/teletype.v1.NodeService/GetNodeInfo"), "/teletype.v1.NodeService/GetNodeInfo");
  assert.equal(requestPath("http://surface/a/b?x=1#frag"), "/a/b?x=1");
  assert.equal(requestPath("https://elsewhere:8080/a"), "/a");
  assert.equal(requestPath("http://surface"), "/");
});

test("adopt", async () => {
  const d = dialer();
  const fleet = new Fleet(keys, [rec("a")], { connect: d.connect });
  const c = fakeConn(rec("a"));
  fleet.adopt(c);
  assert.equal(await fleet.connection("a"), c);
  assert.equal(d.attempts.get("a"), undefined);
  c.drop();
  assert.equal(fleet.state("a").state, "idle");
  const stranger = fakeConn(rec("b"));
  fleet.adopt(stranger);
  assert.ok(stranger.client.closed, "a connection to a node outside the fleet is closed");
});

describe("firstToConnect", () => {
  // attempt makes a fake route that settles after ms, and records what happened to it.
  const log: string[] = [];
  const attempt = (label: string, opts: { delay?: number; direct?: boolean; ms: number; fail?: boolean }): Attempt<{ close(): void; label: string }> => ({
    label,
    delay: opts.delay ?? 0,
    direct: opts.direct ?? true,
    start: () => {
      log.push(`start ${label}`);
      return new Promise((resolve, reject) =>
        setTimeout(() => (opts.fail ? reject(new Error("refused")) : resolve({ label, close: () => log.push(`close ${label}`) })), opts.ms),
      );
    },
  });
  const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));

  test("a direct address that answers in time wins; the relay never starts", async () => {
    log.length = 0;
    const c = await firstToConnect([attempt("lan", { ms: 5 }), attempt("relay", { direct: false, delay: 100, ms: 1 })]);
    assert.equal(c.label, "lan");
    await wait(150);
    assert.deepEqual(log, ["start lan"]);
  });

  test("a slow direct address loses to the relay, and is closed when it answers", async () => {
    log.length = 0;
    const c = await firstToConnect([attempt("lan", { ms: 120 }), attempt("relay", { direct: false, delay: 30, ms: 5 })]);
    assert.equal(c.label, "relay");
    await wait(150);
    assert.deepEqual(log, ["start lan", "start relay", "close lan"]);
  });

  test("the relay starts at once when every direct address failed", async () => {
    log.length = 0;
    const t0 = Date.now();
    const c = await firstToConnect([
      attempt("lan1", { ms: 5, fail: true }),
      attempt("lan2", { ms: 10, fail: true }),
      attempt("relay", { direct: false, delay: 5000, ms: 5 }),
    ]);
    assert.equal(c.label, "relay");
    assert.ok(Date.now() - t0 < 1000);
  });

  test("every error when nothing works", async () => {
    await assert.rejects(
      firstToConnect([attempt("lan", { ms: 1, fail: true }), attempt("relay", { direct: false, delay: 10, ms: 1, fail: true })]),
      /lan: refused\n {2}relay: refused/,
    );
    await assert.rejects(firstToConnect([]), /no addresses or relays/);
  });
});

test("nodeTransport follows the fleet's connection", async () => {
  const d = dialer();
  // Each connection's transport answers with the connection's number.
  const connect = async (node: NodeRecord) => {
    const c = await d.connect(node);
    const n = d.made.length;
    (c as { transport: unknown }).transport = { unary: async () => `unary ${n}`, stream: async () => `stream ${n}` };
    return c;
  };
  const fleet = new Fleet(keys, [rec("a")], { connect });
  const t = nodeTransport(fleet, "a");
  const call = (k: "unary" | "stream") => (t[k] as unknown as () => Promise<string>)();
  assert.equal(await call("unary"), "unary 1");
  assert.equal(await call("stream"), "stream 1");
  d.made[0]!.drop();
  assert.equal(await call("unary"), "unary 2");
});
