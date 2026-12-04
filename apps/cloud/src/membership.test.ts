import assert from "node:assert/strict";
import { test } from "node:test";

import { base32Decode, base32Encode, decodeEntry, nodeIdFromKey, parseNodeId, signedBytes, verifyEntry } from "./entry.ts";
import { derive, extract, relayIdToDeviceKey } from "./membership.ts";
import { fixture, key } from "./testutil.ts";

test("the runtime's entries verify here, and only the forged one fails", async () => {
  const invalid: number[] = [];
  for (const [i, w] of fixture.entries.entries()) {
    const e = decodeEntry(w);
    assert.ok(e, `entry ${i} decodes`);
    if (!(await verifyEntry(e))) invalid.push(i);
  }
  assert.deepEqual(invalid, fixture.expect.invalid);
});

test("the entries prove the same membership the runtime derives", async () => {
  const ex = await extract(fixture.networkId, fixture.entries);
  assert.equal(ex.rejected, fixture.expect.invalid.length);
  assert.equal(ex.accepted, fixture.entries.length - ex.rejected);
  // B's claim to have founded it doesn't hash to the ID; the other network is another ID.
  assert.deepEqual(ex.founders, [fixture.expect.founder]);
  const m = derive(fixture.expect.founder, ex.facts);
  assert.deepEqual([...m.members].sort(), fixture.expect.members);
  assert.deepEqual([...m.surfaces].sort(), fixture.expect.surfaces);
});

test("facts count in any order", async () => {
  const ex = await extract(fixture.networkId, fixture.entries);
  const m = derive(fixture.expect.founder, [...ex.facts].reverse());
  assert.deepEqual([...m.members].sort(), fixture.expect.members);
  // Without the founder's admission of B, neither B nor whoever B admitted is a member.
  const [a, b] = await Promise.all([key(1), key(2)]);
  const cut = derive(a.id, ex.facts.filter((f) => !(f.kind === "member" && f.subject === b.id)));
  assert.deepEqual([...cut.members], [a.id]);
});

test("a changed byte breaks the signature", async () => {
  const e = decodeEntry(fixture.entries[1]!)!;
  assert.ok(await verifyEntry(e));
  e.payload = e.payload.slice();
  e.payload[0] = e.payload[0]! ^ 1;
  assert.equal(await verifyEntry(e), false);
  assert.ok(signedBytes(e).length > 100);
});

test("malformed entries don't decode", () => {
  const good = fixture.entries[1]!;
  for (const bad of [
    { ...good, author: "tt1nope" },
    { ...good, seq: 0 },
    { ...good, hlc: "-1" },
    { ...good, hlc: "18446744073709551616" },
    { ...good, prev: "abc" },
    { ...good, kind: "" },
    { ...good, payload: "!!" },
    { ...good, signature: "AAAA" },
  ]) {
    assert.equal(decodeEntry(bad), null, JSON.stringify(bad));
  }
});

test("node IDs and device keys", async () => {
  const k = await key(9);
  assert.equal(nodeIdFromKey(parseNodeId(k.id)!), k.id);
  assert.equal(relayIdToDeviceKey(k.id), k.hex);
  assert.equal(relayIdToDeviceKey("tt1x"), null);
  const bytes = new Uint8Array([0, 1, 2, 250, 255]);
  assert.deepEqual(base32Decode(base32Encode(bytes)), bytes);
  assert.equal(base32Decode("A"), null);
});
