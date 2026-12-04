import { createClient } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { AgentService, KnowledgeService, NetworkService, NodeService, SurfaceService } from "@teletype/proto";

// The UI is served by the runtime itself (or proxied to it by Vite in dev), so the API is
// always same-origin.
const transport = createConnectTransport({ baseUrl: window.location.origin });

export const nodeClient = createClient(NodeService, transport);
export const kbClient = createClient(KnowledgeService, transport);
export const networkClient = createClient(NetworkService, transport);
export const agentClient = createClient(AgentService, transport);
export const surfaceClient = createClient(SurfaceService, transport);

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
