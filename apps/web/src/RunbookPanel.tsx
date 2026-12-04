import { useCallback, useEffect, useState } from "react";
import type { Runbook } from "@teletype/proto";
import { agentClient } from "./api.ts";
import { Icon, ago, errorText, tsDate } from "./ui.tsx";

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

// RunbookPanel lists the network's runbooks: procedures nodes distilled from work that changed something.
export function RunbookPanel() {
  const [query, setQuery] = useState("");
  const [runbooks, setRunbooks] = useState<Runbook[]>([]);
  const [selected, setSelected] = useState<string>();
  const [loaded, setLoaded] = useState(false);
  const [error, setError] = useState<string>();

  const load = useCallback(async (q: string) => {
    try {
      const res = await agentClient.listRunbooks({ query: q });
      setRunbooks(res.runbooks);
      setError(undefined);
      setLoaded(true);
    } catch (err) {
      setError(errorText(err));
    }
  }, []);

  useEffect(() => {
    const timer = setTimeout(() => void load(query), 200);
    return () => clearTimeout(timer);
  }, [load, query]);

  const current = runbooks.find((r) => r.id === selected);

  async function remove(r: Runbook) {
    if (!confirm(`Delete the runbook "${r.title}" on every machine?`)) return;
    try {
      await agentClient.deleteRunbook({ id: r.id });
      setSelected(undefined);
      await load(query);
    } catch (err) {
      setError(errorText(err));
    }
  }

  return (
    <div className="split" data-pane={current ? "detail" : "list"}>
      <section className="pane-list">
        <label className="search">
          <Icon name="search" />
          <input type="search" placeholder="Search runbooks" value={query} onChange={(e) => setQuery(e.target.value)} aria-label="Search runbooks" />
        </label>
        <div className="list-head">
          <h2>Runbooks</h2>
          {runbooks.length > 0 && <span>{runbooks.length}</span>}
        </div>
        {error && <p className="error pad">{error}</p>}
        <div className="list-scroll">
          {loaded && runbooks.length === 0 && (
            <p className="list-empty">{query ? "No runbooks match." : "No runbooks yet. Agents save one when their work changed something worth repeating."}</p>
          )}
          {runbooks.map((r) => (
            <button key={r.id} type="button" className={"item plain" + (current?.id === r.id ? " sel" : "")} onClick={() => setSelected(r.id)}>
              <span className="who">
                {r.sourceNodeName || "unknown machine"}
                {r.sourceSpecialist && ` · @${r.sourceSpecialist}`}
              </span>
              <span className="t">{ago(tsDate(r.updatedAt))}</span>
              <span className="s">{r.title}</span>
              <span className="m">{r.summary}</span>
            </button>
          ))}
        </div>
      </section>

      <section className="pane-detail">
        {current ? (
          <div className="detail">
            <header className="pane-head">
              <button type="button" className="ghost icon-only back" onClick={() => setSelected(undefined)} aria-label="Back to the list">
                <Icon name="back" />
              </button>
              <div className="pane-title">
                <h1>{current.title}</h1>
                <div className="chips">
                  <span className="chip">
                    <code>{current.id}</code>
                  </span>
                  <span className="chip">from {current.sourceNodeName || "?"}</span>
                  {current.sourceSpecialist && <span className="chip">by @{current.sourceSpecialist}</span>}
                  {current.appliesTo.map((t) => (
                    <span key={t} className="chip">
                      {t}
                    </span>
                  ))}
                </div>
              </div>
              <div className="tools">
                <button type="button" className="ghost danger" onClick={() => void remove(current)}>
                  Delete
                </button>
              </div>
            </header>
            <div className="pane-body">
              <div className="prose runbook">
                {current.summary && <p className="lead">{current.summary}</p>}
                <List title="Prerequisites" items={current.prerequisites} />
                <h3>Steps</h3>
                <ol className="rb-steps">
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
              </div>
            </div>
          </div>
        ) : (
          <div className="blank">
            <p>Procedures distilled from work that changed something, shared with every machine. Agents look them up before doing the same job again.</p>
          </div>
        )}
      </section>
    </div>
  );
}
