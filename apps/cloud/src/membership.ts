// What a network's membership entries prove, reduced to facts, and the membership those
// facts add up to. Mirrors network.Derive and the surface registry in the runtime: a
// founder whose key and nonce hash to the network ID; admissions that count only when
// their author is a member; devices paired by members and not unpaired by one.

import { decodeEntry, deriveNetworkId, fromHex, parseNodeId, toHex, verifyEntry, type WireEntry } from "./entry.ts";

export const KIND_CREATED = "network.created";
export const KIND_MEMBER_ADDED = "network.member.added";
export const KIND_PAIRED = "surface.paired";
export const KIND_REVOKED = "surface.revoked";

export type FactKind = "member" | "paired" | "revoked";

/** author admitted (member), paired or unpaired (paired, revoked) subject. */
export interface Fact {
  kind: FactKind;
  author: string;
  /** A node ID for "member", a device key (hex, lowercase) otherwise. */
  subject: string;
}

export interface Extracted {
  /** Founders that the entries prove (normally zero or one). */
  founders: string[];
  facts: Fact[];
  accepted: number;
  rejected: number;
}

function json(payload: Uint8Array): Record<string, unknown> | null {
  try {
    const v = JSON.parse(new TextDecoder().decode(payload)) as unknown;
    return v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : null;
  } catch {
    return null;
  }
}

function deviceKey(v: unknown): string | null {
  if (typeof v !== "string") return null;
  const b = fromHex(v.trim());
  return b?.length === 32 ? toHex(b) : null;
}

/**
 * Verifies entries and turns the ones about networkId into facts. Entries that are
 * malformed or badly signed are rejected; ones about other networks or of other kinds
 * are ignored (but still accepted).
 */
export async function extract(networkId: string, entries: WireEntry[]): Promise<Extracted> {
  const out: Extracted = { founders: [], facts: [], accepted: 0, rejected: 0 };
  const seen = new Set<string>();
  const fact = (f: Fact) => {
    const k = `${f.kind} ${f.author} ${f.subject}`;
    if (!seen.has(k)) {
      seen.add(k);
      out.facts.push(f);
    }
  };
  for (const w of entries) {
    const e = decodeEntry(w);
    if (!e || !(await verifyEntry(e))) {
      out.rejected++;
      continue;
    }
    out.accepted++;
    const p = json(e.payload);
    if (!p) continue;
    switch (e.kind) {
      case KIND_CREATED: {
        const nonce = typeof p.nonce === "string" ? fromHex(p.nonce) : null;
        if (p.network_id === networkId && nonce && (await deriveNetworkId(e.authorKey, nonce)) === networkId) {
          if (!out.founders.includes(e.author)) out.founders.push(e.author);
        }
        break;
      }
      case KIND_MEMBER_ADDED:
        if (p.network_id === networkId && typeof p.node === "string" && parseNodeId(p.node)) {
          fact({ kind: "member", author: e.author, subject: p.node });
        }
        break;
      case KIND_PAIRED: {
        const key = deviceKey(p.surface);
        if (key) fact({ kind: "paired", author: e.author, subject: key });
        break;
      }
      case KIND_REVOKED: {
        const key = deviceKey(p.surface);
        if (key) fact({ kind: "revoked", author: e.author, subject: key });
        break;
      }
    }
  }
  return out;
}

export interface Membership {
  founder: string;
  members: Set<string>;
  /** Paired devices' keys (hex), not counting unpaired ones. */
  surfaces: Set<string>;
  revoked: Set<string>;
}

/** The membership a founder and facts add up to. Facts may come in any order. */
export function derive(founder: string, facts: Fact[]): Membership {
  const members = new Set([founder]);
  let pending = facts.filter((f) => f.kind === "member");
  for (let changed = true; changed; ) {
    changed = false;
    const rest: Fact[] = [];
    for (const f of pending) {
      if (!members.has(f.author)) rest.push(f);
      else if (!members.has(f.subject)) {
        members.add(f.subject);
        changed = true;
      }
    }
    pending = rest;
  }
  const paired = new Set<string>();
  const revoked = new Set<string>();
  for (const f of facts) {
    if (!members.has(f.author)) continue;
    if (f.kind === "paired") paired.add(f.subject);
    if (f.kind === "revoked") revoked.add(f.subject);
  }
  const surfaces = new Set([...paired].filter((s) => !revoked.has(s)));
  return { founder, members, surfaces, revoked };
}

/** The device key (hex) behind a relay ID, which is a device's key as a node ID. */
export function relayIdToDeviceKey(relayId: string): string | null {
  const key = parseNodeId(relayId);
  return key ? toHex(key) : null;
}
