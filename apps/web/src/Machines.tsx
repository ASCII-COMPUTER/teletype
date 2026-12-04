// Machines: this node, the network it belongs to, paired devices, harnesses and the
// shared knowledge base.

import { useCallback, useEffect, useState, type FormEvent } from "react";
import type { Entry, GetNetworkResponse, GetStatusResponse, NodeInfo } from "@teletype/proto";
import { decodePayload, encodePayload, hlcToDate, kbClient, shortId } from "./api.ts";
import { DevicesPanel } from "./DevicesPanel.tsx";
import { HarnessPanel } from "./HarnessPanel.tsx";
import { NetworkPanel } from "./NetworkPanel.tsx";
import { errorText } from "./ui.tsx";

const POLL_MS = 5000;

export function Machines({ node, network, onChange }: { node?: NodeInfo; network?: GetNetworkResponse; onChange: () => Promise<void> }) {
  const [status, setStatus] = useState<GetStatusResponse>();
  const [entries, setEntries] = useState<Entry[]>([]);

  const loadKB = useCallback(async () => {
    try {
      const [st, list] = await Promise.all([kbClient.getStatus({}), kbClient.list({ limit: 50 })]);
      setStatus(st);
      setEntries(list.entries);
    } catch {
      // The app shows when the runtime is unreachable.
    }
  }, []);

  useEffect(() => {
    void loadKB();
    const t = setInterval(() => void loadKB(), POLL_MS);
    return () => clearInterval(t);
  }, [loadKB]);

  const members = network?.members ?? [];
  const up = members.filter((m) => m.isSelf || m.status?.online).length;

  return (
    <div className="page">
      <header className="page-head">
        <h1>Machines</h1>
        <p className="sub">
          {members.length > 1 ? `${members.length} machines in the network, ${up} online` : "This machine. Invite another to start a network."}
        </p>
      </header>
      <div className="cards">
        <section className="card">
          <h2>This machine</h2>
          {node ? (
            <dl className="facts">
              <dt>Name</dt>
              <dd>{node.name}</dd>
              <dt>ID</dt>
              <dd>
                <code className="wrap">{node.nodeId}</code>
              </dd>
              <dt>Version</dt>
              <dd>
                {node.version} · {node.os}/{node.arch}
              </dd>
              <dt>Runs</dt>
              <dd>
                {node.service ? (
                  "in the background (service)"
                ) : (
                  <>
                    in a terminal · <code>teletype service install</code> keeps it running
                  </>
                )}
              </dd>
              {node.updateAvailable && (
                <>
                  <dt>Update</dt>
                  <dd className="update-note">
                    {node.updateAvailable} is out ·{" "}
                    {node.service ? (
                      "this machine installs it by itself shortly"
                    ) : (
                      <>
                        run <code>teletype update</code>
                      </>
                    )}
                  </dd>
                </>
              )}
              <dt>Up since</dt>
              <dd>{node.startedAt ? new Date(Number(node.startedAt.seconds) * 1000).toLocaleString() : "—"}</dd>
            </dl>
          ) : (
            <p className="muted">Connecting…</p>
          )}
        </section>

        <section className="card">
          <NetworkPanel network={network} onChange={onChange} />
        </section>

        <section className="card">
          <DevicesPanel />
        </section>

        <section className="card">
          <HarnessPanel />
        </section>

        <section className="card">
          <h2>Knowledge base</h2>
          {status ? (
            <>
              <p className="muted">
                {status.totalEntries.toString()} entries across {Object.keys(status.versionVector).length} log(s)
              </p>
              <ul className="logs">
                {Object.entries(status.versionVector).map(([author, seq]) => (
                  <li key={author}>
                    <code title={author}>{shortId(author)}</code>
                    {author === node?.nodeId && <span className="tag">this machine</span>}
                    <span className="seq">@{seq.toString()}</span>
                  </li>
                ))}
              </ul>
            </>
          ) : (
            <p className="muted">—</p>
          )}
          <AppendForm onAppended={loadKB} />
        </section>

        <section className="card">
          <h2>Recent entries</h2>
          {entries.length === 0 ? (
            <p className="muted">No entries yet.</p>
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
      </div>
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
    <details className="append">
      <summary>Add an entry</summary>
      <form onSubmit={submit}>
        <label>
          Kind
          <input value={kind} onChange={(e) => setKind(e.target.value)} placeholder="service.deployed" required />
        </label>
        <label>
          Payload (JSON)
          <textarea value={payload} onChange={(e) => setPayload(e.target.value)} rows={5} spellCheck={false} />
        </label>
        {error && <p className="error">{error}</p>}
        <button type="submit" className="ghost" disabled={busy}>
          {busy ? "Appending…" : "Append"}
        </button>
      </form>
    </details>
  );
}
