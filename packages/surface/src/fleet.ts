// A surface's connections to the nodes of its network. Pairing with one node pairs the
// device with them all (pairings live in the shared knowledge base), so an app keeps a
// record for every member, connects to each as it needs to, and learns new members
// from the network itself.

import { createClient, type Transport } from "@connectrpc/connect";
import { NetworkService } from "@teletype/proto/network";

import { connect, type Connection, type ConnectOptions, type NodeRecord } from "./connect.ts";
import type { SurfaceKeys } from "./keys.ts";

export type NodeState =
  | { state: "idle" }
  | { state: "connecting" }
  | { state: "connected"; conn: Connection }
  | { state: "offline"; error: Error; at: number };

export interface FleetOptions extends ConnectOptions {
  /** After a failed attempt, how long connection() fails fast before trying again (default 5s). */
  retryAfterMs?: number;
  /** Connects to a node (default: connect). */
  connect?: (node: NodeRecord, keys: SurfaceKeys, opts: ConnectOptions) => Promise<Connection>;
  /** Lists the network's members over a connection (default: NetworkService.GetNetwork). */
  members?: (conn: Connection) => Promise<NodeRecord[]>;
  now?: () => number;
}

/** The network's members as node records, from GetNetwork. */
export async function networkMembers(conn: Connection): Promise<NodeRecord[]> {
  const res = await createClient(NetworkService, conn.transport).getNetwork({});
  if (!res.networkId) return [];
  return res.members.map((m) => ({
    nodeId: m.nodeId,
    nodeName: m.name,
    networkId: res.networkId,
    addrs: m.addrs,
    relays: m.relays,
  }));
}

export class Fleet {
  private readonly keys: SurfaceKeys;
  private readonly opts: FleetOptions;
  private records: NodeRecord[];
  private states = new Map<string, NodeState>();
  private pending = new Map<string, Promise<Connection>>();
  private listeners = new Set<() => void>();
  private closed = false;

  constructor(keys: SurfaceKeys, nodes: NodeRecord[], opts: FleetOptions = {}) {
    if (nodes.length === 0) throw new Error("a fleet needs at least one node");
    this.keys = keys;
    this.opts = opts;
    this.records = dedupe(nodes);
  }

  /** The nodes, in the order they're tried: the one paired with first. */
  get nodes(): readonly NodeRecord[] {
    return this.records;
  }

  /** The network ID (the same for every node). */
  get networkId(): string {
    return this.records.find((n) => n.networkId)?.networkId ?? "";
  }

  node(nodeId: string): NodeRecord | undefined {
    return this.records.find((n) => n.nodeId === nodeId);
  }

  state(nodeId: string): NodeState {
    return this.states.get(nodeId) ?? { state: "idle" };
  }

  /** Calls f whenever a node's state or the node list changes. Returns an unsubscribe. */
  subscribe(f: () => void): () => void {
    this.listeners.add(f);
    return () => this.listeners.delete(f);
  }

  private changed(): void {
    for (const f of this.listeners) {
      try {
        f();
      } catch {
        // A listener's problem isn't the fleet's.
      }
    }
  }

  private set(nodeId: string, s: NodeState): void {
    this.states.set(nodeId, s);
    this.changed();
  }

  /**
   * A connection to a node: the open one, or a new one. Callers asking at the same
   * time share one attempt. Soon after a failed attempt it fails fast with the same
   * error, unless retry is set.
   */
  connection(nodeId: string, { retry = false } = {}): Promise<Connection> {
    if (this.closed) return Promise.reject(new Error("closed"));
    const node = this.node(nodeId);
    if (!node) return Promise.reject(new Error(`unknown node ${nodeId}`));
    const cur = this.state(nodeId);
    if (cur.state === "connected" && !cur.conn.client.closed) return Promise.resolve(cur.conn);
    const now = this.opts.now?.() ?? Date.now();
    if (cur.state === "offline" && !retry && now - cur.at < (this.opts.retryAfterMs ?? 5000)) return Promise.reject(cur.error);
    const inflight = this.pending.get(nodeId);
    if (inflight) return inflight;

    const attempt = (async () => {
      this.set(nodeId, { state: "connecting" });
      try {
        const conn = await (this.opts.connect ?? connect)(node, this.keys, this.opts);
        if (this.closed) {
          conn.close();
          throw new Error("closed");
        }
        this.attach(conn);
        return conn;
      } catch (e) {
        const error = e instanceof Error ? e : new Error(String(e));
        if (!this.closed) this.set(nodeId, { state: "offline", error, at: this.opts.now?.() ?? Date.now() });
        throw error;
      } finally {
        this.pending.delete(nodeId);
      }
    })();
    this.pending.set(nodeId, attempt);
    return attempt;
  }

