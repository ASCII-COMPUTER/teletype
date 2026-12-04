// The Store on D1 (schema in migrations/).

import type { Fact, FactKind } from "./membership.ts";
import type { BackupRow, Blobs, Entitlement, NetworkRow, SeatRow, Store, VaultRow } from "./store.ts";

export class D1Store implements Store {
  private readonly db: D1Database;

  constructor(db: D1Database) {
    this.db = db;
  }

  async network(id: string): Promise<NetworkRow | null> {
    const r = await this.db
      .prepare("SELECT id, founder, created_at FROM networks WHERE id = ?")
      .bind(id)
      .first<{ id: string; founder: string; created_at: number }>();
    return r ? { id: r.id, founder: r.founder, createdAt: r.created_at } : null;
  }

  async createNetwork(row: NetworkRow): Promise<void> {
    await this.db
      .prepare("INSERT OR IGNORE INTO networks (id, founder, created_at) VALUES (?, ?, ?)")
      .bind(row.id, row.founder, row.createdAt)
      .run();
  }

  async facts(networkId: string): Promise<Fact[]> {
    const { results } = await this.db
      .prepare("SELECT kind, author, subject FROM facts WHERE network_id = ?")
      .bind(networkId)
      .all<{ kind: FactKind; author: string; subject: string }>();
    return results.map((r) => ({ kind: r.kind, author: r.author, subject: r.subject }));
  }

  async addFacts(networkId: string, facts: Fact[]): Promise<void> {
    if (facts.length === 0) return;
    const stmt = this.db.prepare("INSERT OR IGNORE INTO facts (network_id, kind, author, subject) VALUES (?, ?, ?, ?)");
    // D1 batches run in one transaction.
    for (let i = 0; i < facts.length; i += 100) {
      await this.db.batch(facts.slice(i, i + 100).map((f) => stmt.bind(networkId, f.kind, f.author, f.subject)));
    }
  }

  async seats(networkId: string): Promise<SeatRow[]> {
    const { results } = await this.db
      .prepare("SELECT node_id, since, last_seen FROM seats WHERE network_id = ?")
      .bind(networkId)
      .all<{ node_id: string; since: number; last_seen: number }>();
    return results.map((r) => ({ node: r.node_id, since: r.since, lastSeen: r.last_seen }));
  }

  async putSeat(networkId: string, seat: SeatRow): Promise<void> {
    await this.db
      .prepare(
        "INSERT INTO seats (network_id, node_id, since, last_seen) VALUES (?, ?, ?, ?) " +
          "ON CONFLICT (network_id, node_id) DO UPDATE SET last_seen = excluded.last_seen",
      )
      .bind(networkId, seat.node, seat.since, seat.lastSeen)
      .run();
  }

  async deleteSeats(networkId: string, nodes: string[]): Promise<void> {
    if (nodes.length === 0) return;
    const stmt = this.db.prepare("DELETE FROM seats WHERE network_id = ? AND node_id = ?");
    await this.db.batch(nodes.map((n) => stmt.bind(networkId, n)));
  }

  async entitlement(networkId: string): Promise<Entitlement | null> {
    const r = await this.db
      .prepare("SELECT plan, status, relay_nodes, source, ref, updated_at FROM entitlements WHERE network_id = ?")
      .bind(networkId)
      .first<{ plan: string; status: string; relay_nodes: number; source: string | null; ref: string | null; updated_at: number }>();
    if (!r) return null;
    return {
      plan: r.plan,
      status: r.status,
      relayNodes: r.relay_nodes,
      source: r.source ?? undefined,
      ref: r.ref ?? undefined,
      updatedAt: r.updated_at,
    };
  }

  async putEntitlement(networkId: string, e: Entitlement): Promise<void> {
    await this.db
      .prepare(
        "INSERT INTO entitlements (network_id, plan, status, relay_nodes, source, ref, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?) " +
          "ON CONFLICT (network_id) DO UPDATE SET plan = excluded.plan, status = excluded.status, " +
          "relay_nodes = excluded.relay_nodes, source = excluded.source, ref = excluded.ref, updated_at = excluded.updated_at",
      )
      .bind(networkId, e.plan, e.status, e.relayNodes, e.source ?? null, e.ref ?? null, e.updatedAt)
      .run();
  }

