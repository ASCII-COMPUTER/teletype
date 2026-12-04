import { createClient, type Transport } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { AgentService, KnowledgeService, NetworkService, NodeService, SurfaceService, ThreadService } from "@teletype/proto";

// Served by the runtime itself (or proxied to it by Vite in dev), the UI calls the API
// same-origin. As a surface (the desktop app) it calls a node over the surface link
// instead: setTransport switches where every client below sends.
let current: Transport = createConnectTransport({ baseUrl: window.location.origin });

export function setTransport(t: Transport): void {
  current = t;
}

const transport: Transport = {
  unary: (...args) => current.unary(...args),
  stream: (...args) => current.stream(...args),
};

export const nodeClient = createClient(NodeService, transport);
export const kbClient = createClient(KnowledgeService, transport);
export const networkClient = createClient(NetworkService, transport);
export const agentClient = createClient(AgentService, transport);
export const surfaceClient = createClient(SurfaceService, transport);
export const threadClient = createClient(ThreadService, transport);

const decoder = new TextDecoder();
const encoder = new TextEncoder();

export function decodePayload(bytes: Uint8Array): string {
  const text = decoder.decode(bytes);
  try {
    return JSON.stringify(JSON.parse(text), null, 2);
  } catch {
    return text;
  }
}

export function encodePayload(text: string): Uint8Array {
  return encoder.encode(text);
}

// HLC timestamps: 48 bits of unix milliseconds, then a 16-bit counter.
export function hlcToDate(hlc: bigint): Date {
  return new Date(Number(hlc >> 16n));
}

export function shortId(id: string): string {
  return id.slice(0, 11);
}
