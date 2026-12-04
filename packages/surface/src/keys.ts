// A surface's identity is an Ed25519 key, like a node's. Its link key is the X25519
// form of the same key (libsodium's crypto_sign_ed25519_sk_to_curve25519), which is
// what the node sees and what the pairing records.

import { ed25519, x25519 } from "@noble/curves/ed25519.js";
import { randomBytes } from "@noble/hashes/utils.js";

import { base32Decode, base32Encode, toHex } from "./bytes.ts";

/** Node IDs are "tt1" + the Ed25519 public key in lowercase base32. */
export const NODE_ID_PREFIX = "tt1";

export interface SurfaceKeys {
  /** The 32-byte Ed25519 seed: the secret to store on the device. */
  readonly seed: Uint8Array;
  /** The Ed25519 public key. */
  readonly publicKey: Uint8Array;
  /** The surface's ID as nodes list it: the public key in hex. */
  readonly id: string;
  /** The surface's ID on the relay, which it connects to like a node. */
  readonly relayId: string;
  /** The X25519 key pair for the link. */
  readonly linkPrivate: Uint8Array;
  readonly linkPublic: Uint8Array;
  sign(message: Uint8Array): Uint8Array;
}

/** A new random seed for a surface identity. Store it in the platform's keystore. */
export function newSeed(): Uint8Array {
  return randomBytes(32);
}

export function surfaceKeys(seed: Uint8Array): SurfaceKeys {
  if (seed.length !== 32) throw new Error("a surface seed is 32 bytes");
  const publicKey = ed25519.getPublicKey(seed);
  const linkPrivate = ed25519.utils.toMontgomerySecret(seed);
  return {
    seed,
    publicKey,
    id: toHex(publicKey),
    relayId: nodeIdFromKey(publicKey),
    linkPrivate,
    linkPublic: x25519.getPublicKey(linkPrivate),
    sign: (message) => ed25519.sign(message, seed),
  };
}

export function nodeIdFromKey(publicKey: Uint8Array): string {
  return NODE_ID_PREFIX + base32Encode(publicKey);
}

/** The Ed25519 public key in a node ID. */
export function nodeKey(nodeId: string): Uint8Array {
  if (!nodeId.startsWith(NODE_ID_PREFIX)) throw new Error(`node id ${JSON.stringify(nodeId)}: missing "tt1" prefix`);
  const key = base32Decode(nodeId.slice(NODE_ID_PREFIX.length));
  if (!key || key.length !== 32) throw new Error(`node id ${JSON.stringify(nodeId)}: not a 32-byte key`);
  return key;
}

/** A node's X25519 link key, from its ID. */
export function nodeLinkKey(nodeId: string): Uint8Array {
  return ed25519.utils.toMontgomery(nodeKey(nodeId));
}
