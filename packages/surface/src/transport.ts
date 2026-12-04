// A Connect transport whose HTTP client is a surface link, so generated clients
// (createClient(NodeService, transport)) call the node over the link.

import type { Transport } from "@connectrpc/connect";
import type { UniversalClientFn } from "@connectrpc/connect/protocol";
import { createTransport } from "@connectrpc/connect/protocol-connect";

import { concat } from "./bytes.ts";
import type { SurfaceClient } from "./client.ts";

/** Requests' base URL; only the path matters on a link. */
export const BASE_URL = "http://surface";

/** The path and query of a request URL. React Native's URL can't parse one. */
export function requestPath(url: string): string {
  const rest = url.startsWith(BASE_URL) ? url.slice(BASE_URL.length) : url.replace(/^[a-z][a-z0-9+.-]*:\/\/[^/?#]*/i, "");
  const path = rest.split("#")[0] ?? "";
  return path.startsWith("/") ? path : "/" + path;
}

export function linkHttpClient(client: SurfaceClient): UniversalClientFn {
  return async (req) => {
    const parts: Uint8Array[] = [];
    if (req.body) for await (const chunk of req.body) parts.push(chunk);
    const res = await client.request({
      method: req.method,
      path: requestPath(req.url),
      header: req.header,
      body: concat(...parts),
      signal: req.signal,
    });
    // The Connect protocol carries trailers in the body (or as "Trailer-" headers for
    // unary calls, which the protocol layer reads from the header).
    return { status: res.status, header: res.header, body: res.body, trailer: new Headers() };
  };
}

export function createSurfaceTransport(client: SurfaceClient, opts: { useBinaryFormat?: boolean } = {}): Transport {
  return createTransport({
    httpClient: linkHttpClient(client),
    baseUrl: BASE_URL,
    useBinaryFormat: opts.useBinaryFormat ?? true,
    interceptors: [],
    acceptCompression: [],
    sendCompression: null,
    compressMinBytes: 1024,
    readMaxBytes: 0xffffffff,
    writeMaxBytes: 0xffffffff,
  });
}
