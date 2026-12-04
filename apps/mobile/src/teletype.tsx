// The app's state: whether the device is paired, its keys, and its Fleet (connections to
// the network's nodes). Screens read it with useTeletype().

import { createContext, type ReactNode, useCallback, useContext, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { AppState, Platform } from "react-native";
import { type Client, Code, ConnectError, createClient } from "@connectrpc/connect";
import { AgentService, SurfaceService, ThreadService } from "@teletype/proto";
import { type Connection, Fleet, newSeed, pair as pairWith, type SurfaceKeys, surfaceKeys } from "@teletype/surface";

import { disablePush, enablePush, type PushState } from "./push.ts";
import * as storage from "./storage.ts";

type State =
  | { phase: "loading" }
  | { phase: "unpaired" }
  | { phase: "ready"; fleet: Fleet; keys: SurfaceKeys; deviceName: string };

interface Ctx {
  state: State;
  /** Pairs with the node in a pairing code. */
  pair(code: string, deviceName: string): Promise<void>;
  /** Unpairs the device on every node, then forgets the network. */
  unpair(): Promise<void>;
  /** Forgets the network and the device's key, without telling the network. */
  forget(): Promise<void>;
  push: PushState | null;
  setPush(on: boolean): Promise<void>;
  /** Counts returns to the foreground, so screens can reload. */
  resumed: number;
}

const TeletypeContext = createContext<Ctx | null>(null);

export function useTeletype(): Ctx {
  const ctx = useContext(TeletypeContext);
  if (!ctx) throw new Error("useTeletype outside TeletypeProvider");
  return ctx;
}

/** The paired state; for screens only shown once paired. */
export function usePaired(): { fleet: Fleet; keys: SurfaceKeys; deviceName: string; resumed: number } {
  const { state, resumed } = useTeletype();
  if (state.phase !== "ready") throw new Error("not paired");
  return { ...state, resumed };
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

export function agentClient(conn: Connection): Client<typeof AgentService> {
  return createClient(AgentService, conn.transport);
}

export function threadClient(conn: Connection): Client<typeof ThreadService> {
  return createClient(ThreadService, conn.transport);
}

/**
 * The inbox, from any node (threads are in the shared knowledge base, so every node
 * has them), and the node it came from: thread actions and the threads' sessions go
 * through it, since it knows where each session runs.
 */
export async function inboxOn(fleet: Fleet, nodeId?: string): Promise<{ inbox: Client<typeof ThreadService>; agent: Client<typeof AgentService>; via: string }> {
  const conn = nodeId && fleet.node(nodeId) ? await fleet.connection(nodeId, { retry: true }) : await fleet.any();
  return { inbox: threadClient(conn), agent: agentClient(conn), via: conn.node.nodeId };
}

/** The agent API on a node. */
export async function agentOn(fleet: Fleet, nodeId: string): Promise<Client<typeof AgentService>> {
  return agentClient(await fleet.connection(nodeId, { retry: true }));
}

export function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : err instanceof Error ? err.message : String(err);
}

/** Whether the network refused the device: it was unpaired. */
export function isUnpaired(err: unknown): boolean {
  return err instanceof ConnectError && err.code === Code.PermissionDenied && /pair/.test(err.rawMessage);
}

export function TeletypeProvider({ children }: { children: ReactNode }) {
  const [state, setState] = useState<State>({ phase: "loading" });
  const [push, setPushState] = useState<PushState | null>(null);
  const [resumed, setResumed] = useState(0);
  const saved = useRef("");

  // Keeps the stored node list in step with the fleet's (it learns members as it goes).
  const adopt = useCallback((fleet: Fleet, keys: SurfaceKeys, deviceName: string) => {
    saved.current = JSON.stringify(fleet.nodes);
    fleet.subscribe(() => {
      const now = JSON.stringify(fleet.nodes);
      if (now !== saved.current && fleet.nodes.length > 0) {
        saved.current = now;
        void storage.saveNodes(fleet.nodes);
      }
    });
    setState({ phase: "ready", fleet, keys, deviceName });
  }, []);

  useEffect(() => {
    let cancelled = false;
    storage
      .load()
      .then((s) => {
        if (cancelled) return;
        if (!s.seed || !s.nodes?.length) {
          setState({ phase: "unpaired" });
          return;
        }
        const keys = surfaceKeys(s.seed);
        const fleet = new Fleet(keys, s.nodes);
        adopt(fleet, keys, s.deviceName ?? "");
        fleet.refresh().catch(() => {});
        void enablePush(fleet, { ask: false }).then(setPushState);
      })
      .catch(() => !cancelled && setState({ phase: "unpaired" }));
    return () => {
      cancelled = true;
    };
  }, [adopt]);

  // Links don't survive the background on phones; drop them, and reconnect on return.
  useEffect(() => {
    if (state.phase !== "ready") return;
    const fleet = state.fleet;
    const sub = AppState.addEventListener("change", (s) => {
      if (s === "background") fleet.disconnect();
      if (s === "active") {
        setResumed((n) => n + 1);
        fleet.refresh().catch(() => {});
      }
    });
    return () => sub.remove();
  }, [state]);

  const pair = useCallback(
    async (code: string, deviceName: string) => {
      const s = await storage.load();
      const seed = s.seed ?? newSeed();
      if (!s.seed) await storage.saveSeed(seed);
      const keys = surfaceKeys(seed);
      const conn = await pairWith(code, keys, { name: deviceName, platform: Platform.OS });
      const fleet = new Fleet(keys, [conn.node]);
      fleet.adopt(conn);
      await storage.saveNodes(fleet.nodes);
      await storage.saveDevice(deviceName);
      if (state.phase === "ready") state.fleet.close();
      adopt(fleet, keys, deviceName);
      fleet.refresh().catch(() => {});
      setPushState(await enablePush(fleet, { ask: true }));
    },
    [adopt, state],
  );

  const forget = useCallback(async () => {
    if (state.phase === "ready") state.fleet.close();
    await storage.wipe();
    setPushState(null);
    setState({ phase: "unpaired" });
  }, [state]);

  const unpair = useCallback(async () => {
    if (state.phase === "ready") {
      const conn = await state.fleet.any();
      await createClient(SurfaceService, conn.transport).revokeSurface({ id: state.keys.id });
    }
    await forget();
  }, [state, forget]);

  const setPush = useCallback(
    async (on: boolean) => {
      if (state.phase !== "ready") return;
      try {
        setPushState(on ? await enablePush(state.fleet, { ask: true }) : await disablePush(state.fleet));
      } catch (e) {
        setPushState({ kind: "error", reason: errorText(e) });
      }
    },
    [state],
  );

  const value = useMemo(() => ({ state, pair, unpair, forget, push, setPush, resumed }), [state, pair, unpair, forget, push, setPush, resumed]);
  return <TeletypeContext.Provider value={value}>{children}</TeletypeContext.Provider>;
}
