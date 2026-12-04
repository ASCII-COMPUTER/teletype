// @teletype/surface: the client side of the surface link. A surface (phone, desktop
// app, browser) pairs with a node, then calls its Connect API over an end-to-end
// encrypted link, directly or through the relay.
//
//   const keys = surfaceKeys(seed);              // seed: newSeed(), kept in a keystore
//   const conn = await pair(code, keys, { name: "Pixel", platform: "android" });
//   save(conn.node);                             // to connect(node, keys) next time
//   const nodes = createClient(NodeService, conn.transport);

export { SurfaceClient, type SurfaceRequest, type SurfaceResponse } from "./client.ts";
export {
  connect,
  type Connection,
  type ConnectOptions,
  decodePairing,
  type NodeRecord,
  pair,
  PAIRING_PREFIX,
  PairingError,
  type PairOptions,
  type Route,
} from "./connect.ts";
export { newSeed, nodeIdFromKey, nodeKey, nodeLinkKey, type SurfaceKeys, surfaceKeys } from "./keys.ts";
export { Link, LinkClosedError, type MsgConn, PROLOGUE } from "./link.ts";
export { connectUrl, relayConn } from "./relay.ts";
export { BASE_URL, createSurfaceTransport } from "./transport.ts";
export { directUrl, webSocketConn, type WebSocketConstructor, type WebSocketLike } from "./websocket.ts";
