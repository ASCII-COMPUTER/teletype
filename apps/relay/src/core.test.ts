import { test } from "node:test";
import assert from "node:assert/strict";
import { create, fromBinary, toBinary } from "@bufbuild/protobuf";
// The relay API alone: the full package has TypeScript enums, which Node's type
// stripping (used to run the tests) can't load.
import * as relayv1 from "@teletype/proto/relay";
import { admission, connectMessage, parseNodeId, routeFrame, verifyConnect } from "./core.ts";
import type { Admission } from "./env.ts";

// Cross-language vectors: the Go runtime's identity tests assert the same values for a
// key derived from a seed of 32 0x07 bytes. Ed25519 signatures are deterministic.
const VECTOR_NODE = "tt15jfgyy7ctrjavpxvkb5rglwf7gkuo5vox27hxescd3vgsfcg2iwa";
const VECTOR_NETWORK = "test-network-0001";
const VECTOR_TS = 1767225600;
const VECTOR_SIG = "atzIB_q3_pQ5M1fsug8hizelHXqtLSIHixi70K_LsCcmCLInaSfNmohGtCW8rNeiwpN0A9nUEkhDh-HaCjcKBA";

const OTHER_NODE = "tt1" + "a".repeat(52);

test("parseNodeId accepts canonical IDs only", () => {
  assert.equal(parseNodeId(VECTOR_NODE)?.length, 32);
  assert.equal(parseNodeId(VECTOR_NODE.toUpperCase()), null);
  assert.equal(parseNodeId("tt1abc"), null);
  assert.equal(parseNodeId("xx1" + VECTOR_NODE.slice(3)), null);
});

test("verifyConnect accepts the Go-compatible vector", async () => {
  const res = await verifyConnect({
    networkId: VECTOR_NETWORK,
    nodeId: VECTOR_NODE,
    ts: String(VECTOR_TS),
    sig: VECTOR_SIG,
    nowSeconds: VECTOR_TS + 10,
  });
  assert.deepEqual(res, { ok: true, nodeId: VECTOR_NODE });
});

test("verifyConnect rejects wrong network, stale timestamp and bad signature", async () => {
  const base = { networkId: VECTOR_NETWORK, nodeId: VECTOR_NODE, ts: String(VECTOR_TS), sig: VECTOR_SIG, nowSeconds: VECTOR_TS };
  assert.equal((await verifyConnect({ ...base, networkId: "other-network-0001" })).ok, false);
  assert.equal((await verifyConnect({ ...base, nowSeconds: VECTOR_TS + 3600 })).ok, false);
  assert.equal((await verifyConnect({ ...base, sig: VECTOR_SIG.replace(/^a/, "b") })).ok, false);
  assert.equal((await verifyConnect({ ...base, sig: null })).ok, false);
  assert.equal((await verifyConnect({ ...base, networkId: "BAD" })).ok, false);
});

test("connectMessage format is stable", () => {
  assert.equal(connectMessage("n", "tt1x", 5), "teletype-relay-v1\nn\ntt1x\n5");
});

function frame(peer: string, payload = new Uint8Array([1, 2, 3])): Uint8Array {
  return toBinary(relayv1.FrameSchema, create(relayv1.FrameSchema, { peer, payload }));
}

test("routeFrame forwards and rewrites peer to the sender", () => {
  const res = routeFrame(VECTOR_NODE, frame(OTHER_NODE), () => true);
  assert.equal(res.kind, "forward");
  if (res.kind !== "forward") return;
  assert.equal(res.to, OTHER_NODE);
  const out = fromBinary(relayv1.FrameSchema, res.data);
  assert.equal(out.peer, VECTOR_NODE);
  assert.deepEqual(out.payload, new Uint8Array([1, 2, 3]));
});

function errorCode(res: ReturnType<typeof routeFrame>): string {
  assert.equal(res.kind, "error");
  const f = fromBinary(relayv1.FrameSchema, res.data);
  assert.equal(f.peer, "");
  return fromBinary(relayv1.RelayErrorSchema, f.payload).code;
}

test("routeFrame reports offline, self-addressed and malformed frames", () => {
  assert.equal(errorCode(routeFrame(VECTOR_NODE, frame(OTHER_NODE), () => false)), "peer_offline");
  assert.equal(errorCode(routeFrame(VECTOR_NODE, frame(VECTOR_NODE), () => true)), "bad_peer");
  assert.equal(errorCode(routeFrame(VECTOR_NODE, frame("nope"), () => true)), "bad_peer");
  assert.equal(errorCode(routeFrame(VECTOR_NODE, new Uint8Array([0xff, 0xff]), () => true)), "bad_frame");
});

test("admission asks the control plane, and fails open", async () => {
  const net = "test-network-0001";
  assert.deepEqual(await admission(undefined, net, VECTOR_NODE), { ok: true, role: "member" });
  const asked: string[] = [];
  const cloud = {
    async admit(n: string, id: string): Promise<Admission> {
      asked.push(`${n} ${id}`);
      return id === VECTOR_NODE
        ? { ok: false, status: 402, code: "relay_limit", message: "full" }
        : { ok: true, role: "guest" };
    },
  };
  assert.deepEqual(await admission(cloud, net, VECTOR_NODE), { ok: false, status: 402, code: "relay_limit", message: "full" });
  assert.deepEqual(await admission(cloud, net, OTHER_NODE), { ok: true, role: "guest" });
  assert.deepEqual(asked, [`${net} ${VECTOR_NODE}`, `${net} ${OTHER_NODE}`]);
  const logged: string[] = [];
  const down = { admit: async (): Promise<Admission> => { throw new Error("D1 is down"); } };
  assert.deepEqual(await admission(down, net, VECTOR_NODE, (m) => logged.push(m)), { ok: true, role: "member" });
  assert.equal(logged.length, 1);
});
