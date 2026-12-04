// The encrypted link to a node. It runs over anything that carries whole messages: a
// WebSocket to the node's peer port, or a stream through the relay.

import { utf8, withTimeout } from "./bytes.ts";
import type { SurfaceKeys } from "./keys.ts";
import { type CipherState, initiate, MAX_MESSAGE } from "./noise.ts";

/** Binds handshakes to this protocol and version; the node uses the same. */
export const PROLOGUE = utf8.encode("teletype-surface-v1");

/** The most plaintext one link message carries. */
export const MAX_PLAINTEXT = MAX_MESSAGE - 16;

const HANDSHAKE_TIMEOUT_MS = 15_000;

/**
 * Carries whole messages. send queues a message synchronously (so messages leave in
 * the order they're encrypted) and throws once the connection is closed. read rejects
 * once it's closed.
 */
export interface MsgConn {
  send(message: Uint8Array): void;
  read(): Promise<Uint8Array>;
  close(): void;
}

export class LinkClosedError extends Error {
  override name = "LinkClosedError";
  constructor(message = "surface link closed") {
    super(message);
  }
}

/** An established link to a node. */
export class Link {
  private conn: MsgConn;
  private enc: CipherState | null;
  private dec: CipherState;

  private constructor(conn: MsgConn, enc: CipherState, dec: CipherState) {
    this.conn = conn;
    this.enc = enc;
    this.dec = dec;
  }

  /** Runs the handshake with the node whose X25519 link key is nodeKey. */
  static async dial(conn: MsgConn, keys: SurfaceKeys, nodeKey: Uint8Array): Promise<Link> {
    try {
      const hs = initiate({ privateKey: keys.linkPrivate, publicKey: keys.linkPublic }, nodeKey, PROLOGUE);
      conn.send(hs.message);
      const reply = await withTimeout(conn.read(), HANDSHAKE_TIMEOUT_MS, "surface handshake");
      const s = hs.finish(reply);
      return new Link(conn, s.send, s.recv);
    } catch (e) {
      conn.close();
      throw e;
    }
  }

  /** Encrypts and sends one message. */
  send(plaintext: Uint8Array): void {
    if (!this.enc) throw new LinkClosedError();
    if (plaintext.length > MAX_PLAINTEXT) throw new Error(`surface link: message of ${plaintext.length} bytes is too long`);
    try {
      this.conn.send(this.enc.encrypt(plaintext));
    } catch (e) {
      // The nonce is spent; nothing after this message could be decrypted.
      this.close();
      throw e;
    }
  }

  /** Receives one message. Only one caller may wait at a time. */
  async recv(): Promise<Uint8Array> {
    const msg = await this.conn.read();
    try {
      return this.dec.decrypt(msg);
    } catch {
      this.close();
      throw new LinkClosedError("surface link: a message failed to decrypt");
    }
  }

  close(): void {
    this.enc = null;
    this.conn.close();
  }
}
