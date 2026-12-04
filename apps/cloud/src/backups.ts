// Encrypted backups. Nodes seal snapshots of the knowledge base with a key the cloud
// never sees (it comes from the network's recovery code); the cloud keeps the ciphertext
// in R2 and an index in D1, and prunes to a per-network quota.
//
// Members manage and upload with signed requests (api.ts). A restore needs no member:
// the recovery code yields the vault ID and a restore token, whose SHA-256 the vault
// stores, so the code alone lists and downloads the backups.

import { sha256, toHex } from "./entry.ts";
import type { BackupRow, Blobs, Store, VaultRow } from "./store.ts";

export interface BackupConfig {
  blobs: Blobs;
  /** Snapshots kept per network (newest first). */
  keep: number;
  /** Total ciphertext kept per network; the newest snapshot is always kept. */
  quotaBytes: number;
  /** Largest single snapshot accepted. */
  maxBytes: number;
  /** Least time between snapshots of a network. */
  minIntervalSeconds: number;
}

export class BackupError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

const VAULT_ID_RE = /^[0-9a-f]{32}$/;
const HASH_RE = /^[0-9a-f]{64}$/;
const DIGEST_RE = /^[0-9a-f]{16,64}$/;
const NAME_RE = /^\d{12}-[0-9a-f]{8}$/;
/** Room for the upload's header in front of the snapshot. */
export const UPLOAD_HEADER_MAX = 4096;

export function objectKey(vaultId: string, name: string): string {
  return `vaults/${vaultId}/${name}`;
}

export interface UploadMeta {
  vaultId: string;
  entries: number;
  digest: string;
}

/**
 * An upload's body: a 4-byte big-endian length, that many bytes of JSON (UploadMeta),
 * then the sealed snapshot. It's one body so the node's signature covers all of it.
 */
export function parseUpload(body: Uint8Array): { meta: UploadMeta; sealed: Uint8Array } {
  if (body.length < 4) throw new BackupError(400, "bad_request", "empty upload");
  const len = new DataView(body.buffer, body.byteOffset, body.byteLength).getUint32(0);
  if (len === 0 || len > UPLOAD_HEADER_MAX || 4 + len > body.length) throw new BackupError(400, "bad_request", "bad upload header");
  let meta: Partial<UploadMeta>;
  try {
    meta = JSON.parse(new TextDecoder().decode(body.subarray(4, 4 + len))) as Partial<UploadMeta>;
  } catch {
    throw new BackupError(400, "bad_request", "bad upload header");
  }
  if (
    typeof meta.vaultId !== "string" ||
    !VAULT_ID_RE.test(meta.vaultId) ||
    typeof meta.digest !== "string" ||
    !DIGEST_RE.test(meta.digest) ||
    typeof meta.entries !== "number" ||
    !Number.isSafeInteger(meta.entries) ||
    meta.entries < 0
  ) {
    throw new BackupError(400, "bad_request", "bad upload header");
  }
  const sealed = body.subarray(4 + len);
  if (sealed.length === 0) throw new BackupError(400, "bad_request", "empty snapshot");
  return { meta: { vaultId: meta.vaultId, entries: meta.entries, digest: meta.digest }, sealed };
}

export function encodeUpload(meta: UploadMeta, sealed: Uint8Array): Uint8Array {
  const head = new TextEncoder().encode(JSON.stringify(meta));
  const out = new Uint8Array(4 + head.length + sealed.length);
  new DataView(out.buffer).setUint32(0, head.length);
  out.set(head, 4);
  out.set(sealed, 4 + head.length);
  return out;
}

function randomHex(bytes: number): string {
  return toHex(crypto.getRandomValues(new Uint8Array(bytes)));
}

export class Backups {
  private readonly store: Store;
  readonly cfg: BackupConfig;

  constructor(store: Store, cfg: BackupConfig) {
    this.store = store;
    this.cfg = cfg;
  }

  /** The network's backups and how much of the quota they use. */
  async status(networkId: string) {
    const vault = await this.store.vault(networkId);
    const list = vault ? await this.store.backups(vault.vaultId) : [];
    return {
      vaultId: vault?.vaultId ?? null,
      backups: list.map((b) => ({ name: b.name, size: b.size, createdAt: b.createdAt, node: b.node, entries: b.entries, digest: b.digest })),
      keep: this.cfg.keep,
      quotaBytes: this.cfg.quotaBytes,
      maxBytes: this.cfg.maxBytes,
      usedBytes: list.reduce((n, b) => n + b.size, 0),
    };
  }

