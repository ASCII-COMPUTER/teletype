// Native notifications for tool calls waiting for approval, while the window is in the
// background. Each node is polled for the sessions it runs; a session that starts
// waiting after the first poll is announced once.

import { useEffect } from "react";
import { createClient } from "@connectrpc/connect";
import { AgentService, type Session, SessionStatus } from "@teletype/proto";
import { type Fleet, nodeTransport } from "@teletype/surface";

import type { Host } from "./host.ts";

const POLL_MS = 5000;

/** The sessions a node runs that wait for the user. Delegated ones surface through their parent. */
export function waitingHere(nodeId: string, sessions: Session[]): Session[] {
  return sessions.filter((s) => s.status === SessionStatus.WAITING && s.nodeId === nodeId && !s.delegation);
}

export function ApprovalNotifier({ fleet, host }: { fleet: Fleet; host: Host }) {
  useEffect(() => {
    const notify = host.notify;
    if (!notify) return;
    // Per node, the sessions that were waiting at the last poll; absent until the first.
    const seen = new Map<string, Set<string>>();
    let stopped = false;

    const poll = async (nodeId: string) => {
      let sessions: Session[];
      try {
        sessions = (await createClient(AgentService, nodeTransport(fleet, nodeId)).listSessions({ limit: 50 })).sessions;
      } catch {
        return; // offline for now; the fleet retries after its wait
      }
      const waiting = waitingHere(nodeId, sessions);
      const prev = seen.get(nodeId);
      seen.set(nodeId, new Set(waiting.map((s) => s.id)));
      if (!prev || stopped || document.hasFocus()) return;
      for (const s of waiting) {
        if (prev.has(s.id)) continue;
        const who = s.specialist ? `@${s.specialist}` : "The agent";
        void notify(s.title || "TELETYPE", `${who} wants approval on ${s.nodeName || nodeId.slice(0, 11)}`).catch(() => {});
      }
    };

    const tick = () => void Promise.all(fleet.nodes.map((n) => poll(n.nodeId)));
    tick();
    const timer = setInterval(tick, POLL_MS);
    return () => {
      stopped = true;
      clearInterval(timer);
    };
  }, [fleet, host]);
  return null;
}
