import { DurableObject } from "cloudflare:workers";
import { errorFrame, routeFrame } from "./core.ts";
import type { Env } from "./env.ts";

interface Attachment {
  nodeId: string;
}

/**
 * One instance per network. Every node in the network holds a WebSocket to it, and it
 * forwards end-to-end encrypted frames between them.
 *
 * Uses the WebSocket Hibernation API: between messages the object can be evicted from
 * memory without dropping sockets, so idle connections incur no duration charges.
 * Keepalive pings are answered by the runtime without waking the object.
 */
export class NetworkRelay extends DurableObject<Env> {
  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    ctx.setWebSocketAutoResponse(new WebSocketRequestResponsePair("ping", "pong"));
  }

  override async fetch(request: Request): Promise<Response> {
    // The Worker has already verified the node's signature and passes its ID here.
    const nodeId = request.headers.get("X-Teletype-Node");
    if (!nodeId) return new Response("missing node", { status: 400 });

    // One connection per node: a reconnect replaces the old socket.
    for (const old of this.ctx.getWebSockets(nodeId)) {
      old.close(4000, "replaced by a newer connection");
    }

    const { 0: client, 1: server } = new WebSocketPair();
    this.ctx.acceptWebSocket(server, [nodeId]);
    server.serializeAttachment({ nodeId } satisfies Attachment);
    return new Response(null, { status: 101, webSocket: client });
  }

  override async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    if (typeof message === "string") {
      ws.send(errorFrame("bad_frame", "frames must be binary"));
      return;
    }
    const { nodeId: from } = ws.deserializeAttachment() as Attachment;
    const result = routeFrame(from, new Uint8Array(message), (id) => this.ctx.getWebSockets(id).length > 0);
    if (result.kind === "error") {
      ws.send(result.data);
      return;
    }
    for (const dest of this.ctx.getWebSockets(result.to)) {
      dest.send(result.data);
    }
  }

  override async webSocketClose(ws: WebSocket, code: number, reason: string): Promise<void> {
    // 1005/1006 aren't valid close codes to send back.
    ws.close(code === 1005 || code === 1006 ? 1000 : code, reason);
  }
}
