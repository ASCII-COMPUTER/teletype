import assert from "node:assert/strict";
import { beforeEach, test } from "node:test";

import { Cloud } from "./api.ts";
import { applySubscription, Polar, type PolarSubscription, signWebhook, verifyWebhook } from "./polar.ts";
import { MemoryStore } from "./store.ts";
import { fixture, key, signed, type TestKey } from "./testutil.ts";

const NET = fixture.networkId;
const PRODUCT = "prod_relay";
// A Standard Webhooks secret: "whsec_" and base64 key bytes.
const SECRET = "whsec_" + btoa("0123456789abcdef0123456789abcdef");

interface Sent {
  method: string;
  url: string;
  auth: string | null;
  body: any;
}

let store: MemoryStore;
let now: number;
let cloud: Cloud;
let sent: Sent[];
let reply: (s: Sent) => Response;
let a: TestKey, outsider: TestKey;

beforeEach(async () => {
  store = new MemoryStore();
  now = Math.floor(Date.now() / 1000);
  sent = [];
  reply = (s) => {
    if (s.url.endsWith("/checkouts/")) return Response.json({ id: "co_1", url: "https://polar.example/checkout/co_1" }, { status: 201 });
    if (s.url.endsWith("/customer-sessions/")) return Response.json({ customer_portal_url: "https://polar.example/portal/x" }, { status: 201 });
    if (s.url.includes("/subscriptions/")) return Response.json({ id: "sub_1" });
    return new Response("not found", { status: 404 });
  };
  const fakeFetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const s: Sent = {
      method: init?.method ?? "GET",
      url: String(input),
      auth: new Headers(init?.headers).get("Authorization"),
      body: init?.body ? JSON.parse(String(init.body)) : undefined,
    };
    sent.push(s);
    return reply(s);
  }) as typeof fetch;
  const polar = new Polar({
    api: "https://sandbox-api.polar.example/v1/",
    token: "polar_oat_test",
    productId: PRODUCT,
    webhookSecret: SECRET,
    successUrl: "https://teletype.example/thanks",
    fetch: fakeFetch,
  });
  cloud = new Cloud(store, { freeRelayNodes: 2, seatIdleDays: 30, now: () => now, polar });
  [a, outsider] = (await Promise.all([1, 7].map(key))) as [TestKey, TestKey];
});

async function call(k: TestKey, method: string, path: string, body?: unknown) {
  const res = await cloud.handle(await signed(k, method, path, { ts: now, body }));
  return { status: res.status, body: (await res.json()) as Record<string, any> };
}

const base = `/v1/cloud/networks/${NET}`;
const registered = async () => assert.equal((await call(a, "POST", `${base}/membership`, { entries: fixture.entries })).status, 200);

function sub(over: Partial<PolarSubscription> = {}): PolarSubscription {
  return {
    id: "sub_1",
    status: "active",
    seats: 3,
    product_id: PRODUCT,
    metadata: { network_id: NET },
    customer: { external_id: `net_${NET}` },
    modified_at: new Date(now * 1000).toISOString(),
    ...over,
  };
}

async function deliver(type: string, data: unknown, opts: { secret?: string; ts?: number; sig?: string } = {}) {
  const body = JSON.stringify({ type, timestamp: new Date(now * 1000).toISOString(), data });
  const ts = opts.ts ?? now;
  const sig = opts.sig ?? (await signWebhook(opts.secret ?? SECRET, "msg_1", ts, body));
  const res = await cloud.handle(
    new Request("https://relay.example/v1/cloud/polar/webhook", {
      method: "POST",
      body,
      headers: { "webhook-id": "msg_1", "webhook-timestamp": String(ts), "webhook-signature": sig, "Content-Type": "application/json" },
    }),
  );
  return { status: res.status, body: (await res.json()) as Record<string, any> };
}