  /**
   * Sets the network's vault. A different vault (a new recovery code) only replaces the
   * current one when asked to, and then its backups are deleted: the new code can't
   * read them.
   */
  async setVault(networkId: string, body: Uint8Array, now: number): Promise<{ replaced: boolean }> {
    let req: { vaultId?: unknown; authHash?: unknown; replace?: unknown };
    try {
      req = JSON.parse(new TextDecoder().decode(body)) as typeof req;
    } catch {
      throw new BackupError(400, "bad_request", 'expected {"vaultId", "authHash"}');
    }
    const { vaultId, authHash } = req;
    if (typeof vaultId !== "string" || !VAULT_ID_RE.test(vaultId) || typeof authHash !== "string" || !HASH_RE.test(authHash)) {
      throw new BackupError(400, "bad_request", "invalid vaultId or authHash");
    }
    const cur = await this.store.vault(networkId);
    if (cur?.vaultId === vaultId) {
      if (cur.authHash !== authHash) throw new BackupError(400, "bad_request", "that vault has a different restore token");
      return { replaced: false };
    }
    const taken = await this.store.vaultById(vaultId);
    if (taken) throw new BackupError(409, "vault_taken", "that recovery code belongs to another network");
    if (cur && req.replace !== true) {
      throw new BackupError(
        409,
        "vault_exists",
        "this network already has backups under another recovery code; use that code, or replace it (which deletes those backups)",
      );
    }
    if (cur) await this.dropObjects(cur.vaultId);
    await this.store.putVault({ networkId, vaultId, authHash, createdAt: now });
    return { replaced: !!cur };
  }

  /** Turns backups off for the network, deleting them. */
  async deleteVault(networkId: string): Promise<void> {
    const cur = await this.store.vault(networkId);
    if (!cur) return;
    await this.dropObjects(cur.vaultId);
    await this.store.deleteVault(networkId);
  }

  private async dropObjects(vaultId: string): Promise<void> {
    const names = (await this.store.backups(vaultId)).map((b) => b.name);
    await this.cfg.blobs.delete(names.map((n) => objectKey(vaultId, n)));
  }

  /** Stores a member's sealed snapshot, then prunes to the quota. */
  async upload(networkId: string, node: string, body: Uint8Array, now: number) {
    const { meta, sealed } = parseUpload(body);
    const vault = await this.store.vault(networkId);
    if (!vault) throw new BackupError(409, "no_vault", "backups are off for this network");
    if (vault.vaultId !== meta.vaultId) {
      throw new BackupError(409, "vault_mismatch", "this node's recovery code is no longer the network's; backups were turned off or the code was replaced");
    }
    if (sealed.length > this.cfg.maxBytes) {
      throw new BackupError(413, "too_large", `a backup may be at most ${Math.floor(this.cfg.maxBytes / 1e6)} MB`);
    }
    const list = await this.store.backups(vault.vaultId);
    const newest = list[0];
    if (newest && now - newest.createdAt < this.cfg.minIntervalSeconds) {
      throw new BackupError(429, "too_soon", `the last backup was under ${Math.ceil(this.cfg.minIntervalSeconds / 60)} minutes ago`);
    }
    const row: BackupRow = {
      name: `${String(now).padStart(12, "0")}-${randomHex(4)}`,
      size: sealed.length,
      createdAt: now,
      node,
      entries: meta.entries,
      digest: meta.digest,
    };
    await this.cfg.blobs.put(objectKey(vault.vaultId, row.name), sealed);
    await this.store.putBackup(vault.vaultId, row);
    await this.prune(vault.vaultId, [row, ...list]);
    return { name: row.name, size: row.size, createdAt: row.createdAt };
  }

  private async prune(vaultId: string, newestFirst: BackupRow[]): Promise<void> {
    const drop: string[] = [];
    let used = 0;
    newestFirst.forEach((b, i) => {
      used += b.size;
      if (i > 0 && (i >= this.cfg.keep || used > this.cfg.quotaBytes)) drop.push(b.name);
    });
    if (drop.length === 0) return;
    await this.cfg.blobs.delete(drop.map((n) => objectKey(vaultId, n)));
    await this.store.deleteBackups(vaultId, drop);
  }

  /** The vault a restore token opens, or an error that says nothing about which part was wrong. */
  private async openVault(vaultId: string, authorization: string | null): Promise<VaultRow> {
    const token = authorization?.startsWith("Bearer ") ? authorization.slice(7).trim() : "";
    const vault = VAULT_ID_RE.test(vaultId) ? await this.store.vaultById(vaultId) : null;
    const hash = token ? toHex(await sha256(new TextEncoder().encode(token))) : "";
    if (!vault || !token || !constantTimeEqual(hash, vault.authHash)) {
      throw new BackupError(404, "no_backups", "no backups for this recovery code");
    }
    return vault;
  }

  /** For a restore: the vault's backups, newest first. */
  async list(vaultId: string, authorization: string | null) {
    const vault = await this.openVault(vaultId, authorization);
    const list = await this.store.backups(vault.vaultId);
    return { backups: list.map((b) => ({ name: b.name, size: b.size, createdAt: b.createdAt, entries: b.entries })) };
  }

  /** For a restore: one backup's ciphertext. */
  async download(vaultId: string, name: string, authorization: string | null): Promise<Response> {
    const vault = await this.openVault(vaultId, authorization);
    if (!NAME_RE.test(name)) throw new BackupError(404, "not_found", "no such backup");
    const row = (await this.store.backups(vault.vaultId)).find((b) => b.name === name);
    const body = row ? await this.cfg.blobs.get(objectKey(vault.vaultId, name)) : null;
    if (!row || !body) throw new BackupError(404, "not_found", "no such backup");
    return new Response(body, {
      status: 200,
      headers: { "Content-Type": "application/octet-stream", "Content-Length": String(row.size), "Cache-Control": "no-store" },
    });
  }
}

function constantTimeEqual(a: string, b: string): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) diff |= a.charCodeAt(i) ^ b.charCodeAt(i);
  return diff === 0;
}
