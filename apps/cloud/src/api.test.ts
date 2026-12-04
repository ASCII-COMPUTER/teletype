import assert from "node:assert/strict";
import { beforeEach, test } from "node:test";

import { Cloud } from "./api.ts";
import { MemoryStore } from "./store.ts";
import { fixture, key, signed, type TestKey } from "./testutil.ts";

const NET = fixture.networkId;
const DAY = 86400;

let store: MemoryStore;
let now: number;
let cloud: Cloud;
let a: TestKey, b: TestKey, c: TestKey, outsider: TestKey, phone: TestKey, oldPhone: TestKey, stranger: TestKey;

beforeEach(async () => {
  store = new MemoryStore();
  now = Math.floor(Date.now() / 1000);
  cloud = new Cloud(store, { freeRelayNodes: 2, seatIdleDays: 30, now: () => now });
  // The fixture's keys: a founded the network and admitted b, b admitted c; a paired
  // phone and oldPhone, c unpaired oldPhone; outsider paired stranger.
  [a, b, c, outsider, phone, oldPhone, stranger] = (await Promise.all([1, 2, 3, 7, 9, 10, 11].map(key))) as [TestKey, TestKey, TestKey, TestKey, TestKey, TestKey, TestKey];
});

async function call(k: TestKey, method: string, path: string, opts: { body?: unknown; ts?: number; base?: string } = {}) {
  const res = await cloud.handle(await signed(k, method, path, { ts: now, ...opts }));
  return { status: res.status, body: (await res.json()) as Record<string, any> };
}

const membership = `/v1/cloud/networks/${NET}/membership`;
const register = (k: TestKey, entries = fixture.entries) => call(k, "POST", membership, { body: { entries } });

test("a member registers the network; outsiders can't", async () => {
  let r = await register(outsider);
  assert.equal(r.status, 403);
  assert.equal(r.body.code, "not_a_member");
  assert.equal(store.networks.size, 0, "nothing kept from a non-member");

  r = await register(c);
  assert.equal(r.status, 200, JSON.stringify(r.body));
  assert.deepEqual(r.body, { networkId: NET, members: 3, surfaces: 1, accepted: fixture.entries.length - 1, rejected: 1 });
  assert.equal(store.networks.get(NET)?.founder, fixture.expect.founder);
  // Only members' facts are kept, and never names or addresses.
  const facts = store.factsBy.get(NET)!;
  assert.ok(facts.every((f) => [a.id, b.id, c.id].includes(f.author)));
  assert.ok(!JSON.stringify([...store.networks.values(), ...facts]).includes("Pixel"));

  // Again: nothing new.
  r = await register(b);
  assert.equal(r.status, 200);
  assert.equal(store.factsBy.get(NET)!.length, facts.length);
});

test("an unknown network needs its network.created entry", async () => {
  const r = await register(b, fixture.entries.slice(1));
  assert.equal(r.status, 400);
  assert.equal(r.body.code, "unknown_network");
});

test("a later registration may add members by an existing one", async () => {
  // First without b's admission of c: c isn't a member yet.
  const withoutC = fixture.entries.filter((e) => e.author !== b.id);
  assert.equal((await register(a, withoutC)).status, 200);
  assert.equal((await register(c, withoutC)).status, 403);
  // c sends the admission itself.
  assert.equal((await register(c)).status, 200);
});

test("requests must be signed, fresh and well formed", async () => {
  let r = await call(a, "POST", membership, { body: { entries: [] }, ts: now - 600 });
  assert.equal(r.status, 401);
  const req = await signed(a, "GET", `/v1/cloud/networks/${NET}`, { ts: now });
  req.headers.set("X-Teletype-Node", b.id); // someone else's name on a's signature
  assert.equal((await cloud.handle(req)).status, 401);
  r = await call(a, "POST", membership, { body: { nope: 1 } });
  assert.equal(r.status, 400);
  r = await call(a, "GET", "/v1/cloud/networks/BAD!");
  assert.equal(r.status, 400);
  r = await call(a, "GET", "/v1/cloud/elsewhere");
  assert.equal(r.status, 404);
  assert.equal(r.body.code, "not_found");
});

test("the relay URL's own path doesn't matter", async () => {
  const r = await call(c, "POST", membership, { body: { entries: fixture.entries }, base: "https://relay.example/teletype" });
  assert.equal(r.status, 200);
});

