import { useState, type FormEvent } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { GetNetworkResponse, Member } from "@teletype/proto";
import { networkClient, shortId } from "./api.ts";
import { Backups } from "./Backups.tsx";
import { RelayPlan } from "./RelayPlan.tsx";

function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : String(err);
}

function memberStatus(m: Member): { label: string; className: string } {
  if (m.isSelf) return { label: "this node", className: "dot" };
  if (m.status?.online) return { label: "online", className: "dot" };
  if (m.status?.lastError) return { label: "unreachable", className: "dot dot-down" };
  return { label: "unknown", className: "dot dot-idle" };
}

export function NetworkPanel({ network, onChange }: { network?: GetNetworkResponse; onChange: () => Promise<void> }) {
  const [invite, setInvite] = useState<{ code: string; expires: Date }>();
  const [joinCode, setJoinCode] = useState("");
  const [busy, setBusy] = useState<"invite" | "join" | "sync">();
  const [message, setMessage] = useState<{ text: string; error?: boolean }>();
  const [copied, setCopied] = useState(false);

  async function run(kind: "invite" | "join" | "sync", fn: () => Promise<string | void>) {
    setBusy(kind);
    setMessage(undefined);
    try {
      const text = await fn();
      if (text) setMessage({ text });
      await onChange();
    } catch (err) {
      setMessage({ text: errorText(err), error: true });
    } finally {
      setBusy(undefined);
    }
  }

  const createInvite = () =>
    run("invite", async () => {
      const res = await networkClient.createInvite({});
      setCopied(false);
      setInvite({ code: res.code, expires: new Date(Number(res.expiresAt?.seconds ?? 0n) * 1000) });
    });

  const join = (ev: FormEvent) => {
    ev.preventDefault();
    void run("join", async () => {
      const res = await networkClient.joinNetwork({ code: joinCode.trim() });
      setJoinCode("");
      return `Joined network ${res.networkId.slice(0, 8)}…`;
    });
  };

  const syncNow = () =>
    run("sync", async () => {
      const res = await networkClient.syncNow({});
      return res.errors.length
        ? `Synced ${res.ingested} entries, ${res.errors.length} peer(s) unreachable`
        : `Synced ${res.ingested} new entries`;
    });

  async function copy() {
    if (!invite) return;
    try {
      await navigator.clipboard.writeText(`teletype join ${invite.code}`);
      setCopied(true);
    } catch {
      setCopied(false);
    }
  }

  const inNetwork = Boolean(network?.networkId);
  const alone = (network?.members.length ?? 0) <= 1;

  return (
    <>
      <h2>Network</h2>
      {!network ? (
        <p className="muted">—</p>
      ) : !inNetwork ? (
        <p className="muted">Not in a network yet. Create an invite to start one, or join another node.</p>
      ) : (
        <>
          <p className="muted">
            <code title={network.networkId}>{network.networkId.slice(0, 12)}…</code> · {network.members.length} node(s)
          </p>
          {network.relayUrl && (
            <p className="muted" title={network.relayError || network.relayUrl}>
              Relay {relayHost(network.relayUrl)} ·{" "}
              {network.relayConnected ? "connected" : network.relayError ? "disconnected" : "connecting…"}
            </p>
          )}
          {network.relayUrl && <RelayPlan relayUrl={network.relayUrl} />}
          {network.relayUrl && <Backups relayUrl={network.relayUrl} />}
          <ul className="members">
            {network.members.map((m) => {
              const st = memberStatus(m);
              return (
                <li key={m.nodeId} title={m.status?.lastError || m.nodeId}>
                  <span className={st.className} />
                  <span className="member-name">{m.name || shortId(m.nodeId)}</span>
                  {m.isFounder && <span className="tag">founder</span>}
                  <span className="seq">{m.isSelf ? st.label : m.status?.online ? routeLabel(m.status.addr) : st.label}</span>
                </li>
              );
            })}
          </ul>
        </>
      )}

      <div className="actions">
        <button type="button" onClick={createInvite} disabled={busy !== undefined}>
          {busy === "invite" ? "Creating…" : "Create invite"}
        </button>
        {inNetwork && !alone && (
          <button type="button" className="secondary" onClick={syncNow} disabled={busy !== undefined}>
            {busy === "sync" ? "Syncing…" : "Sync now"}
          </button>
        )}
      </div>

      {invite && (
        <div className="invite">
          <p className="muted">
            Single use, expires {invite.expires.toLocaleTimeString()}. On the other machine, run:
          </p>
          <pre>teletype join {invite.code}</pre>
          <button type="button" className="secondary" onClick={copy}>
            {copied ? "Copied" : "Copy command"}
          </button>
        </div>
      )}

      {(!inNetwork || alone) && (
        <form className="join" onSubmit={join}>
          <label>
            Join with an invite code
            <input value={joinCode} onChange={(e) => setJoinCode(e.target.value)} placeholder="tt-invite-…" spellCheck={false} />
          </label>
          <button type="submit" className="secondary" disabled={busy !== undefined || !joinCode.trim()}>
            {busy === "join" ? "Joining…" : "Join"}
          </button>
        </form>
      )}

      {message && <p className={message.error ? "error" : "muted"}>{message.text}</p>}
    </>
  );
}

function relayHost(url: string): string {
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
}

// Peer addresses are "host:port" for direct routes and "relay:<url>" when relayed.
function routeLabel(addr: string): string {
  return addr.startsWith("relay:") ? `via relay ${relayHost(addr.slice("relay:".length))}` : addr;
}
