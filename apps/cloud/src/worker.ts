import { WorkerEntrypoint } from "cloudflare:workers";

import { type Admission, Cloud } from "./api.ts";
import type { BackupConfig } from "./backups.ts";
import { D1Store, R2Blobs } from "./d1.ts";
import { Polar } from "./polar.ts";

export interface Env {
  DB: D1Database;
  FREE_RELAY_NODES?: string;
  SEAT_IDLE_DAYS?: string;
  /** Billing (Polar). Seats can be bought only when the token, product and webhook secret are all set. */
  POLAR_API?: string;
  POLAR_TOKEN?: string;
  POLAR_PRODUCT_ID?: string;
  POLAR_WEBHOOK_SECRET?: string;
  POLAR_SUCCESS_URL?: string;
  /** Encrypted backups: on when the bucket is bound. */
  BACKUPS?: R2Bucket;
  BACKUP_KEEP?: string;
  BACKUP_QUOTA_MB?: string;
  BACKUP_MAX_MB?: string;
  BACKUP_MIN_INTERVAL_MINUTES?: string;
}

// Not exported: every export of a Worker's main module must be an entrypoint.
const POLAR_API = "https://api.polar.sh/v1";

function polar(env: Env): Polar | undefined {
  if (!env.POLAR_TOKEN || !env.POLAR_PRODUCT_ID || !env.POLAR_WEBHOOK_SECRET) return undefined;
  return new Polar({
    api: env.POLAR_API || POLAR_API,
    token: env.POLAR_TOKEN,
    productId: env.POLAR_PRODUCT_ID,
    webhookSecret: env.POLAR_WEBHOOK_SECRET,
    successUrl: env.POLAR_SUCCESS_URL || undefined,
  });
}

const num = (v: string | undefined, d: number) => (v !== undefined && /^\d+$/.test(v) ? Number(v) : d);

function backups(env: Env): BackupConfig | undefined {
  if (!env.BACKUPS) return undefined;
  const mb = 1_000_000;
  return {
    blobs: new R2Blobs(env.BACKUPS),
    keep: Math.max(1, num(env.BACKUP_KEEP, 14)),
    quotaBytes: num(env.BACKUP_QUOTA_MB, 100) * mb,
    // A Worker buffers an upload to check its signature; keep that well under its memory.
    maxBytes: Math.min(num(env.BACKUP_MAX_MB, 25), 50) * mb,
    minIntervalSeconds: num(env.BACKUP_MIN_INTERVAL_MINUTES, 10) * 60,
  };
}

function cloud(env: Env): Cloud {
  return new Cloud(new D1Store(env.DB), {
    freeRelayNodes: num(env.FREE_RELAY_NODES, 2),
    seatIdleDays: num(env.SEAT_IDLE_DAYS, 30),
    polar: polar(env),
    backups: backups(env),
  });
}

/**
 * The relay binds to this entrypoint (a service binding) to ask about connections and
 * to pass on /v1/cloud/ requests, so nodes only ever need the relay's URL.
 */
export class CloudService extends WorkerEntrypoint<Env> {
  override async fetch(request: Request): Promise<Response> {
    return cloud(this.env).handle(request);
  }

  async admit(networkId: string, relayId: string): Promise<Admission> {
    return cloud(this.env).admit(networkId, relayId);
  }
}

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);
    if (url.pathname === "/healthz") return new Response("ok\n");
    return cloud(env).handle(request);
  },
} satisfies ExportedHandler<Env>;
