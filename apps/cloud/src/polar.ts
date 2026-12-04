// Billing through Polar (merchant of record). A network is a Polar customer (external ID
// "net_<network id>"); its subscription's seat count is the network's paid relay seats.
// Webhooks keep the entitlements table in step; the rest of the product only reads it.
//
// API: https://polar.sh/docs/api-reference (version 2026-10). Raw fetch, no SDK.

import type { Entitlement, Store } from "./store.ts";

export interface PolarConfig {
  /** e.g. https://api.polar.sh/v1, or https://sandbox-api.polar.sh/v1. */
  api: string;
  /** An organization access token with checkouts:write, customer_sessions:write, subscriptions:write. */
  token: string;
  /** The relay seats product: a seat-based recurring price. */
  productId: string;
  /** The endpoint's secret ("whsec_…"). */
  webhookSecret: string;
  /** Where checkout returns to. */
  successUrl?: string;
  /** The plan name entitlements record. */
  planName?: string;
  fetch?: typeof fetch;
}

export const MAX_SEATS = 1000;
export const WEBHOOK_TOLERANCE_SECONDS = 5 * 60;
/** Subscription statuses that keep paid seats. */
export const PAYING_STATUSES = ["active", "trialing", "past_due"];

export function externalCustomerId(networkId: string): string {
  return `net_${networkId}`;
}

export class PolarError extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

export class Polar {
  private readonly cfg: PolarConfig;

  constructor(cfg: PolarConfig) {
    this.cfg = cfg;
  }