test("upgrade without a subscription starts a checkout for the network", async () => {
  await registered();
  let r = await call(a, "POST", `${base}/billing/upgrade`, { seats: 3 });
  assert.equal(r.status, 200, JSON.stringify(r.body));
  assert.deepEqual(r.body, { url: "https://polar.example/checkout/co_1" });
  assert.equal(sent.length, 1);
  assert.equal(sent[0]!.method, "POST");
  assert.equal(sent[0]!.url, "https://sandbox-api.polar.example/v1/checkouts/");
  assert.equal(sent[0]!.auth, "Bearer polar_oat_test");
  assert.deepEqual(sent[0]!.body, {
    products: [PRODUCT],
    seats: 3,
    external_customer_id: `net_${NET}`,
    metadata: { network_id: NET },
    success_url: "https://teletype.example/thanks",
  });

  for (const seats of [0, 1.5, "3", 100000, undefined]) {
    r = await call(a, "POST", `${base}/billing/upgrade`, { seats });
    assert.equal(r.status, 400, `seats ${seats}`);
  }
  r = await call(outsider, "POST", `${base}/billing/upgrade`, { seats: 1 });
  assert.equal(r.status, 403);
  assert.equal(sent.length, 1, "nothing more sent to Polar");
});

test("a paid webhook grants seats; upgrade then changes the subscription", async () => {
  await registered();
  let plan = await call(a, "GET", base);
  assert.deepEqual(plan.body.billing, { available: true, subscribed: false });
  assert.equal(plan.body.relayNodes.allowed, 2);

  let w = await deliver("subscription.active", sub());
  assert.equal(w.status, 200, JSON.stringify(w.body));
  assert.equal(w.body.result, "applied");
  plan = await call(a, "GET", base);
  assert.equal(plan.body.plan, "relay");
  assert.equal(plan.body.relayNodes.paid, 3);
  assert.equal(plan.body.relayNodes.allowed, 5);
  assert.deepEqual(plan.body.billing, { available: true, subscribed: true });

  const r = await call(a, "POST", `${base}/billing/upgrade`, { seats: 5 });
  assert.deepEqual(r.body, { changed: true });
  assert.equal(sent.at(-1)!.method, "PATCH");
  assert.equal(sent.at(-1)!.url, "https://sandbox-api.polar.example/v1/subscriptions/sub_1");
  assert.deepEqual(sent.at(-1)!.body, { seats: 5 });

  // Polar confirms; then the customer cancels at the period's end (still active), and
  // finally the subscription is revoked.
  now += 10;
  w = await deliver("subscription.updated", sub({ seats: 5, modified_at: new Date(now * 1000).toISOString() }));
  assert.equal((await call(a, "GET", base)).body.relayNodes.paid, 5);
  now += 10;
  w = await deliver("subscription.revoked", sub({ status: "canceled", seats: 5, modified_at: new Date(now * 1000).toISOString() }));
  assert.equal(w.body.result, "applied");
  plan = await call(a, "GET", base);
  assert.equal(plan.body.plan, "free");
  assert.equal(plan.body.relayNodes.paid, 0);
  assert.equal(plan.body.relayNodes.allowed, 2);
});

test("the portal needs a subscription", async () => {
  await registered();
  let r = await call(a, "POST", `${base}/billing/portal`, {});
  assert.equal(r.status, 404);
  assert.equal(r.body.code, "no_subscription");
  await deliver("subscription.created", sub({ status: "incomplete" }));
  r = await call(a, "POST", `${base}/billing/portal`, { returnUrl: "https://teletype.example/back" });
  assert.equal(r.status, 200, JSON.stringify(r.body));
  assert.deepEqual(r.body, { url: "https://polar.example/portal/x" });
  assert.deepEqual(sent.at(-1)!.body, { external_customer_id: `net_${NET}`, return_url: "https://teletype.example/back" });
  // A return URL that isn't a web address isn't passed on.
  await call(a, "POST", `${base}/billing/portal`, { returnUrl: "javascript:alert(1)" });
  assert.deepEqual(sent.at(-1)!.body, { external_customer_id: `net_${NET}` });
});

test("Polar errors become billing errors", async () => {
  await registered();
  reply = () => Response.json({ detail: "boom" }, { status: 500 });
  let r = await call(a, "POST", `${base}/billing/upgrade`, { seats: 1 });
  assert.equal(r.status, 502);
  assert.equal(r.body.code, "billing_failed");
  reply = () => Response.json({ detail: [{ msg: "bad seats" }] }, { status: 422 });
  r = await call(a, "POST", `${base}/billing/upgrade`, { seats: 1 });
  assert.equal(r.status, 400);
});

