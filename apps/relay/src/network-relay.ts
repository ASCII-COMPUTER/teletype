import { DurableObject } from "cloudflare:workers";
import { errorFrame, GUEST_SECONDS, MAX_GUESTS, routeFrame } from "./core.ts";
import type { Env } from "./env.ts";

interface Attachment {
  nodeId: string;
  /** For a guest, when its time is up (unix ms). */
  guestUntil?: number;
}

const GUEST_TAG = "guest";

/**
 * One instance per network. Every node in the network holds a WebSocket to it, and it
 * forwards end-to-end encrypted frames between them.
 *
 * Uses the WebSocket Hibernation API: between messages the object can be evicted from
 * memory without dropping sockets, so idle connections incur no duration charges.
 * Keepalive pings are answered by the runtime without waking the object.
 *
 * Guests (keys the control plane can't place, such as a node redeeming an invite) are
 * limited in number and time; an alarm closes the ones whose time is up.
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
    const guest = request.headers.get("X-Teletype-Role") === "guest";

    // One connection per node: a reconnect replaces the old socket.
    const old = this.ctx.getWebSockets(nodeId);
    if (guest) {
      const others = this.ctx
        .getWebSockets(GUEST_TAG)
        .filter((ws) => (ws.deserializeAttachment() as Attachment).nodeId !== nodeId);
      if (others.length >= MAX_GUESTS) {
        return Response.json(
          { code: "too_many_guests", message: "too many unregistered nodes are connected to this network; try again shortly" },
          { status: 429 },
        );
      }
    }
    for (const ws of old) ws.close(4000, "replaced by a newer connection");

    const { 0: client, 1: server } = new WebSocketPair();
    const attachment: Attachment = { nodeId };
    if (guest) {
      attachment.guestUntil = Date.now() + GUEST_SECONDS * 1000;
      this.ctx.acceptWebSocket(server, [nodeId, GUEST_TAG]);
      const alarm = await this.ctx.storage.getAlarm();
      if (alarm === null || alarm > attachment.guestUntil) await this.ctx.storage.setAlarm(attachment.guestUntil);
    } else {
      this.ctx.acceptWebSocket(server, [nodeId]);
    }
    server.serializeAttachment(attachment);
    // Tell the node what it got in as, so a guest knows to register.
    const role = request.headers.get("X-Teletype-Role") ?? "member";
    return new Response(null, { status: 101, webSocket: client, headers: { "X-Teletype-Role": role } });
  }

  /** Closes guests whose time is up, and wakes again for the next one. */
  override async alarm(): Promise<void> {
    const now = Date.now();
    let next: number | undefined;
    for (const ws of this.ctx.getWebSockets(GUEST_TAG)) {
      const { guestUntil } = ws.deserializeAttachment() as Attachment;
      if (guestUntil === undefined) continue;
      if (guestUntil <= now) ws.close(4001, "guest time is up; reconnect once the network has registered this node");
      else next = Math.min(next ?? guestUntil, guestUntil);
    }
    if (next !== undefined) await this.ctx.storage.setAlarm(next);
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