  /** Takes over an open connection, e.g. the one pairing made. */
  adopt(conn: Connection): void {
    if (this.closed || !this.node(conn.node.nodeId)) {
      conn.close();
      return;
    }
    const cur = this.state(conn.node.nodeId);
    if (cur.state === "connected" && cur.conn !== conn) cur.conn.close();
    this.attach(conn);
  }

  private attach(conn: Connection): void {
    const nodeId = conn.node.nodeId;
    this.set(nodeId, { state: "connected", conn });
    conn.client.onClose(() => {
      const s = this.states.get(nodeId);
      if (s?.state === "connected" && s.conn === conn) this.set(nodeId, { state: "idle" });
    });
  }

  /** Any working connection: an open one if there is one, else the first node that answers, in order. */
  async any(): Promise<Connection> {
    for (const n of this.records) {
      const s = this.state(n.nodeId);
      if (s.state === "connected" && !s.conn.client.closed) return s.conn;
    }
    const errors: string[] = [];
    for (const n of this.records) {
      try {
        return await this.connection(n.nodeId, { retry: true });
      } catch (e) {
        errors.push(e instanceof Error ? e.message : String(e));
      }
    }
    throw new Error(errors.join("\n"));
  }

  /**
   * Connects to every node at once and returns the ones that answered, and why the
   * others didn't.
   */
  async all({ retry = false } = {}): Promise<{ connections: Connection[]; errors: Map<string, Error> }> {
    const connections: Connection[] = [];
    const errors = new Map<string, Error>();
    await Promise.all(
      this.records.map(async (n) => {
        try {
          connections.push(await this.connection(n.nodeId, { retry }));
        } catch (e) {
          errors.set(n.nodeId, e instanceof Error ? e : new Error(String(e)));
        }
      }),
    );
    // In the fleet's order, not the order they answered in.
    const order = new Map(this.records.map((n, i) => [n.nodeId, i]));
    connections.sort((a, b) => (order.get(a.node.nodeId) ?? 0) - (order.get(b.node.nodeId) ?? 0));
    return { connections, errors };
  }

  /**
   * Updates the node list from the network's membership, asked of any node. Members
   * that left are dropped; new ones are added. Returns the new list.
   */
  async refresh(): Promise<readonly NodeRecord[]> {
    const conn = await this.any();
    const members = await (this.opts.members ?? networkMembers)(conn);
    if (members.length === 0 || (this.networkId && members[0]?.networkId !== this.networkId)) return this.records;
    const byId = new Map(members.map((m) => [m.nodeId, m]));
    // Keep the current order, then the newcomers; keep what we knew of a member's
    // addresses if the network doesn't list any.
    const next: NodeRecord[] = [];
    for (const n of this.records) {
      const m = byId.get(n.nodeId);
      if (!m) continue;
      next.push({
        ...n,
        nodeName: m.nodeName || n.nodeName,
        networkId: m.networkId,
        addrs: m.addrs.length ? m.addrs : n.addrs,
        relays: m.relays.length ? m.relays : n.relays,
      });
      byId.delete(n.nodeId);
    }
    next.push(...byId.values());
    const gone = this.records.filter((n) => !next.some((m) => m.nodeId === n.nodeId));
    for (const n of gone) this.drop(n.nodeId);
    if (JSON.stringify(next) !== JSON.stringify(this.records)) {
      this.records = next;
      this.changed();
    }
    return this.records;
  }

  private drop(nodeId: string): void {
    const s = this.states.get(nodeId);
    if (s?.state === "connected") s.conn.close();
    this.states.delete(nodeId);
  }

  /** Closes every connection; the fleet can connect again afterwards (e.g. when an app returns to the foreground). */
  disconnect(): void {
    for (const [id, s] of this.states) {
      if (s.state === "connected") {
        this.states.set(id, { state: "idle" });
        s.conn.close();
      }
    }
    this.changed();
  }

  /** Closes every connection for good. */
  close(): void {
    this.disconnect();
    this.closed = true;
    this.listeners.clear();
  }
}

function dedupe(nodes: NodeRecord[]): NodeRecord[] {
  const seen = new Set<string>();
  return nodes.filter((n) => !seen.has(n.nodeId) && seen.add(n.nodeId));
}

/**
 * A Connect transport for one node of a fleet: each call goes over the fleet's current
 * connection to it, so calls keep working across reconnects. A node that just failed
 * to answer fails fast until the fleet's retry wait is over.
 */
export function nodeTransport(fleet: Fleet, nodeId: string): Transport {
  const conn = () => fleet.connection(nodeId);
  return {
    async unary(...args) {
      return (await conn()).transport.unary(...args);
    },
    async stream(...args) {
      return (await conn()).transport.stream(...args);
    },
  };
}
