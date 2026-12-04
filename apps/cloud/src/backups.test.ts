import assert from "node:assert/strict";
import { beforeEach, test } from "node:test";

import { Cloud, requestMessage } from "./api.ts";
import { encodeUpload, objectKey, parseUpload } from "./backups.ts";
import { sha256, toHex } from "./entry.ts";
import { MemoryBlobs, MemoryStore } from "./store.ts";
import { fixture, key, signed, type TestKey } from "./testutil.ts";

const NET = fixture.networkId;
const VAULT = "0123456789abcdef0123456789abcdef";
const OTHER_VAULT = "fedcba9876543210fedcba9876543210";
const TOKEN = "restore-token-for-tests";
const MB = 1_000_000;

let store: MemoryStore;
let blobs: MemoryBlobs;
let now: number;
let cloud: Cloud;
let a: TestKey, b: TestKey, outsider: TestKey;
let authHash: string;

const hashOf = async (s: string) => toHex(await sha256(new TextEncoder().encode(s)));

beforeEach(async () => {
  store = new MemoryStore();
  blobs = new MemoryBlobs();
  now = 1_800_000_000;
  cloud = new Cloud(store, {
    freeRelayNodes: 2,
    seatIdleDays: 30,
    now: () => now,
    backups: { blobs, keep: 3, quotaBytes: 1 * MB, maxBytes: 600_000, minIntervalSeconds: 600 },
  });
  [a, b, outsider] = (await Promise.all([1, 2, 7].map(key))) as [TestKey, TestKey, TestKey];
  authHash = await hashOf(TOKEN);
  const r = await call(a, "POST", `/v1/cloud/networks/${NET}/membership`, { entries: fixture.entries });
  assert.equal(r.status, 200);
});

async function call(k: TestKey, method: string, path: string, body?: unknown) {
  const res = await cloud.handle(await signed(k, method, path, { ts: now, body }));
  return { status: res.status, body: (await res.json()) as Record<string, any> };
}

/** An upload, signed: the body is binary, so it's built by hand. */
async function upload(k: TestKey, size: number, opts: { vaultId?: string; entries?: number; digest?: string } = {}) {
  const sealed = new Uint8Array(size).fill(7);
  const body = encodeUpload({ vaultId: opts.vaultId ?? VAULT, entries: opts.entries ?? 10, digest: opts.digest ?? "ab".repeat(16) }, sealed);
  const path = `/v1/cloud/networks/${NET}/backups`;
  const sig = await k.sign(new TextEncoder().encode(await requestMessage("POST", path, String(now), body)));
  const res = await cloud.handle(
    new Request(`https://relay.example${path}`, {
      method: "POST",
      body,
      headers: {
        "X-Teletype-Node": k.id,
        "X-Teletype-Timestamp": String(now),
        "X-Teletype-Signature": btoa(String.fromCharCode(...sig)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, ""),
      },
    }),
  );
  return { status: res.status, body: (await res.json()) as Record<string, any> };
}

const base = `/v1/cloud/networks/${NET}/backups`;
const setVault = (k: TestKey, vaultId = VAULT, hash = authHash, replace?: boolean) =>
  call(k, "PUT", `${base}/vault`, { vaultId, authHash: hash, ...(replace === undefined ? {} : { replace }) });

async function restore(path: string, token = TOKEN) {
  return cloud.handle(new Request(`https://relay.example/v1/cloud/vaults/${path}`, { headers: { Authorization: `Bearer ${token}` } }));
}

test("an upload from the runtime parses (cloud.TestBackupClient's vector)", () => {
  // The same bytes the Go client sends for this metadata and a 3-byte snapshot.
  const meta = '{"vaultId":"0123456789abcdef0123456789abcdef","entries":5,"digest":"cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"}';
  const body = new Uint8Array([0, 0, 0, meta.length, ...new TextEncoder().encode(meta), 1, 2, 3]);
  const { meta: got, sealed } = parseUpload(body);
  assert.deepEqual(got, { vaultId: "0123456789abcdef0123456789abcdef", entries: 5, digest: "cd".repeat(16) });
  assert.deepEqual([...sealed], [1, 2, 3]);
  assert.deepEqual(encodeUpload(got, sealed), body);
});

test("upload framing round-trips and rejects junk", () => {
  const body = encodeUpload({ vaultId: VAULT, entries: 5, digest: "cd".repeat(16) }, new Uint8Array([1, 2, 3]));
  const { meta, sealed } = parseUpload(body);
  assert.deepEqual(meta, { vaultId: VAULT, entries: 5, digest: "cd".repeat(16) });
  assert.deepEqual([...sealed], [1, 2, 3]);
  assert.throws(() => parseUpload(new Uint8Array([0, 0, 0, 9, 1])));
  assert.throws(() => parseUpload(encodeUpload({ vaultId: "nope", entries: 1, digest: "cd".repeat(16) }, new Uint8Array([1]))));
  assert.throws(() => parseUpload(encodeUpload({ vaultId: VAULT, entries: 1, digest: "cd".repeat(16) }, new Uint8Array())));
});

