import { admission, verifyConnect } from "./core.ts";
import type { Env } from "./env.ts";

export { NetworkRelay } from "./network-relay.ts";

const CONNECT_RE = /^\/v1\/networks\/([^/]+)\/connect$/;

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);

    if (url.pathname === "/healthz") return new Response("ok\n");

    // The control plane's API lives on the relay's origin, so nodes need only its URL.
    // A relay without one answers a plain 404, which nodes read as "no cloud". If the
    // control plane can't answer, 503: nodes try again later.
    if (url.pathname.startsWith("/v1/cloud/")) {
      if (env.CLOUD) {
        try {
          return await env.CLOUD.fetch(request);
        } catch (err) {
          console.error("relay: the control plane didn't answer", err);
          return Response.json({ code: "unavailable", message: "the relay's control plane is unavailable" }, { status: 503 });
        }
      }
      return new Response("not found", { status: 404 });
    }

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

    const admit = await admission(env.CLOUD, networkId, auth.nodeId);
    if (!admit.ok) {
      return Response.json({ code: admit.code, message: admit.message }, { status: admit.status });
    }

    const stub = env.NETWORK.get(env.NETWORK.idFromName(networkId));
    const headers = new Headers(request.headers);
    headers.set("X-Teletype-Node", auth.nodeId);
    headers.set("X-Teletype-Role", admit.role);
    return stub.fetch(new Request(request, { headers }));
  },
} satisfies ExportedHandler<Env>;
