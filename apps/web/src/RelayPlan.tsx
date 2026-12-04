import { useEffect, useState } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { GetPlanResponse } from "@teletype/proto";
import { networkClient } from "./api.ts";

const REFRESH_MS = 60_000;

/** The hosted relay's plan: seats in use, and who holds them. Nothing for a relay of your own. */
export function RelayPlan({ relayUrl }: { relayUrl: string }) {
  const [plan, setPlan] = useState<GetPlanResponse>();
  const [error, setError] = useState<string>();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState<string>();

  async function load() {
    try {
      setPlan(await networkClient.getPlan({}));
      setError(undefined);
    } catch (err) {
      setError(err instanceof ConnectError ? err.rawMessage : String(err));
    }
  }

  useEffect(() => {
    void load();
    const t = setInterval(() => void load(), REFRESH_MS);
    return () => clearInterval(t);
  }, [relayUrl]);

  async function release(nodeId: string, name: string) {
    if (!window.confirm(`Release ${name || nodeId.slice(0, 11)}'s relay seat? It can take a seat again later if one is free.`)) return;
    setBusy(nodeId);
    try {
      await networkClient.releaseRelaySeat({ nodeId });
      await load();
    } catch (err) {
      setError(err instanceof ConnectError ? err.rawMessage : String(err));
    } finally {
      setBusy(undefined);
    }
  }

  if (error) return <p className="muted small" title={error}>Relay plan unavailable</p>;
  if (!plan?.hosted) return null;
  const full = plan.relayNodesUsed >= plan.relayNodesAllowed;
  return (
    <div className="relay-plan">
      <p className="muted small">
        {plan.plan === "free" ? "Free plan" : `Plan: ${plan.plan}`}
        {plan.status && plan.status !== "active" ? ` (${plan.status.replace(/_/g, " ")})` : ""} · relay seats{" "}
        {plan.relayNodesUsed}/{plan.relayNodesAllowed}{" "}
        <button type="button" className="link" onClick={() => setOpen(!open)}>
          {open ? "hide" : "details"}
        </button>
      </p>
      {plan.relayRole === "guest" && <p className="muted small">This node is connected as a guest until the relay's control plane learns of it.</p>}
      {full && !open && <p className="muted small">Every seat is taken; another node can't use the relay until one is released.</p>}
      {open && (
        <ul className="members">
          {plan.seats.map((s) => (
            <li key={s.nodeId}>
              <span className={s.active ? "dot" : "dot dot-idle"} />
              <span className="member-name" title={s.nodeId}>
                {s.name || s.nodeId.slice(0, 11)}
              </span>
              <span className="muted small">
                {s.active ? `used ${new Date(Number(s.lastSeen?.seconds ?? 0n) * 1000).toLocaleDateString()}` : "lapsed"}
              </span>
              <button type="button" className="link" disabled={busy === s.nodeId} onClick={() => void release(s.nodeId, s.name)}>
                release
              </button>
            </li>
          ))}
          {plan.seats.length === 0 && <li className="muted small">No node has used the relay yet.</li>}
        </ul>
      )}
    </div>
  );
}