test("webhooks must be signed with the endpoint's secret, recently", async () => {
  await registered();
  let w = await deliver("subscription.active", sub(), { secret: "whsec_" + btoa("someone else's secret!") });
  assert.equal(w.status, 403);
  w = await deliver("subscription.active", sub(), { ts: now - 3600 });
  assert.equal(w.status, 403);
  w = await deliver("subscription.active", sub(), { sig: "v1,AAAA" });
  assert.equal(w.status, 403);
  assert.equal(await store.entitlement(NET), null);
  // Several signatures (as during a secret rotation): any one may match.
  const body = JSON.stringify({ type: "subscription.active", data: sub() });
  const good = await signWebhook(SECRET, "msg_1", now, body);
  const headers = new Headers({ "webhook-id": "msg_1", "webhook-timestamp": String(now), "webhook-signature": `v1,AAAA v2,x ${good}` });
  assert.deepEqual(await verifyWebhook(SECRET, headers, body, now), { ok: true, id: "msg_1" });
});

test("webhooks signed with Polar's original scheme verify too", async () => {
  // The original scheme keys the HMAC with the secret's UTF-8 bytes, prefix included.
  const legacy = "polar_whs_legacysecret";
  const body = JSON.stringify({ type: "subscription.active", data: sub() });
  const k = await crypto.subtle.importKey("raw", new TextEncoder().encode(legacy), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const mac = new Uint8Array(await crypto.subtle.sign("HMAC", k, new TextEncoder().encode(`msg_9.${now}.${body}`)));
  const sig = `v1,${btoa(String.fromCharCode(...mac))}`;
  const headers = new Headers({ "webhook-id": "msg_9", "webhook-timestamp": String(now), "webhook-signature": sig });
  assert.deepEqual(await verifyWebhook(legacy, headers, body, now), { ok: true, id: "msg_9" });
  assert.equal((await verifyWebhook(legacy, headers, body + " ", now)).ok, false);
});

test("subscription events apply in order, whatever order they arrive in", async () => {
  await registered();
  const at = (s: number) => new Date(s * 1000).toISOString();
  assert.equal(await applySubscription(store, sub({ seats: 4, modified_at: at(now + 20) }), "relay", PRODUCT, now), "applied");
  // An older event about the same subscription arrives late.
  assert.equal(await applySubscription(store, sub({ seats: 1, modified_at: at(now + 10) }), "relay", PRODUCT, now), "stale");
  assert.equal((await store.entitlement(NET))!.relayNodes, 4);
  // An ended, older subscription can't undo the good one.
  assert.equal(
    await applySubscription(store, sub({ id: "sub_0", status: "canceled", modified_at: at(now + 30) }), "relay", PRODUCT, now),
    "stale",
  );
  assert.equal((await store.entitlement(NET))!.status, "active");
  // A new, good subscription takes over.
  assert.equal(await applySubscription(store, sub({ id: "sub_2", seats: 2, modified_at: at(now + 40) }), "relay", PRODUCT, now), "applied");
  assert.equal((await store.entitlement(NET))!.ref, "sub_2");
  // Other products, unknown networks and subscriptions without a network are ignored.
  assert.equal(await applySubscription(store, sub({ product_id: "prod_other" }), "relay", PRODUCT, now), "ignored");
  assert.equal(
    await applySubscription(store, sub({ metadata: { network_id: "ffffffffffffffffffffffffffffffff" }, customer: null }), "relay", PRODUCT, now),
    "ignored",
  );
  assert.equal(await applySubscription(store, sub({ metadata: {}, customer: null }), "relay", PRODUCT, now), "ignored");
  // The customer's external ID finds the network when metadata doesn't.
  assert.equal(
    await applySubscription(store, sub({ id: "sub_2", seats: 6, metadata: {}, modified_at: at(now + 50) }), "relay", PRODUCT, now),
    "applied",
  );
  assert.equal((await store.entitlement(NET))!.relayNodes, 6);
});

test("other events are acknowledged and ignored", async () => {
  await registered();
  const w = await deliver("order.paid", { id: "ord_1" });
  assert.equal(w.status, 200);
  assert.equal(w.body.result, "ignored");
});

test("without Polar, billing routes say so and plans show it", async () => {
  cloud = new Cloud(store, { freeRelayNodes: 2, seatIdleDays: 30, now: () => now });
  await registered();
  const r = await call(a, "POST", `${base}/billing/upgrade`, { seats: 1 });
  assert.equal(r.status, 501);
  assert.equal(r.body.code, "no_billing");
  assert.deepEqual((await call(a, "GET", base)).body.billing, { available: false, subscribed: false });
  assert.equal((await deliver("subscription.active", sub())).status, 501);
});
