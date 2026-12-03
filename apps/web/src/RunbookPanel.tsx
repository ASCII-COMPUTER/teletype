import { useCallback, useEffect, useState } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { Runbook } from "@teletype/proto";
import { agentClient } from "./api.ts";

function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : String(err);
}

function updated(r: Runbook): string {
  return r.updatedAt ? new Date(Number(r.updatedAt.seconds) * 1000).toLocaleString() : "";
}

function List({ title, items }: { title: string; items: readonly string[] }) {
  if (items.length === 0) return null;
  return (
    <>
      <h3>{title}</h3>
      <ul>
        {items.map((it, i) => (
          <li key={i}>{it}</li>
        ))}
      </ul>
    </>
  );
}

// RunbookPanel lists the network's runbooks: procedures nodes distilled from sessions.
export function RunbookPanel() {
  const [query, setQuery] = useState("");
  const [runbooks, setRunbooks] = useState<Runbook[]>([]);
  const [selected, setSelected] = useState<string>();
  const [error, setError] = useState<string>();

  const load = useCallback(async (q: string) => {
    try {
      const res = await agentClient.listRunbooks({ query: q });
      setRunbooks(res.runbooks);
      setError(undefined);
    } catch (err) {
      setError(errorText(err));
    }
  }, []);

  useEffect(() => {
    const timer = setTimeout(() => void load(query), 200);
    return () => clearTimeout(timer);
  }, [load, query]);

  const current = runbooks.find((r) => r.id === selected) ?? runbooks[0];

  async function remove(r: Runbook) {
    if (!confirm(`Delete the runbook "${r.title}" on every node?`)) return;
    try {
      await agentClient.deleteRunbook({ id: r.id });
      setSelected(undefined);
      await load(query);
    } catch (err) {
      setError(errorText(err));
    }
  }

  return (
    <main className="grid">
      <section className="panel">
        <h2>Runbooks</h2>
        <p className="muted">
          Procedures distilled from sessions that changed something, shared with every node. Agents look them up before
          doing the same job again.
        </p>
        <input
          type="search"
          placeholder="Search runbooks…"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          aria-label="Search runbooks"
        />
        {error && <p className="error">{error}</p>}
        {runbooks.length === 0 ? (
          <p className="muted">{query ? "No runbooks match." : "No runbooks yet."}</p>
        ) : (
          <ul className="runbook-list">
            {runbooks.map((r) => (
              <li key={r.id}>
                <button
                  type="button"
                  className={current?.id === r.id ? "session active" : "session"}
                  onClick={() => setSelected(r.id)}
                >
                  <span className="session-title">{r.title}</span>
                  <span className="session-meta">
                    {r.id} · {r.sourceNodeName || "unknown node"} · {updated(r)}
                  </span>
                </button>
              </li>
            ))}
          </ul>
        )}
      </section>

      <section className="panel runbook">
        {current ? (
          <>
            <h2>{current.title}</h2>
            <p className="muted">
              <code>{current.id}</code> · distilled on {current.sourceNodeName || "?"}
              {current.sourceSpecialist && ` by @${current.sourceSpecialist}`} from session{" "}
              <code>{current.sourceSession}</code> · {updated(current)}
            </p>
            {current.appliesTo.length > 0 && (
              <p>
                {current.appliesTo.map((t) => (
                  <span key={t} className="tag">
                    {t}
                  </span>
                ))}
              </p>
            )}
            {current.summary && <p>{current.summary}</p>}
            <List title="Prerequisites" items={current.prerequisites} />
            <h3>Steps</h3>
            <ol className="steps">
              {current.steps.map((s, i) => (
                <li key={i}>
                  {s.do}
                  {s.on && <span className="muted"> (on {s.on})</span>}
                  {s.run && <pre>{s.run}</pre>}
                </li>
              ))}
            </ol>
            <List title="Verify" items={current.verify} />
            <List title="Notes" items={current.notes} />
            <div className="actions">
              <button type="button" className="secondary danger" onClick={() => void remove(current)}>
                Delete
              </button>
            </div>
          </>
        ) : (
          <p className="muted">Select a runbook.</p>
        )}
      </section>
    </main>
  );
}
