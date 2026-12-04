// KB entries as nodes send them (apps/runtime/internal/cloud.Entry), and checking
// them: the same canonical bytes and Ed25519 signature the runtime uses
// (internal/kb/entry.go). Changing either side is a protocol change.

export const NODE_ID_PREFIX = "tt1";

/** A KB entry on the wire: bytes as standard base64, the HLC as a decimal string. */
export interface WireEntry {
  author: string;
  seq: number;
  prev: string;
  hlc: string;
  kind: string;
  payload: string;
  signature: string;
}

export interface Entry {
  author: string;
  authorKey: Uint8Array;
  seq: bigint;
  prev: Uint8Array;
  hlc: bigint;
  kind: string;
  payload: Uint8Array;
  signature: Uint8Array;
}

const B32 = "abcdefghijklmnopqrstuvwxyz234567";

export function base32Encode(b: Uint8Array): string {
  let out = "";
  let bits = 0;
  let value = 0;
  for (const byte of b) {
    value = (value << 8) | byte;
    bits += 8;
    while (bits >= 5) {
      out += B32[(value >>> (bits - 5)) & 31];
      bits -= 5;
    }
  }
  if (bits > 0) out += B32[(value << (5 - bits)) & 31];
  return out;
}

/** Decodes unpadded lowercase base32; null unless canonical. */
export function base32Decode(s: string): Uint8Array | null {
  const out = new Uint8Array(Math.floor((s.length * 5) / 8));
  let bits = 0;
  let value = 0;
  let i = 0;
  for (const ch of s) {
    const v = B32.indexOf(ch);
    if (v < 0) return null;
    value = (value << 5) | v;
    bits += 5;
    if (bits >= 8) {
      out[i++] = (value >>> (bits - 8)) & 0xff;
      bits -= 8;
    }
  }
  if (bits >= 5 || (value & ((1 << bits) - 1)) !== 0) return null;
  return out;
}

/** The 32-byte public key in a "tt1…" node ID, or null. */
export function parseNodeId(id: string): Uint8Array | null {
  if (typeof id !== "string" || !id.startsWith(NODE_ID_PREFIX)) return null;
  const key = base32Decode(id.slice(NODE_ID_PREFIX.length));
  return key?.length === 32 ? key : null;
}

export function nodeIdFromKey(key: Uint8Array): string {
  return NODE_ID_PREFIX + base32Encode(key);
}

export function toHex(b: Uint8Array): string {
  return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

export function fromHex(s: string): Uint8Array | null {
  if (typeof s !== "string" || s.length % 2 !== 0 || !/^[0-9a-fA-F]*$/.test(s)) return null;
  const out = new Uint8Array(s.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = parseInt(s.slice(2 * i, 2 * i + 2), 16);
  return out;
}

function fromBase64(s: string): Uint8Array | null {
  if (typeof s !== "string" || !/^[A-Za-z0-9+/]*={0,2}$/.test(s)) return null;
  try {
    return Uint8Array.from(atob(s), (c) => c.charCodeAt(0));
  } catch {
    return null;
  }
}

const U64_MAX = (1n << 64n) - 1n;

/** Parses a wire entry; null if any field is malformed. Doesn't verify the signature. */
export function decodeEntry(w: WireEntry): Entry | null {
  if (!w || typeof w !== "object") return null;
  const authorKey = parseNodeId(w.author);
  if (!authorKey) return null;
  if (!Number.isSafeInteger(w.seq) || w.seq < 1) return null;
  if (typeof w.hlc !== "string" || !/^\d{1,20}$/.test(w.hlc)) return null;
  const hlc = BigInt(w.hlc);
  if (hlc === 0n || hlc > U64_MAX) return null;
  const prev = w.prev === "" ? new Uint8Array(32) : fromHex(w.prev);
  if (!prev || prev.length !== 32) return null;
  if (typeof w.kind !== "string" || w.kind === "" || w.kind.length > 128) return null;
  const payload = fromBase64(w.payload);
  const signature = fromBase64(w.signature);
  if (!payload || !signature || signature.length !== 64) return null;
  return { author: w.author, authorKey, seq: BigInt(w.seq), prev, hlc, kind: w.kind, payload, signature };
}

const SIGNING_DOMAIN = new TextEncoder().encode("teletype-kb-entry-v1\0");

function uvarint(n: number): number[] {
  const out: number[] = [];
  while (n >= 0x80) {
    out.push((n & 0x7f) | 0x80);
    n = Math.floor(n / 128);
  }
  out.push(n);
  return out;
}

function u64(n: bigint): Uint8Array {
  const b = new Uint8Array(8);
  new DataView(b.buffer).setBigUint64(0, n);
  return b;
}

/** The bytes an entry's author signs (kb.Entry.SignedBytes). */
export function signedBytes(e: Entry): Uint8Array {
  const kind = new TextEncoder().encode(e.kind);
  const parts = [
    SIGNING_DOMAIN,
    e.authorKey,
    u64(e.seq),
    e.prev,
    u64(e.hlc),
    new Uint8Array(uvarint(kind.length)),
    kind,
    new Uint8Array(uvarint(e.payload.length)),
    e.payload,
  ];
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let o = 0;
  for (const p of parts) {
    out.set(p, o);
    o += p.length;
  }
  return out;
}

/** Whether sig is key's Ed25519 signature over msg. */
export async function verifySignature(key: Uint8Array, msg: Uint8Array, sig: Uint8Array): Promise<boolean> {
  try {
    const k = await crypto.subtle.importKey("raw", key, { name: "Ed25519" }, false, ["verify"]);
    return await crypto.subtle.verify({ name: "Ed25519" }, k, sig, msg);
  } catch {
    return false;
  }
}

/** Whether the entry carries a valid signature by its author. */
export function verifyEntry(e: Entry): Promise<boolean> {
  return verifySignature(e.authorKey, signedBytes(e), e.signature);
}

export async function sha256(...parts: Uint8Array[]): Promise<Uint8Array> {
  const all = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let o = 0;
  for (const p of parts) {
    all.set(p, o);
    o += p.length;
  }
  return new Uint8Array(await crypto.subtle.digest("SHA-256", all));
}

const NETWORK_DOMAIN = new TextEncoder().encode("teletype-network-v1\0");

/** A network's ID from its founder and nonce (network.DeriveID). */
export async function deriveNetworkId(founderKey: Uint8Array, nonce: Uint8Array): Promise<string> {
  return toHex((await sha256(NETWORK_DOMAIN, founderKey, nonce)).slice(0, 16));
}
