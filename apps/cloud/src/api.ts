// The control plane's API, for nodes (signed requests under /v1/cloud/), and its answer
// to the relay's question: may this key connect to this network?

import { parseNodeId, sha256, toHex, verifySignature, type WireEntry } from "./entry.ts";
import { derive, extract, type Membership, relayIdToDeviceKey } from "./membership.ts";
import {
  applySubscription,
  MAX_SEATS,
  PAYING_STATUSES as PAYING,
  type Polar,
  PolarError,
  type PolarSubscription,
  verifyWebhook,
} from "./polar.ts";
import { type BackupConfig, BackupError, Backups, UPLOAD_HEADER_MAX } from "./backups.ts";
import type { SeatRow, Store } from "./store.ts";

export const PATH_PREFIX = "/v1/cloud/";
export const MAX_CLOCK_SKEW_SECONDS = 5 * 60;
export const MAX_BODY_BYTES = 1 << 20;
export const MAX_ENTRIES = 5000;
/** How often a seat's last use is written (it's read in days). */
export const SEAT_TOUCH_SECONDS = 60 * 60;

const NETWORK_ID_RE = /^[a-z0-9][a-z0-9-]{7,63}$/;

function billingError(e: unknown): ApiError {
  if (e instanceof ApiError) return e;
  console.error("cloud: billing", e);
  const status = e instanceof PolarError && e.status >= 400 && e.status < 500 ? 400 : 502;
  return new ApiError(status, "billing_failed", "the billing provider refused the request; try again later");
}

export interface Config {
  freeRelayNodes: number;
  seatIdleDays: number;
  /** Unix seconds. */
  now?: () => number;
  /** Billing; without it, networks have only the free seats. */
  polar?: Polar;
  /** Encrypted backups; without them, the backup routes answer 501. */
  backups?: BackupConfig;
}

export type Admission =
  | { ok: true; role: "member" | "surface" | "guest" }
  | { ok: false; status: number; code: string; message: string };

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

function json(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

/** The string a node signs for a request (cloud.RequestMessage in the runtime). */
export async function requestMessage(method: string, path: string, ts: string, body: Uint8Array): Promise<string> {
  return `teletype-cloud-v1\n${method}\n${path}\n${ts}\n${toHex(await sha256(body))}`;
}

function base64UrlDecode(s: string): Uint8Array | null {
  if (!/^[A-Za-z0-9_-]*$/.test(s)) return null;
  try {
    const b64 = s.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (s.length % 4)) % 4);
    return Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
  } catch {
    return null;
  }
}

export class Cloud {
  private readonly store: Store;
  private readonly cfg: Config;
  private readonly backups?: Backups;

  constructor(store: Store, cfg: Config) {
    this.store = store;
    this.cfg = cfg;
    if (cfg.backups) this.backups = new Backups(store, cfg.backups);
  }

  private now(): number {
    return this.cfg.now?.() ?? Math.floor(Date.now() / 1000);
  }

  async handle(request: Request): Promise<Response> {
    try {
      return await this.route(request);
    } catch (e) {
      if (e instanceof ApiError || e instanceof BackupError) return json(e.status, { code: e.code, message: e.message });
      console.error("cloud: unhandled", e);
      return json(500, { code: "internal", message: "internal error" });
    }
  }