test("members turn backups on and upload; outsiders can't", async () => {
  let r = await call(a, "GET", base);
  assert.equal(r.status, 200);
  assert.equal(r.body.vaultId, null);
  assert.equal((await setVault(outsider)).status, 403);
  assert.equal((await upload(a, 100)).body.code, "no_vault");

  r = await setVault(a);
  assert.deepEqual(r.body, { replaced: false });
  assert.equal((await setVault(b)).status, 200, "the same vault again is fine");

  r = await upload(b, 1000, { entries: 42 });
  assert.equal(r.status, 200, JSON.stringify(r.body));
  assert.equal(r.body.size, 1000);
  assert.equal(blobs.objects.size, 1);
  assert.ok(blobs.objects.has(objectKey(VAULT, r.body.name)));
  r = await call(a, "GET", base);
  assert.equal(r.body.vaultId, VAULT);
  assert.equal(r.body.usedBytes, 1000);
  assert.equal(r.body.backups[0].node, b.id);
  assert.equal(r.body.backups[0].entries, 42);
  assert.equal(r.body.backups[0].digest, "ab".repeat(16));
  assert.equal((await upload(outsider, 10)).status, 403);
});

test("uploads are limited in size and frequency, and must use the network's vault", async () => {
  await setVault(a);
  assert.equal((await upload(a, 600_001)).status, 413);
  assert.equal((await upload(a, 100)).status, 200);
  const r = await upload(a, 100);
  assert.equal(r.status, 429);
  assert.equal(r.body.code, "too_soon");
  now += 600;
  assert.equal((await upload(a, 100, { vaultId: OTHER_VAULT })).body.code, "vault_mismatch");
  assert.equal((await upload(a, 100)).status, 200);
});

test("old backups are pruned to the count and the quota, keeping the newest", async () => {
  await setVault(a);
  for (let i = 0; i < 5; i++) {
    assert.equal((await upload(a, 100_000)).status, 200);
    now += 3600;
  }
  let s = (await call(a, "GET", base)).body;
  assert.equal(s.backups.length, 3, "keep 3");
  assert.equal(blobs.objects.size, 3);
  assert.ok(s.backups[0].createdAt > s.backups[1].createdAt);

  // Two bigger ones go over the 1 MB quota: only what fits stays (the newest always).
  assert.equal((await upload(a, 550_000)).status, 200);
  now += 3600;
  assert.equal((await upload(a, 550_000)).status, 200);
  s = (await call(a, "GET", base)).body;
  assert.equal(s.backups.length, 1);
  assert.equal(s.usedBytes, 550_000);
  assert.equal(blobs.objects.size, 1);
});

test("a new recovery code replaces the vault only when asked, deleting its backups", async () => {
  await setVault(a);
  await upload(a, 100);
  let r = await setVault(b, OTHER_VAULT, await hashOf("other"));
  assert.equal(r.status, 409);
  assert.equal(r.body.code, "vault_exists");
  r = await setVault(b, OTHER_VAULT, await hashOf("other"), true);
  assert.deepEqual(r.body, { replaced: true });
  assert.equal(blobs.objects.size, 0);
  const s = (await call(a, "GET", base)).body;
  assert.equal(s.vaultId, OTHER_VAULT);
  assert.equal(s.backups.length, 0);
  // The old code opens nothing now.
  assert.equal((await restore(`${VAULT}/backups`)).status, 404);
});

test("turning backups off deletes them", async () => {
  await setVault(a);
  await upload(a, 100);
  assert.equal((await call(b, "DELETE", base)).status, 200);
  assert.equal(blobs.objects.size, 0);
  assert.equal((await call(a, "GET", base)).body.vaultId, null);
  assert.equal((await upload(a, 100)).body.code, "no_vault");
});

test("a restore needs only the vault ID and its token", async () => {
  await setVault(a);
  const up = (await upload(a, 1234)).body;
  let res = await restore(`${VAULT}/backups`);
  assert.equal(res.status, 200);
  const list = (await res.json()) as { backups: { name: string; size: number; entries: number }[] };
  assert.equal(list.backups.length, 1);
  assert.equal(list.backups[0]!.name, up.name);
  assert.equal(list.backups[0]!.size, 1234);
  assert.ok(!("node" in list.backups[0]!), "a restore doesn't learn which node uploaded");

  res = await restore(`${VAULT}/backups/${up.name}`);
  assert.equal(res.status, 200);
  const bytes = new Uint8Array(await res.arrayBuffer());
  assert.equal(bytes.length, 1234);
  assert.ok(bytes.every((x) => x === 7));

  for (const [path, token] of [
    [`${VAULT}/backups`, "wrong"],
    [`${VAULT}/backups/${up.name}`, "wrong"],
    [`${OTHER_VAULT}/backups`, TOKEN],
    [`${VAULT}/backups/000000000000-00000000`, TOKEN],
    [`${VAULT}/backups/../../x`, TOKEN],
  ] as const) {
    assert.equal((await restore(path, token)).status, 404, path);
  }
  res = await cloud.handle(new Request(`https://relay.example/v1/cloud/vaults/${VAULT}/backups`));
  assert.equal(res.status, 404, "no token");
});

test("a vault belongs to one network", async () => {
  await setVault(a);
  // Another network can't claim the same vault ID (the cloud can't tell codes apart).
  store.networks.set("1111111111111111", { id: "1111111111111111", founder: a.id, createdAt: now });
  store.factsBy.set("1111111111111111", []);
  const r = await cloud.handle(await signed(a, "PUT", `/v1/cloud/networks/1111111111111111/backups/vault`, { ts: now, body: { vaultId: VAULT, authHash } }));
  assert.equal(r.status, 409);
});

test("without a bucket, the backup routes say so", async () => {
  cloud = new Cloud(store, { freeRelayNodes: 2, seatIdleDays: 30, now: () => now });
  const r = await call(a, "GET", base);
  assert.equal(r.status, 501);
  assert.equal(r.body.code, "no_backups_here");
  assert.equal((await restore(`${VAULT}/backups`)).status, 501);
});
