import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { Entry, GetNetworkResponse, GetStatusResponse, NodeInfo } from "@teletype/proto";
import { decodePayload, encodePayload, hlcToDate, kbClient, networkClient, nodeClient, shortId } from "./api.ts";
import { DevicesPanel } from "./DevicesPanel.tsx";
import { HarnessPanel } from "./HarnessPanel.tsx";
import { NetworkPanel } from "./NetworkPanel.tsx";
import { ChatPanel } from "./ChatPanel.tsx";
import { RunbookPanel } from "./RunbookPanel.tsx";

const POLL_MS = 3000;

type View = "chat" | "runbooks" | "node";

function initialView(): View {
  const h = window.location.hash.slice(1);
  return h === "node" || h === "runbooks" ? h : "chat";
}

function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : String(err);
}

/** bar: shown above the UI, e.g. the desktop app's node picker. */
export function App({ bar }: { bar?: ReactNode } = {}) {
  const [node, setNode] = useState<NodeInfo>();
  const [status, setStatus] = useState<GetStatusResponse>();
  const [entries, setEntries] = useState<Entry[]>([]);
  const [network, setNetwork] = useState<GetNetworkResponse>();
  const [error, setError] = useState<string>();
  const [view, setView] = useState<View>(initialView);

  function show(v: View) {
    setView(v);
    history.replaceState(null, "", v === "chat" ? window.location.pathname : "#" + v);
  }

  const refresh = useCallback(async () => {
    try {
      const [info, st, list, net] = await Promise.all([
        nodeClient.getNodeInfo({}),
        kbClient.getStatus({}),
        kbClient.list({ limit: 50 }),
        networkClient.getNetwork({}),
      ]);
      setNode(info.node);
      setNetwork(net);
      setStatus(st);
      setEntries(list.entries);
      setError(undefined);
    } catch (err) {
      setError(`Can't reach the runtime: ${errorText(err)}`);
    }
  }, []);

  // Links such as "#runbooks" switch views.
  useEffect(() => {
    const onHash = () => setView(initialView());
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);

  useEffect(() => {
    void refresh();
    const timer = setInterval(() => void refresh(), POLL_MS);
    return () => clearInterval(timer);
  }, [refresh]);

  return (
    <div className="shell">
      {bar}
      <header className="topbar">
        <div className="brand">
          <img src="/icon.svg" alt="" width={24} height={24} />
          <span>TELETYPE</span>
        </div>
        <nav className="tabs">
          <button type="button" className={view === "chat" ? "tab active" : "tab"} onClick={() => show("chat")}>
            Chat
          </button>
          <button type="button" className={view === "runbooks" ? "tab active" : "tab"} onClick={() => show("runbooks")}>
            Runbooks
          </button>
          <button type="button" className={view === "node" ? "tab active" : "tab"} onClick={() => show("node")}>
            Node
          </button>
        </nav>
        {node && (
          <div className="node-chip" title={node.nodeId}>
            <span className={error ? "dot dot-down" : "dot"} />
            {node.name} · <code>{shortId(node.nodeId)}</code>
          </div>
        )}
      </header>

      {error && <div className="banner">{error}</div>}

      {view === "chat" ? (
        <ChatPanel />
      ) : view === "runbooks" ? (
        <RunbookPanel />
      ) : (
      <main className="grid">
        <section className="panel">
          <h2>Node</h2>
          {node ? (
            <dl className="facts">
              <dt>ID</dt>
              <dd><code className="wrap">{node.nodeId}</code></dd>
              <dt>Name</dt>
              <dd>{node.name}</dd>
              <dt>Version</dt>
              <dd>{node.version} · {node.os}/{node.arch}</dd>
              <dt>Runs</dt>
              <dd>{node.service ? "in the background (service)" : <>in a terminal · <code>teletype service install</code> keeps it running</>}</dd>
              {node.updateAvailable && (
                <>
                  <dt>Update</dt>
                  <dd className="update-note">
                    {node.updateAvailable} is out ·{" "}
                    {node.service ? "this node installs it by itself shortly" : <>run <code>teletype update</code></>}
                  </dd>
                </>
              )}
              <dt>Up since</dt>
              <dd>{node.startedAt ? new Date(Number(node.startedAt.seconds) * 1000).toLocaleString() : "—"}</dd>
            </dl>
          ) : (
            <p className="muted">Connecting…</p>
          )}

          <NetworkPanel network={network} onChange={refresh} />

          <DevicesPanel />

          <HarnessPanel />

          <h2>Knowledge base</h2>
          {status ? (
            <>
              <p className="muted">{status.totalEntries.toString()} entries across {Object.keys(status.versionVector).length} log(s)</p>
              <ul className="logs">
                {Object.entries(status.versionVector).map(([author, seq]) => (
                  <li key={author}>
                    <code title={author}>{shortId(author)}</code>
                    {author === node?.nodeId && <span className="tag">this node</span>}
                    <span className="seq">@{seq.toString()}</span>
                  </li>
                ))}
              </ul>
            </>
          ) : (
            <p className="muted">—</p>
          )}

          <AppendForm onAppended={refresh} />
        </section>

        <section className="panel">
          <h2>Recent entries</h2>
          {entries.length === 0 ? (
            <p className="muted">No entries yet. Add one to start the knowledge base.</p>
          ) : (
            <ol className="entries">
              {entries.map((e) => (
                <li key={`${e.author}/${e.seq}`}>
                  <div className="entry-head">
                    <span className="kind">{e.kind}</span>
                    <span className="muted">
                      <code title={e.author}>{shortId(e.author)}</code> #{e.seq.toString()} · {hlcToDate(e.hlc).toLocaleString()}
                    </span>
                  </div>
                  {e.payload.length > 0 && <pre>{decodePayload(e.payload)}</pre>}
                </li>
              ))}
            </ol>
          )}
        </section>
      </main>
      )}
    </div>
  );
}

function AppendForm({ onAppended }: { onAppended: () => Promise<void> }) {
  const [kind, setKind] = useState("note");
  const [payload, setPayload] = useState('{\n  "text": "hello from the web UI"\n}');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  async function submit(ev: FormEvent) {
    ev.preventDefault();
    if (payload.trim()) {
      try {
        JSON.parse(payload);
      } catch {
        setError("Payload must be valid JSON.");
        return;
      }
    }
    setBusy(true);
    try {
      await kbClient.append({ kind: kind.trim(), payload: encodePayload(payload.trim()) });
      setError(undefined);
      await onAppended();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="append" onSubmit={submit}>
      <h3>Add entry</h3>
      <label>
        Kind
        <input value={kind} onChange={(e) => setKind(e.target.value)} placeholder="service.deployed" required />
      </label>
      <label>
        Payload (JSON)
        <textarea value={payload} onChange={(e) => setPayload(e.target.value)} rows={5} spellCheck={false} />
      </label>
      {error && <p className="error">{error}</p>}
      <button type="submit" disabled={busy}>{busy ? "Appending…" : "Append"}</button>
    </form>
  );
}