  private async route(request: Request): Promise<Response> {
    const url = new URL(request.url);
    const at = url.pathname.indexOf(PATH_PREFIX);
    if (at < 0) throw new ApiError(404, "not_found", "not found");
    const path = url.pathname.slice(at);
    const parts = path.slice(PATH_PREFIX.length).split("/").map(decodeURIComponent);
    if (request.method === "POST" && parts.length === 2 && parts[0] === "polar" && parts[1] === "webhook") {
      return this.polarWebhook(request);
    }
    if (request.method === "GET" && parts[0] === "vaults" && parts[2] === "backups" && (parts.length === 3 || parts.length === 4)) {
      // A restore: the recovery code's token, no node.
      const auth = request.headers.get("Authorization");
      if (parts.length === 3) return json(200, await this.backupsOrFail().list(parts[1]!, auth));
      return this.backupsOrFail().download(parts[1]!, parts[3]!, auth);
    }
    if (parts[0] !== "networks" || !parts[1]) throw new ApiError(404, "not_found", "not found");
    const networkId = parts[1];
    if (!NETWORK_ID_RE.test(networkId)) throw new ApiError(400, "bad_request", "invalid network id");

    const rest = parts.slice(2);
    const uploading = request.method === "POST" && rest.length === 1 && rest[0] === "backups";
    const limit = uploading && this.backups ? this.backups.cfg.maxBytes + 4 + UPLOAD_HEADER_MAX : MAX_BODY_BYTES;
    const body = await this.readBody(request, limit);
    const node = await this.authenticate(request, path, body);

    if (request.method === "POST" && rest.length === 1 && rest[0] === "membership") {
      return json(200, await this.register(networkId, node, body));
    }
    if (request.method === "POST" && rest.length === 2 && rest[0] === "billing" && rest[1] === "upgrade") {
      return json(200, await this.upgrade(networkId, node, body));
    }
    if (request.method === "POST" && rest.length === 2 && rest[0] === "billing" && rest[1] === "portal") {
      return json(200, await this.portal(networkId, node, body));
    }
    if (request.method === "GET" && rest.length === 0) {
      return json(200, await this.plan(networkId, node));
    }
    if (rest[0] === "backups") {
      await this.requireMember(networkId, node);
      const b = this.backupsOrFail();
      if (request.method === "GET" && rest.length === 1) return json(200, await b.status(networkId));
      if (request.method === "POST" && rest.length === 1) return json(200, await b.upload(networkId, node, body, this.now()));
      if (request.method === "DELETE" && rest.length === 1) {
        await b.deleteVault(networkId);
        return json(200, {});
      }
      if (request.method === "PUT" && rest.length === 2 && rest[1] === "vault") return json(200, await b.setVault(networkId, body, this.now()));
    }
    if (request.method === "DELETE" && rest.length === 2 && rest[0] === "seats") {
      await this.releaseSeat(networkId, node, rest[1]!);
      return json(200, {});
    }
    throw new ApiError(404, "not_found", "not found");
  }

  private backupsOrFail(): Backups {
    if (!this.backups) throw new ApiError(501, "no_backups_here", "this relay doesn't keep backups");
    return this.backups;
  }

  private async readBody(request: Request, limit = MAX_BODY_BYTES): Promise<Uint8Array> {
    const len = Number(request.headers.get("Content-Length") ?? "0");
    if (len > limit) throw new ApiError(413, "too_large", "request body too large");
    const body = new Uint8Array(await request.arrayBuffer());
    if (body.length > limit) throw new ApiError(413, "too_large", "request body too large");
    return body;
  }

  /** Checks the request's node signature and returns the node ID. */
  private async authenticate(request: Request, path: string, body: Uint8Array): Promise<string> {
    const node = request.headers.get("X-Teletype-Node") ?? "";
    const ts = request.headers.get("X-Teletype-Timestamp") ?? "";
    const sig = base64UrlDecode(request.headers.get("X-Teletype-Signature") ?? "");
    const key = parseNodeId(node);
    if (!key || !sig || sig.length !== 64) throw new ApiError(401, "unauthenticated", "missing or malformed node signature");
    if (!/^\d{1,12}$/.test(ts) || Math.abs(this.now() - Number(ts)) > MAX_CLOCK_SKEW_SECONDS) {
      throw new ApiError(401, "unauthenticated", "timestamp outside the allowed window; check this machine's clock");
    }
    const msg = new TextEncoder().encode(await requestMessage(request.method, path, ts, body));
    if (!(await verifySignature(key, msg, sig))) throw new ApiError(401, "unauthenticated", "bad signature");
    return node;
  }

  private async membership(networkId: string): Promise<Membership | null> {
    const net = await this.store.network(networkId);
    if (!net) return null;
    return derive(net.founder, await this.store.facts(networkId));
  }

  private async requireMember(networkId: string, node: string): Promise<Membership> {
    const m = await this.membership(networkId);
    if (!m) throw new ApiError(404, "unknown_network", "the cloud doesn't know this network yet; a member registers it");
    if (!m.members.has(node)) throw new ApiError(403, "not_a_member", "only members of the network may do that");
    return m;
  }