  private static vaultRow(r: { network_id: string; vault_id: string; auth_hash: string; created_at: number } | null): VaultRow | null {
    return r ? { networkId: r.network_id, vaultId: r.vault_id, authHash: r.auth_hash, createdAt: r.created_at } : null;
  }

  async vault(networkId: string): Promise<VaultRow | null> {
    return D1Store.vaultRow(
      await this.db
        .prepare("SELECT network_id, vault_id, auth_hash, created_at FROM vaults WHERE network_id = ?")
        .bind(networkId)
        .first(),
    );
  }

  async vaultById(vaultId: string): Promise<VaultRow | null> {
    return D1Store.vaultRow(
      await this.db
        .prepare("SELECT network_id, vault_id, auth_hash, created_at FROM vaults WHERE vault_id = ?")
        .bind(vaultId)
        .first(),
    );
  }

  async putVault(row: VaultRow): Promise<void> {
    await this.db.batch([
      this.db
        .prepare("DELETE FROM backups WHERE vault_id IN (SELECT vault_id FROM vaults WHERE network_id = ? AND vault_id <> ?)")
        .bind(row.networkId, row.vaultId),
      this.db
        .prepare(
          "INSERT INTO vaults (network_id, vault_id, auth_hash, created_at) VALUES (?, ?, ?, ?) " +
            "ON CONFLICT (network_id) DO UPDATE SET vault_id = excluded.vault_id, auth_hash = excluded.auth_hash, created_at = excluded.created_at",
        )
        .bind(row.networkId, row.vaultId, row.authHash, row.createdAt),
    ]);
  }

  async deleteVault(networkId: string): Promise<void> {
    await this.db.batch([
      this.db.prepare("DELETE FROM backups WHERE vault_id IN (SELECT vault_id FROM vaults WHERE network_id = ?)").bind(networkId),
      this.db.prepare("DELETE FROM vaults WHERE network_id = ?").bind(networkId),
    ]);
  }

  async backups(vaultId: string): Promise<BackupRow[]> {
    const { results } = await this.db
      .prepare("SELECT name, size, created_at, node_id, entries, digest FROM backups WHERE vault_id = ? ORDER BY created_at DESC, name DESC")
      .bind(vaultId)
      .all<{ name: string; size: number; created_at: number; node_id: string; entries: number; digest: string }>();
    return results.map((r) => ({ name: r.name, size: r.size, createdAt: r.created_at, node: r.node_id, entries: r.entries, digest: r.digest }));
  }

  async putBackup(vaultId: string, row: BackupRow): Promise<void> {
    await this.db
      .prepare("INSERT OR REPLACE INTO backups (vault_id, name, size, created_at, node_id, entries, digest) VALUES (?, ?, ?, ?, ?, ?, ?)")
      .bind(vaultId, row.name, row.size, row.createdAt, row.node, row.entries, row.digest)
      .run();
  }

  async deleteBackups(vaultId: string, names: string[]): Promise<void> {
    if (names.length === 0) return;
    const stmt = this.db.prepare("DELETE FROM backups WHERE vault_id = ? AND name = ?");
    await this.db.batch(names.map((n) => stmt.bind(vaultId, n)));
  }
}

/** Blobs in an R2 bucket. */
export class R2Blobs implements Blobs {
  private readonly bucket: R2Bucket;

  constructor(bucket: R2Bucket) {
    this.bucket = bucket;
  }

  async put(key: string, data: Uint8Array): Promise<void> {
    await this.bucket.put(key, data);
  }

  async get(key: string): Promise<ReadableStream<Uint8Array> | null> {
    const obj = await this.bucket.get(key);
    return obj ? (obj.body as ReadableStream<Uint8Array>) : null;
  }

  async delete(keys: string[]): Promise<void> {
    for (let i = 0; i < keys.length; i += 1000) await this.bucket.delete(keys.slice(i, i + 1000));
  }
}
