// Noise_IK_25519_ChaChaPoly_SHA256, as the node speaks it (flynn/noise). The surface is
// the initiator: it knows the node's static key from the pairing, so both sides are
// authenticated in one round trip:
//
//   <- s
//   ...
//   -> e, es, s, ss
//   <- e, ee, se
//
// The responder half exists for tests.

import { chacha20poly1305 } from "@noble/ciphers/chacha.js";
import { x25519 } from "@noble/curves/ed25519.js";
import { hkdf } from "@noble/hashes/hkdf.js";
import { sha256 } from "@noble/hashes/sha2.js";

import { concat, utf8 } from "./bytes.ts";

const PROTOCOL = "Noise_IK_25519_ChaChaPoly_SHA256";
const DHLEN = 32;
const TAGLEN = 16;

/** The largest Noise message, ciphertext included. */
export const MAX_MESSAGE = 65535;

/** One direction of an established session. */
export class CipherState {
  private k: Uint8Array;
  private n = 0;

  constructor(k: Uint8Array) {
    this.k = k;
  }

  private nonce(): Uint8Array {
    if (this.n >= Number.MAX_SAFE_INTEGER) throw new Error("noise: nonce exhausted");
    const nonce = new Uint8Array(12);
    // 32 zero bits, then the counter as 64 bits little-endian.
    let n = this.n++;
    for (let i = 4; i < 12; i++) {
      nonce[i] = n % 256;
      n = Math.floor(n / 256);
    }
    return nonce;
  }

  encrypt(plaintext: Uint8Array, ad: Uint8Array = new Uint8Array(0)): Uint8Array {
    return chacha20poly1305(this.k, this.nonce(), ad).encrypt(plaintext);
  }

  decrypt(ciphertext: Uint8Array, ad: Uint8Array = new Uint8Array(0)): Uint8Array {
    const nonce = this.nonce();
    return chacha20poly1305(this.k, nonce, ad).decrypt(ciphertext);
  }
}

/** The symmetric state shared by both handshake roles. */
class Symmetric {
  ck: Uint8Array;
  h: Uint8Array;
  k: CipherState | null = null;

  constructor(prologue: Uint8Array) {
    const name = utf8.encode(PROTOCOL);
    // The name is exactly HASHLEN bytes, so it's used as is.
    this.h = name.length === 32 ? name : sha256(name);
    this.ck = this.h;
    this.mixHash(prologue);
  }

  mixHash(data: Uint8Array): void {
    this.h = sha256(concat(this.h, data));
  }

  mixKey(ikm: Uint8Array): void {
    const out = hkdf(sha256, ikm, this.ck, new Uint8Array(0), 64);
    this.ck = out.slice(0, 32);
    this.k = new CipherState(out.slice(32, 64));
  }

  encryptAndHash(plaintext: Uint8Array): Uint8Array {
    const c = this.k ? this.k.encrypt(plaintext, this.h) : plaintext;
    this.mixHash(c);
    return c;
  }

  decryptAndHash(ciphertext: Uint8Array): Uint8Array {
    const p = this.k ? this.k.decrypt(ciphertext, this.h) : ciphertext;
    this.mixHash(ciphertext);
    return p;
  }

  /** The two transport keys: initiator to responder, then responder to initiator. */
  split(): [CipherState, CipherState] {
    const out = hkdf(sha256, new Uint8Array(0), this.ck, new Uint8Array(0), 64);
    return [new CipherState(out.slice(0, 32)), new CipherState(out.slice(32, 64))];
  }
}

function dh(priv: Uint8Array, pub: Uint8Array): Uint8Array {
  // Throws on a low-order point (an all-zero result), as the node does.
  return x25519.getSharedSecret(priv, pub);
}

export interface Session {
  send: CipherState;
  recv: CipherState;
  /** The other side's static key. */
  remoteStatic: Uint8Array;
}

export interface StaticKeyPair {
  privateKey: Uint8Array;
  publicKey: Uint8Array;
}

export class NoiseError extends Error {
  override name = "NoiseError";
}

/** Starts a handshake as the initiator. Send message, then pass the reply to finish. */
export function initiate(
  local: StaticKeyPair,
  remoteStatic: Uint8Array,
  prologue: Uint8Array,
  ephemeral: Uint8Array = x25519.utils.randomSecretKey(),
): { message: Uint8Array; finish(reply: Uint8Array): Session } {
  const ss = new Symmetric(prologue);
  ss.mixHash(remoteStatic);
  const ePub = x25519.getPublicKey(ephemeral);
  ss.mixHash(ePub);
  ss.mixKey(dh(ephemeral, remoteStatic)); // es
  const encStatic = ss.encryptAndHash(local.publicKey);
  ss.mixKey(dh(local.privateKey, remoteStatic)); // ss
  const payload = ss.encryptAndHash(new Uint8Array(0));
  const message = concat(ePub, encStatic, payload);
  let done = false;
  return {
    message,
    finish(reply) {
      if (done) throw new NoiseError("handshake already finished");
      done = true;
      if (reply.length < DHLEN + TAGLEN) throw new NoiseError("handshake reply too short");
      const re = reply.subarray(0, DHLEN);
      ss.mixHash(re);
      ss.mixKey(dh(ephemeral, re)); // ee
      ss.mixKey(dh(local.privateKey, re)); // se
      try {
        ss.decryptAndHash(reply.subarray(DHLEN));
      } catch {
        throw new NoiseError("handshake failed: the node isn't who the pairing says");
      }
      const [i2r, r2i] = ss.split();
      return { send: i2r, recv: r2i, remoteStatic };
    },
  };
}

/** Answers a handshake as the responder (the node's side; for tests). */
export function respond(
  local: StaticKeyPair,
  message: Uint8Array,
  prologue: Uint8Array,
  ephemeral: Uint8Array = x25519.utils.randomSecretKey(),
): { reply: Uint8Array; session: Session } {
  const ss = new Symmetric(prologue);
  ss.mixHash(local.publicKey);
  if (message.length < DHLEN + DHLEN + TAGLEN + TAGLEN) throw new NoiseError("handshake message too short");
  const re = message.subarray(0, DHLEN);
  ss.mixHash(re);
  ss.mixKey(dh(local.privateKey, re)); // es
  let rs: Uint8Array;
  try {
    rs = ss.decryptAndHash(message.subarray(DHLEN, DHLEN + DHLEN + TAGLEN));
    ss.mixKey(dh(local.privateKey, rs)); // ss
    ss.decryptAndHash(message.subarray(DHLEN + DHLEN + TAGLEN));
  } catch {
    throw new NoiseError("handshake failed");
  }
  const ePub = x25519.getPublicKey(ephemeral);
  ss.mixHash(ePub);
  ss.mixKey(dh(ephemeral, re)); // ee
  ss.mixKey(dh(ephemeral, rs)); // se
  const payload = ss.encryptAndHash(new Uint8Array(0));
  const [i2r, r2i] = ss.split();
  return { reply: concat(ePub, payload), session: { send: r2i, recv: i2r, remoteStatic: rs } };
}