  /** Takes the network's membership entries; the sender must be a member by them. */
  async register(networkId: string, node: string, body: Uint8Array) {
    let entries: WireEntry[];
    try {
      const parsed = JSON.parse(new TextDecoder().decode(body)) as { entries?: unknown };
      if (!Array.isArray(parsed.entries)) throw new Error();
      entries = parsed.entries as WireEntry[];
    } catch {
      throw new ApiError(400, "bad_request", 'expected {"entries": [...]}');
    }
    if (entries.length > MAX_ENTRIES) throw new ApiError(413, "too_large", `at most ${MAX_ENTRIES} entries`);

    const ex = await extract(networkId, entries);
    const known = await this.store.network(networkId);
    const founder = known?.founder ?? ex.founders[0];
    if (!founder) {
      throw new ApiError(400, "unknown_network", "the cloud doesn't know this network; include its network.created entry");
    }
    const stored = known ? await this.store.facts(networkId) : [];
    const m = derive(founder, [...stored, ...ex.facts]);
    // Only members add to what the cloud keeps.
    if (!m.members.has(node)) throw new ApiError(403, "not_a_member", "these entries don't make this node a member of the network");

    const now = this.now();
    if (!known) await this.store.createNetwork({ id: networkId, founder, createdAt: now });
    const have = new Set(stored.map((f) => `${f.kind} ${f.author} ${f.subject}`));
    // Keep facts by members only; the rest prove nothing.
    await this.store.addFacts(
      networkId,
      ex.facts.filter((f) => m.members.has(f.author) && !have.has(`${f.kind} ${f.author} ${f.subject}`)),
    );
    // Registering is also how a node says it still uses its seat.
    const seat = (await this.store.seats(networkId)).find((s) => s.node === node);
    if (seat && now - seat.lastSeen >= SEAT_TOUCH_SECONDS) await this.store.putSeat(networkId, { ...seat, lastSeen: now });

    return { networkId, members: m.members.size, surfaces: m.surfaces.size, accepted: ex.accepted, rejected: ex.rejected };
  }

  private async allowance(networkId: string): Promise<{ plan: string; status: string; free: number; paid: number }> {
    const e = await this.store.entitlement(networkId);
    const paying = e && PAYING.includes(e.status);
    return {
      plan: e?.plan ?? "free",
      status: e?.status ?? "active",
      free: this.cfg.freeRelayNodes,
      paid: paying ? Math.max(0, e.relayNodes) : 0,
    };
  }

  private activeSeat(s: SeatRow, now: number): boolean {
    return now - s.lastSeen < this.cfg.seatIdleDays * 86400;
  }

  async plan(networkId: string, node: string) {
    await this.requireMember(networkId, node);
    const now = this.now();
    const a = await this.allowance(networkId);
    const e = await this.store.entitlement(networkId);
    const seats = (await this.store.seats(networkId))
      .map((s) => ({ node: s.node, since: s.since, lastSeen: s.lastSeen, active: this.activeSeat(s, now) }))
      .sort((x, y) => x.since - y.since);
    return {
      networkId,
      plan: a.plan,
      status: a.status,
      relayNodes: { free: a.free, paid: a.paid, allowed: a.free + a.paid, used: seats.filter((s) => s.active).length },
      seats,
      seatIdleDays: this.cfg.seatIdleDays,
      // Whether seats can be bought here, and whether the network has a subscription
      // (to manage in the billing portal).
      billing: { available: !!this.cfg.polar, subscribed: e?.source === "polar" },
    };
  }

  private billing(): Polar {
    if (!this.cfg.polar) throw new ApiError(501, "no_billing", "this relay doesn't sell seats");
    return this.cfg.polar;
  }

  /** The network's Polar subscription, if it has a good one. */
  private async subscription(networkId: string): Promise<string | null> {
    const e = await this.store.entitlement(networkId);
    return e?.source === "polar" && e.ref && PAYING.includes(e.status) ? e.ref : null;
  }

  /**
   * Paid seats: with no subscription, a checkout for `seats` (returns its URL); with
   * one, its seat count is changed to `seats` (Polar prorates; a webhook follows).
   */
  async upgrade(networkId: string, node: string, body: Uint8Array): Promise<{ url?: string; changed?: boolean }> {
    await this.requireMember(networkId, node);
    const polar = this.billing();
    let seats: unknown;
    try {
      seats = (JSON.parse(new TextDecoder().decode(body)) as { seats?: unknown }).seats;
    } catch {
      seats = undefined;
    }
    if (typeof seats !== "number" || !Number.isInteger(seats) || seats < 1 || seats > MAX_SEATS) {
      throw new ApiError(400, "bad_request", `seats must be a whole number from 1 to ${MAX_SEATS}`);
    }
    try {
      const sub = await this.subscription(networkId);
      if (sub) {
        await polar.setSeats(sub, seats);
        return { changed: true };
      }
      return { url: await polar.checkout(networkId, seats) };
    } catch (e) {
      throw billingError(e);
    }
  }

