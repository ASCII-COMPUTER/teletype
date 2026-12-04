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

export interface VaultRow {
  networkId: string;
  vaultId: string;
  /** Hex SHA-256 of the restore token. */
  authHash: string;
  createdAt: number;
}

export interface BackupRow {
  name: string;
  size: number;
  createdAt: number;
  node: string;
  entries: number;
  digest: string;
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
  vault(networkId: string): Promise<VaultRow | null>;
  vaultById(vaultId: string): Promise<VaultRow | null>;
  /** Sets the network's vault, replacing any other (and its backup rows). */
  putVault(row: VaultRow): Promise<void>;
  /** Removes the network's vault and its backup rows. */
  deleteVault(networkId: string): Promise<void>;
  /** Newest first. */
  backups(vaultId: string): Promise<BackupRow[]>;
  putBackup(vaultId: string, row: BackupRow): Promise<void>;
  deleteBackups(vaultId: string, names: string[]): Promise<void>;
}

/** Where backup objects live: R2 in production. */
export interface Blobs {
  put(key: string, data: Uint8Array): Promise<void>;
  /** The object's bytes as a stream, or null. */
  get(key: string): Promise<ReadableStream<Uint8Array> | null>;
  delete(keys: string[]): Promise<void>;
}

export class MemoryBlobs implements Blobs {
  objects = new Map<string, Uint8Array>();
  async put(key: string, data: Uint8Array) {
    this.objects.set(key, data.slice());
  }
  async get(key: string) {
    const b = this.objects.get(key);
    return b ? new Blob([b]).stream() : null;
  }
  async delete(keys: string[]) {
    for (const k of keys) this.objects.delete(k);
  }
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
  vaults = new Map<string, VaultRow>();
  backupsBy = new Map<string, Map<string, BackupRow>>();
  async vault(networkId: string) {
    const v = this.vaults.get(networkId);
    return v ? { ...v } : null;
  }
  async vaultById(vaultId: string) {
    const v = [...this.vaults.values()].find((x) => x.vaultId === vaultId);
    return v ? { ...v } : null;
  }
  async putVault(row: VaultRow) {
    const old = this.vaults.get(row.networkId);
    if (old && old.vaultId !== row.vaultId) this.backupsBy.delete(old.vaultId);
    this.vaults.set(row.networkId, { ...row });
  }
  async deleteVault(networkId: string) {
    const old = this.vaults.get(networkId);
    if (old) this.backupsBy.delete(old.vaultId);
    this.vaults.delete(networkId);
  }
  async backups(vaultId: string) {
    return [...(this.backupsBy.get(vaultId)?.values() ?? [])]
      .map((b) => ({ ...b }))
      .sort((a, b) => b.createdAt - a.createdAt || (a.name < b.name ? 1 : -1));
  }
  async putBackup(vaultId: string, row: BackupRow) {
    const m = this.backupsBy.get(vaultId) ?? new Map<string, BackupRow>();
    m.set(row.name, { ...row });
    this.backupsBy.set(vaultId, m);
  }
  async deleteBackups(vaultId: string, names: string[]) {
    for (const n of names) this.backupsBy.get(vaultId)?.delete(n);
  }
}
