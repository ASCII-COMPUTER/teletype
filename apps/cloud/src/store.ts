// Storage behind the control plane: D1 in production (d1.ts), memory in tests.

import type { Fact } from "./membership.ts";

export interface NetworkRow {
  id: string;
  founder: string;
  createdAt: number;
}

export interface SeatRow {
  node: string;
  since: number;
  lastSeen: number;
}

export interface Entitlement {
  plan: string;
  status: string;
  /** Paid seats, on top of the free ones. */
  relayNodes: number;
  source?: string;
  ref?: string;
  updatedAt: number;
}

export interface Store {
  network(id: string): Promise<NetworkRow | null>;
  /** Creates the network unless it exists. */
  createNetwork(row: NetworkRow): Promise<void>;
  facts(networkId: string): Promise<Fact[]>;
  /** Adds facts, ignoring ones already there. */
  addFacts(networkId: string, facts: Fact[]): Promise<void>;
  seats(networkId: string): Promise<SeatRow[]>;
  /** Creates or refreshes a seat. */
  putSeat(networkId: string, seat: SeatRow): Promise<void>;
  deleteSeats(networkId: string, nodes: string[]): Promise<void>;
  entitlement(networkId: string): Promise<Entitlement | null>;
  putEntitlement(networkId: string, e: Entitlement): Promise<void>;
}

export class MemoryStore implements Store {
  networks = new Map<string, NetworkRow>();
  factsBy = new Map<string, Fact[]>();
  seatsBy = new Map<string, Map<string, SeatRow>>();
  entitlements = new Map<string, Entitlement>();

  async network(id: string) {
    return this.networks.get(id) ?? null;
  }
  async createNetwork(row: NetworkRow) {
    if (!this.networks.has(row.id)) this.networks.set(row.id, { ...row });
  }
  async facts(networkId: string) {
    return [...(this.factsBy.get(networkId) ?? [])];
  }
  async addFacts(networkId: string, facts: Fact[]) {
    const list = this.factsBy.get(networkId) ?? [];
    const key = (f: Fact) => `${f.kind} ${f.author} ${f.subject}`;
    const have = new Set(list.map(key));
    for (const f of facts) {
      if (!have.has(key(f))) {
        have.add(key(f));
        list.push({ ...f });
      }
    }
    this.factsBy.set(networkId, list);
  }
  async seats(networkId: string) {
    return [...(this.seatsBy.get(networkId)?.values() ?? [])].map((s) => ({ ...s }));
  }
  async putSeat(networkId: string, seat: SeatRow) {
    const m = this.seatsBy.get(networkId) ?? new Map<string, SeatRow>();
    m.set(seat.node, { ...seat });
    this.seatsBy.set(networkId, m);
  }
  async deleteSeats(networkId: string, nodes: string[]) {
    for (const n of nodes) this.seatsBy.get(networkId)?.delete(n);
  }
  async entitlement(networkId: string) {
    const e = this.entitlements.get(networkId);
    return e ? { ...e } : null;
  }
  async putEntitlement(networkId: string, e: Entitlement) {
    this.entitlements.set(networkId, { ...e });
  }
}