  private async call<T>(method: string, path: string, body?: unknown): Promise<T> {
    const f = this.cfg.fetch ?? fetch;
    const res = await f(this.cfg.api.replace(/\/+$/, "") + path, {
      method,
      headers: {
        Authorization: `Bearer ${this.cfg.token}`,
        "Content-Type": "application/json",
        Accept: "application/json",
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await res.text();
    if (!res.ok) {
      let detail = text.slice(0, 300);
      try {
        const j = JSON.parse(text) as { detail?: unknown; error?: unknown };
        detail = typeof j.detail === "string" ? j.detail : JSON.stringify(j.detail ?? j.error ?? j);
      } catch {
        // not JSON
      }
      throw new PolarError(res.status, `Polar ${method} ${path}: ${res.status} ${detail}`);
    }
    return (text ? JSON.parse(text) : {}) as T;
  }

  /** A checkout for `seats` paid relay seats, for the network. Returns its URL. */
  async checkout(networkId: string, seats: number): Promise<string> {
    const res = await this.call<{ url: string }>("POST", "/checkouts/", {
      products: [this.cfg.productId],
      seats,
      external_customer_id: externalCustomerId(networkId),
      metadata: { network_id: networkId },
      ...(this.cfg.successUrl ? { success_url: this.cfg.successUrl } : {}),
    });
    if (!res.url) throw new PolarError(502, "Polar returned a checkout without a URL");
    return res.url;
  }

  /** Changes a subscription's seat count (prorated by Polar). */
  async setSeats(subscriptionId: string, seats: number): Promise<void> {
    await this.call("PATCH", `/subscriptions/${encodeURIComponent(subscriptionId)}`, { seats });
  }

  /** A link to the network's customer portal: invoices, payment method, cancelling. */
  async portal(networkId: string, returnUrl?: string): Promise<string> {
    const res = await this.call<{ customer_portal_url: string }>("POST", "/customer-sessions/", {
      external_customer_id: externalCustomerId(networkId),
      ...(returnUrl ? { return_url: returnUrl } : {}),
    });
    return res.customer_portal_url;
  }

  get planName(): string {
    return this.cfg.planName ?? "relay";
  }

  get productId(): string {
    return this.cfg.productId;
  }

  get webhookSecret(): string {
    return this.cfg.webhookSecret;
  }
}

// --- Webhooks ---------------------------------------------------------------------------

function b64decode(s: string): Uint8Array | null {
  try {
    return Uint8Array.from(atob(s), (c) => c.charCodeAt(0));
  } catch {
    return null;
  }
}

function b64encode(b: Uint8Array): string {
  let s = "";
  for (const x of b) s += String.fromCharCode(x);
  return btoa(s);
}

async function hmac(key: Uint8Array, msg: string): Promise<string> {
  const k = await crypto.subtle.importKey("raw", key, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  return b64encode(new Uint8Array(await crypto.subtle.sign("HMAC", k, new TextEncoder().encode(msg))));
}

function constantTimeEqual(a: string, b: string): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a.charCodeAt(i) ^ b.charCodeAt(i);
  return diff === 0;
}

/**
 * The keys a webhook secret may sign with: Standard Webhooks (the base64 after
 * "whsec_"), which Polar uses for secrets made since September 2026, and Polar's
 * original scheme (the UTF-8 bytes of the whole secret).
 */
export function webhookKeys(secret: string): Uint8Array[] {
  const keys = [new TextEncoder().encode(secret)];
  const standard = secret.startsWith("whsec_") ? b64decode(secret.slice("whsec_".length)) : null;
  if (standard?.length) keys.unshift(standard);
  return keys;
}

/** Signs a webhook as Polar would, with the Standard Webhooks key (for tests). */
export async function signWebhook(secret: string, id: string, ts: number, body: string): Promise<string> {
  return `v1,${await hmac(webhookKeys(secret)[0]!, `${id}.${ts}.${body}`)}`;
}

/** Checks a delivery's signature headers against the raw body. */
export async function verifyWebhook(
  secret: string,
  headers: Headers,
  body: string,
  nowSeconds: number,
): Promise<{ ok: true; id: string } | { ok: false; reason: string }> {
  const id = headers.get("webhook-id");
  const ts = headers.get("webhook-timestamp");
  const sigs = headers.get("webhook-signature");
  if (!id || !ts || !sigs) return { ok: false, reason: "missing webhook headers" };
  if (!/^\d{1,12}$/.test(ts) || Math.abs(nowSeconds - Number(ts)) > WEBHOOK_TOLERANCE_SECONDS) {
    return { ok: false, reason: "webhook timestamp outside the allowed window" };
  }
  const given = sigs
    .split(" ")
    .filter((s) => s.startsWith("v1,"))
    .map((s) => s.slice(3));
  for (const key of webhookKeys(secret)) {
    const want = await hmac(key, `${id}.${ts}.${body}`);
    if (given.some((g) => constantTimeEqual(g, want))) return { ok: true, id };
  }
  return { ok: false, reason: "bad webhook signature" };
}

/** The parts of a Polar subscription the cloud uses. */
export interface PolarSubscription {
  id: string;
  status: string;
  seats?: number | null;
  units?: number | null;
  metadata?: Record<string, unknown> | null;
  customer?: { external_id?: string | null } | null;
  modified_at?: string | null;
  created_at?: string | null;
  product_id?: string | null;
}

const NETWORK_ID_RE = /^[a-z0-9][a-z0-9-]{7,63}$/;

/** The network a subscription belongs to: from its metadata, else its customer. */
export function subscriptionNetwork(sub: PolarSubscription): string | null {
  const fromMeta = sub.metadata?.network_id;
  if (typeof fromMeta === "string" && NETWORK_ID_RE.test(fromMeta)) return fromMeta;
  const ext = sub.customer?.external_id;
  if (typeof ext === "string" && ext.startsWith("net_") && NETWORK_ID_RE.test(ext.slice(4))) return ext.slice(4);
  return null;
}

function seconds(iso: string | null | undefined): number | null {
  if (!iso) return null;
  const ms = Date.parse(iso);
  return Number.isNaN(ms) ? null : Math.floor(ms / 1000);
}

/**
 * Applies a subscription event to the network's entitlement. Events can arrive out of
 * order (and are retried), so an event older than what's recorded for the same
 * subscription is ignored. Returns what it did.
 */
export async function applySubscription(
  store: Store,
  sub: PolarSubscription,
  plan: string,
  productId: string,
  nowSeconds: number,
): Promise<"applied" | "stale" | "ignored"> {
  if (sub.product_id && productId && sub.product_id !== productId) return "ignored";
  const networkId = subscriptionNetwork(sub);
  if (!networkId || !sub.id || typeof sub.status !== "string") return "ignored";
  if (!(await store.network(networkId))) return "ignored";
  const at = seconds(sub.modified_at) ?? seconds(sub.created_at) ?? nowSeconds;
  const cur = await store.entitlement(networkId);
  if (cur?.source === "polar" && cur.ref === sub.id && cur.updatedAt > at) return "stale";
  // Another subscription for the network only takes over if it's a good one, so a stale
  // event about an old, ended subscription can't undo a newer purchase.
  const paying = PAYING_STATUSES.includes(sub.status);
  if (cur?.source === "polar" && cur.ref && cur.ref !== sub.id && !paying && PAYING_STATUSES.includes(cur.status)) {
    return "stale";
  }
  const seats = Math.max(0, Math.min(MAX_SEATS, Math.floor(Number(sub.seats ?? sub.units ?? 0)) || 0));
  const e: Entitlement = { plan: paying ? plan : "free", status: sub.status, relayNodes: seats, source: "polar", ref: sub.id, updatedAt: at };
  await store.putEntitlement(networkId, e);
  return "applied";
}
