import { verifyConnect } from "./core.ts";
import type { Env } from "./env.ts";

export { NetworkRelay } from "./network-relay.ts";

const CONNECT_RE = /^\/v1\/networks\/([^/]+)\/connect$/;

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);

    if (url.pathname === "/healthz") return new Response("ok\n");

    const match = CONNECT_RE.exec(url.pathname);
    if (!match) return new Response("not found", { status: 404 });
    if (request.headers.get("Upgrade")?.toLowerCase() !== "websocket") {
      return new Response("expected a WebSocket upgrade", { status: 426 });
    }

    const networkId = decodeURIComponent(match[1]!);
    // Verify in the Worker so bad requests never wake (or bill) a Durable Object.
    const auth = await verifyConnect({
      networkId,
      nodeId: url.searchParams.get("node"),
      ts: url.searchParams.get("ts"),
      sig: url.searchParams.get("sig"),
      nowSeconds: Math.floor(Date.now() / 1000),
    });
    if (!auth.ok) return new Response(auth.reason, { status: auth.status });

    const stub = env.NETWORK.get(env.NETWORK.idFromName(networkId));
    const headers = new Headers(request.headers);
    headers.set("X-Teletype-Node", auth.nodeId);
    return stub.fetch(new Request(request, { headers }));
  },
} satisfies ExportedHandler<Env>;
