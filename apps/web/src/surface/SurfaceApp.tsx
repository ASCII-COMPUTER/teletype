// The web UI as a surface (the desktop app): pair first, then the usual UI for one node
// of the network at a time, over the surface link, with a bar to switch nodes.

import { useMemo, useState } from "react";
import { type Fleet, nodeTransport, type NodeState } from "@teletype/surface";

import { setTransport } from "../api.ts";
import { App } from "../App.tsx";
import { ApprovalNotifier } from "./approvals.tsx";
import type { Host } from "./host.ts";
import { PairScreen } from "./PairScreen.tsx";
import { SurfaceProvider, useFleet, useSurface } from "./state.tsx";

export function SurfaceApp({ host }: { host: Host }) {
  return (
    <SurfaceProvider host={host}>
      <Gate />
    </SurfaceProvider>
  );
}

function Gate() {
  const { state, node, host } = useSurface();
  if (state.phase === "unpaired") return <PairScreen />;
  if (state.phase === "loading" || !state.fleet.node(node)) {
    return (
      <div className="shell">
        <p className="muted surface-loading">Loading…</p>
      </div>
    );
  }
  return (
    <>
      <ApprovalNotifier fleet={state.fleet} host={host} />
      <NodeView key={node} fleet={state.fleet} nodeId={node} />
    </>
  );
}

/** The UI for one node. Keyed by node, so switching starts it afresh. */
function NodeView({ fleet, nodeId }: { fleet: Fleet; nodeId: string }) {
  // Before the UI's first render: its clients send through this node from then on.
  useMemo(() => setTransport(nodeTransport(fleet, nodeId)), [fleet, nodeId]);
  return <App bar={<SurfaceBar fleet={fleet} />} />;
}

function stateLabel(s: NodeState): string {
  switch (s.state) {
    case "connected":
      return s.conn.route.kind === "relay" ? "via relay" : "direct";
    case "connecting":
      return "connecting…";
    case "offline":
      return "offline";
    default:
      return "";
  }
}

function SurfaceBar({ fleet }: { fleet: Fleet }) {
  useFleet(fleet);
  const { state, node, select, unpair, forget } = useSurface();
  const [error, setError] = useState<string>();
  const [busy, setBusy] = useState(false);
  const current = fleet.state(node);

  async function doUnpair() {
    if (!window.confirm("Unpair this device from the network? You'll need a new pairing code to use it again.")) return;
    setBusy(true);
    try {
      await unpair();
    } catch (err) {
      setError(`Couldn't reach the network to unpair: ${err instanceof Error ? err.message : String(err)}`);
    } finally {
      setBusy(false);
    }
  }

  async function doForget() {
    if (!window.confirm("Forget the network on this device only? The nodes will still list it until you remove it there.")) return;
    await forget();
  }

  return (
    <div className="surface-bar">
      <label className="surface-node">
        <span className={current.state === "offline" ? "dot dot-down" : current.state === "connected" ? "dot" : "dot dot-idle"} />
        <select value={node} onChange={(e) => select(e.target.value)} aria-label="Node">
          {fleet.nodes.map((n) => (
            <option key={n.nodeId} value={n.nodeId}>
              {n.nodeName || n.nodeId.slice(0, 11)}
            </option>
          ))}
        </select>
        <span className="muted small">{stateLabel(current)}</span>
      </label>
      {state.phase === "ready" && state.deviceName && <span className="muted small">this device: {state.deviceName}</span>}
      <button type="button" className="secondary small" disabled={busy} onClick={() => void doUnpair()}>
        Unpair
      </button>
      {error && (
        <span className="error">
          {error}{" "}
          <button type="button" className="link" onClick={() => void doForget()}>
            Forget it here anyway
          </button>
        </span>
      )}
    </div>
  );
}
