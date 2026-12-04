// The control plane's API, for nodes (signed requests under /v1/cloud/), and its answer
// to the relay's question: may this key connect to this network?

import { parseNodeId, sha256, toHex, verifySignature, type WireEntry } from "./entry.ts";
import { derive, extract, type Membership, relayIdToDeviceKey } from "./membership.ts";
import type { SeatRow, Store } from "./store.ts";

export const PATH_PREFIX = "/v1/cloud/";
export const MAX_CLOCK_SKEW_SECONDS = 5 * 60;
export const MAX_BODY_BYTES = 1 << 20;
export const MAX_ENTRIES = 5000;
/** How often a seat's last use is written (it's read in days). */
export const SEAT_TOUCH_SECONDS = 60 * 60;

const NETWORK_ID_RE = /^[a-z0-9][a-z0-9-]{7,63}$/;

export interface Config {
  freeRelayNodes: number;
  seatIdleDays: number;
  /** Unix seconds. */
  now?: () => number;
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

  constructor(store: Store, cfg: Config) {
    this.store = store;
    this.cfg = cfg;
  }

  private now(): number {
    return this.cfg.now?.() ?? Math.floor(Date.now() / 1000);
  }

  async handle(request: Request): Promise<Response> {
    try {
      return await this.route(request);
    } catch (e) {
      if (e instanceof ApiError) return json(e.status, { code: e.code, message: e.message });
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
    if (parts[0] !== "networks" || !parts[1]) throw new ApiError(404, "not_found", "not found");
    const networkId = parts[1];
    if (!NETWORK_ID_RE.test(networkId)) throw new ApiError(400, "bad_request", "invalid network id");

    const body = await this.readBody(request);
    const node = await this.authenticate(request, path, body);
    const rest = parts.slice(2);

    if (request.method === "POST" && rest.length === 1 && rest[0] === "membership") {
      return json(200, await this.register(networkId, node, body));
    }
    if (request.method === "GET" && rest.length === 0) {
      return json(200, await this.plan(networkId, node));
    }
    if (request.method === "DELETE" && rest.length === 2 && rest[0] === "seats") {
      await this.releaseSeat(networkId, node, rest[1]!);
      return json(200, {});
    }
    throw new ApiError(404, "not_found", "not found");
  }

  private async readBody(request: Request): Promise<Uint8Array> {
    const len = Number(request.headers.get("Content-Length") ?? "0");
    if (len > MAX_BODY_BYTES) throw new ApiError(413, "too_large", "request body too large");
    const body = new Uint8Array(await request.arrayBuffer());
    if (body.length > MAX_BODY_BYTES) throw new ApiError(413, "too_large", "request body too large");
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
    const paying = e && ["active", "trialing", "past_due"].includes(e.status);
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
    };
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

