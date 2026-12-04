import { WorkerEntrypoint } from "cloudflare:workers";

import { type Admission, Cloud } from "./api.ts";
import { D1Store } from "./d1.ts";

export interface Env {
  DB: D1Database;
  FREE_RELAY_NODES?: string;
  SEAT_IDLE_DAYS?: string;
}

function cloud(env: Env): Cloud {
  const num = (v: string | undefined, d: number) => (v !== undefined && /^\d+$/.test(v) ? Number(v) : d);
  return new Cloud(new D1Store(env.DB), {
    freeRelayNodes: num(env.FREE_RELAY_NODES, 2),
    seatIdleDays: num(env.SEAT_IDLE_DAYS, 30),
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
