// The web UI as a surface: its key, its paired network (a Fleet) and which node the UI
// shows. The seed is kept by the host (the OS keychain in the desktop app); the node
// list, which isn't secret, in localStorage.

import { createContext, type ReactNode, useCallback, useContext, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { createClient } from "@connectrpc/connect";
import { SurfaceService } from "@teletype/proto/surface";
import { Fleet, newSeed, type NodeRecord, pair as pairWith, type SurfaceKeys, surfaceKeys } from "@teletype/surface";

import type { Host } from "./host.ts";

const SEED = "seed";
const NODES = "teletype.surface.nodes";
const DEVICE = "teletype.surface.device";
const SELECTED = "teletype.surface.node";

type State =
  | { phase: "loading" }
  | { phase: "unpaired" }
  | { phase: "ready"; fleet: Fleet; keys: SurfaceKeys; deviceName: string };

interface Ctx {
  host: Host;
  state: State;
  /** The node the UI shows. */
  node: string;
  select(nodeId: string): void;
  pair(code: string, deviceName: string): Promise<void>;
  /** Unpairs this device on every node, then forgets the network. */
  unpair(): Promise<void>;
  /** Forgets the network and the device key without telling the network. */
  forget(): Promise<void>;
}

const SurfaceContext = createContext<Ctx | null>(null);

export function useSurface(): Ctx {
  const ctx = useContext(SurfaceContext);
  if (!ctx) throw new Error("useSurface outside SurfaceProvider");
  return ctx;
}

/** Re-renders when a node's connection state or the node list changes. */
export function useFleet(fleet: Fleet): void {
  const version = useRef(0);
  const subscribe = useCallback(
    (f: () => void) =>
      fleet.subscribe(() => {
        version.current++;
        f();
      }),
    [fleet],
  );
  useSyncExternalStore(subscribe, () => version.current);
}

const hex = (b: Uint8Array) => Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
const unhex = (s: string) => new Uint8Array((s.match(/../g) ?? []).map((x) => parseInt(x, 16)));

function savedNodes(): NodeRecord[] {
  try {
    return JSON.parse(localStorage.getItem(NODES) ?? "[]") as NodeRecord[];
  } catch {
    return [];
  }
}

export function SurfaceProvider({ host, children }: { host: Host; children: ReactNode }) {
  const [state, setState] = useState<State>({ phase: "loading" });
  const [node, setNode] = useState(() => localStorage.getItem(SELECTED) ?? "");

  const select = useCallback((id: string) => {
    localStorage.setItem(SELECTED, id);
    setNode(id);
  }, []);

  const ready = useCallback((fleet: Fleet, keys: SurfaceKeys, deviceName: string) => {
    let saved = JSON.stringify(fleet.nodes);
    fleet.subscribe(() => {
      const now = JSON.stringify(fleet.nodes);
      if (now !== saved && fleet.nodes.length > 0) {
        saved = now;
        localStorage.setItem(NODES, now);
      }
    });
    fleet.refresh().catch(() => {});
    setState({ phase: "ready", fleet, keys, deviceName });
  }, []);

  useEffect(() => {
    let cancelled = false;
    void (async () => {
      const seed = await host.getSecret(SEED).catch(() => null);
      const nodes = savedNodes();
      if (cancelled) return;
      if (seed?.length !== 64 || nodes.length === 0) {
        setState({ phase: "unpaired" });
        return;
      }
      const keys = surfaceKeys(unhex(seed));
      ready(new Fleet(keys, nodes, { relayOnly: !directAllowed() }), keys, localStorage.getItem(DEVICE) ?? "");
    })();
    return () => {
      cancelled = true;
    };
  }, [host, ready]);

  // The selected node, or a sensible default: the one on this computer, else the first.
  useEffect(() => {
    if (state.phase !== "ready") return;
    const fleet = state.fleet;
    if (fleet.node(node)) return;
    void (async () => {
      const local = await host.localNode?.().catch(() => undefined);
      select(local?.running && fleet.node(local.nodeId) ? local.nodeId : fleet.nodes[0]!.nodeId);
    })();
  }, [state, node, host, select]);

  const pair = useCallback(
    async (code: string, deviceName: string) => {
      let seed = await host.getSecret(SEED);
      if (seed?.length !== 64) {
        seed = hex(newSeed());
        await host.setSecret(SEED, seed);
      }
      const keys = surfaceKeys(unhex(seed));
      const conn = await pairWith(code, keys, { name: deviceName, platform: host.platform, relayOnly: !directAllowed() });
      const fleet = new Fleet(keys, [conn.node], { relayOnly: !directAllowed() });
      fleet.adopt(conn);
      localStorage.setItem(NODES, JSON.stringify(fleet.nodes));
      localStorage.setItem(DEVICE, deviceName);
      if (state.phase === "ready") state.fleet.close();
      select(conn.node.nodeId);
      ready(fleet, keys, deviceName);
    },
    [host, state, ready, select],
  );

  const forget = useCallback(async () => {
    if (state.phase === "ready") state.fleet.close();
    await host.deleteSecret(SEED);
    for (const k of [NODES, DEVICE, SELECTED]) localStorage.removeItem(k);
    setNode("");
    setState({ phase: "unpaired" });
  }, [host, state]);

  const unpair = useCallback(async () => {
    if (state.phase === "ready") {
      const conn = await state.fleet.any();
      await createClient(SurfaceService, conn.transport).revokeSurface({ id: state.keys.id });
    }
    await forget();
  }, [state, forget]);

  const value = useMemo(() => ({ host, state, node, select, pair, unpair, forget }), [host, state, node, select, pair, unpair, forget]);
  return <SurfaceContext.Provider value={value}>{children}</SurfaceContext.Provider>;
}

/**
 * Whether the page may open ws:// to a node's address. A page served over https can't
 * (mixed content), so it goes through the relay.
 */
function directAllowed(): boolean {
  return window.location.protocol !== "https:";
}