test("relay seats: members up to the plan, devices free, guests otherwise", async () => {
  // Before the network registers, anyone is a guest.
  assert.deepEqual(await cloud.admit(NET, a.id), { ok: true, role: "guest" });
  await register(a);

  assert.deepEqual(await cloud.admit(NET, a.id), { ok: true, role: "member" });
  assert.deepEqual(await cloud.admit(NET, a.id), { ok: true, role: "member" }, "a reconnect keeps the seat");
  assert.deepEqual(await cloud.admit(NET, b.id), { ok: true, role: "member" });
  const denied = await cloud.admit(NET, c.id);
  assert.equal(denied.ok, false);
  assert.ok(!denied.ok && denied.status === 402 && denied.code === "relay_limit" && denied.message.includes("2 relay nodes"));

  assert.deepEqual(await cloud.admit(NET, phone.id), { ok: true, role: "surface" });
  const revoked = await cloud.admit(NET, oldPhone.id);
  assert.ok(!revoked.ok && revoked.code === "revoked");
  // Paired by an outsider, so not paired at all; a stranger to the network is a guest.
  assert.deepEqual(await cloud.admit(NET, stranger.id), { ok: true, role: "guest" });
  assert.deepEqual(await cloud.admit(NET, outsider.id), { ok: true, role: "guest" });

  let r = await call(c, "GET", `/v1/cloud/networks/${NET}`);
  assert.equal(r.status, 200);
  assert.deepEqual(r.body.relayNodes, { free: 2, paid: 0, allowed: 2, used: 2 });
  assert.deepEqual(r.body.seats.map((s: { node: string }) => s.node), [a.id, b.id]);
  assert.equal(r.body.plan, "free");

  // c frees b's seat and takes it.
  r = await call(c, "DELETE", `/v1/cloud/networks/${NET}/seats/${b.id}`);
  assert.equal(r.status, 200);
  assert.deepEqual(await cloud.admit(NET, c.id), { ok: true, role: "member" });
  r = await call(outsider, "DELETE", `/v1/cloud/networks/${NET}/seats/${c.id}`);
  assert.equal(r.status, 403);
  assert.equal((await call(outsider, "GET", `/v1/cloud/networks/${NET}`)).status, 403);
});

test("paid seats add to the free ones while the subscription is good", async () => {
  await register(a);
  await cloud.admit(NET, a.id);
  await cloud.admit(NET, b.id);
  await store.putEntitlement(NET, { plan: "relay", status: "active", relayNodes: 1, source: "manual", updatedAt: now });
  assert.deepEqual(await cloud.admit(NET, c.id), { ok: true, role: "member" });
  const r = await call(a, "GET", `/v1/cloud/networks/${NET}`);
  assert.deepEqual(r.body.relayNodes, { free: 2, paid: 1, allowed: 3, used: 3 });
  assert.equal(r.body.plan, "relay");

  await store.putEntitlement(NET, { plan: "relay", status: "canceled", relayNodes: 1, updatedAt: now });
  await store.deleteSeats(NET, [c.id]);
  assert.equal((await cloud.admit(NET, c.id)).ok, false);
});

test("an idle seat lapses and frees its place", async () => {
  await register(a);
  await cloud.admit(NET, a.id);
  await cloud.admit(NET, b.id);
  now += 31 * DAY;
  // a still registers daily, which keeps its seat.
  await register(a);
  assert.deepEqual(await cloud.admit(NET, c.id), { ok: true, role: "member" });
  const r = await call(a, "GET", `/v1/cloud/networks/${NET}`);
  assert.deepEqual(
    r.body.seats.map((s: { node: string; active: boolean }) => [s.node, s.active]),
    [[a.id, true], [c.id, true]],
    "b's lapsed seat was dropped",
  );
});

test("a request signed by the runtime verifies (cloud.TestRequestVector)", async () => {
  // Signed by the node with seed 32×0x01 at ts 1800000000.
  cloud = new Cloud(store, { freeRelayNodes: 2, seatIdleDays: 30, now: () => 1800000000 });
  const req = new Request(`https://relay.example/v1/cloud/networks/${NET}/membership`, {
    method: "POST",
    body: '{"entries":[]}',
    headers: {
      "X-Teletype-Node": "tt1rkeohxlubhyzl7ks3mwtzos5olfgocn7dwkbeg7toseadnapn5oa",
      "X-Teletype-Timestamp": "1800000000",
      "X-Teletype-Signature": "A1MmZTNskdfZtQJLJr6m4U0MrZMfAJBmBuJaYWPfGKKUvRzWCrBH63vEuHsOGsrIIwBkn1R4XZCozct2l-j6BA",
    },
  });
  const res = await cloud.handle(req);
  // Authenticated; then refused for want of the network.created entry.
  assert.equal(res.status, 400);
  assert.equal(((await res.json()) as { code: string }).code, "unknown_network");
});