  /** A link to the network's billing portal (invoices, payment method, cancelling). */
  async portal(networkId: string, node: string, body: Uint8Array): Promise<{ url: string }> {
    await this.requireMember(networkId, node);
    const polar = this.billing();
    const e = await this.store.entitlement(networkId);
    if (e?.source !== "polar") throw new ApiError(404, "no_subscription", "this network has never paid for seats");
    let returnUrl: string | undefined;
    try {
      const r = (JSON.parse(new TextDecoder().decode(body)) as { returnUrl?: unknown }).returnUrl;
      if (typeof r === "string" && /^https?:\/\//.test(r)) returnUrl = r;
    } catch {
      // no body
    }
    try {
      return { url: await polar.portal(networkId, returnUrl) };
    } catch (err) {
      throw billingError(err);
    }
  }

  /** Polar's webhook: subscription changes become entitlements. */
  private async polarWebhook(request: Request): Promise<Response> {
    const polar = this.billing();
    const body = new TextDecoder().decode(await this.readBody(request));
    const v = await verifyWebhook(polar.webhookSecret, request.headers, body, this.now());
    if (!v.ok) throw new ApiError(403, "forbidden", v.reason);
    let event: { type?: unknown; data?: unknown };
    try {
      event = JSON.parse(body) as typeof event;
    } catch {
      throw new ApiError(400, "bad_request", "invalid JSON");
    }
    if (typeof event.type === "string" && event.type.startsWith("subscription.") && event.data && typeof event.data === "object") {
      const result = await applySubscription(this.store, event.data as PolarSubscription, polar.planName, polar.productId, this.now());
      return json(200, { result });
    }
    return json(200, { result: "ignored" });
  }

  async releaseSeat(networkId: string, node: string, target: string): Promise<void> {
    await this.requireMember(networkId, node);
    if (!parseNodeId(target)) throw new ApiError(400, "bad_request", "invalid node id");
    await this.store.deleteSeats(networkId, [target]);
  }

  /**
   * Whether a key may connect to a network on the hosted relay. Members take a seat
   * (up to the plan's allowance), paired devices are let in without one, and keys the
   * cloud can't place connect as guests: the relay limits how many and for how long,
   * which is enough to redeem an invite.
   */
  async admit(networkId: string, relayId: string): Promise<Admission> {
    const m = await this.membership(networkId);
    if (!m) return { ok: true, role: "guest" };
    if (m.members.has(relayId)) return this.seat(networkId, relayId);
    const device = relayIdToDeviceKey(relayId);
    if (device && m.surfaces.has(device)) return { ok: true, role: "surface" };
    if (device && m.revoked.has(device)) {
      return { ok: false, status: 403, code: "revoked", message: "this device was unpaired from the network" };
    }
    return { ok: true, role: "guest" };
  }

  private async seat(networkId: string, node: string): Promise<Admission> {
    const now = this.now();
    const seats = await this.store.seats(networkId);
    const mine = seats.find((s) => s.node === node);
    if (mine) {
      if (now - mine.lastSeen >= SEAT_TOUCH_SECONDS) await this.store.putSeat(networkId, { ...mine, lastSeen: now });
      return { ok: true, role: "member" };
    }
    const active = seats.filter((s) => this.activeSeat(s, now));
    const a = await this.allowance(networkId);
    const allowed = a.free + a.paid;
    if (active.length >= allowed) {
      return {
        ok: false,
        status: 402,
        code: "relay_limit",
        message:
          `this network's plan covers ${allowed} relay node${allowed === 1 ? "" : "s"} and they're all in use; ` +
          `free one with "teletype plan release NODE" or add seats to the plan. Direct and LAN routes still work.`,
      };
    }
    const lapsed = seats.filter((s) => !this.activeSeat(s, now)).map((s) => s.node);
    await this.store.deleteSeats(networkId, lapsed);
    await this.store.putSeat(networkId, { node, since: now, lastSeen: now });
    return { ok: true, role: "member" };
  }
}

