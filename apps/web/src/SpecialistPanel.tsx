import { useEffect, useState, type FormEvent } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { Memory, Specialist } from "@teletype/proto";
import { agentClient } from "./api.ts";

function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : String(err);
}

const list = (s: string) =>
  s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);
const join = (xs: readonly string[] | undefined) => (xs ?? []).join(", ");

type Draft = {
  id: string;
  name: string;
  description: string;
  instructions: string;
  model: string;
  tools: string;
  requires: string;
  node: string;
  ask: string;
  deny: string;
};

function draftOf(s?: Specialist): Draft {
  return {
    id: s?.id ?? "",
    name: s?.name ?? "",
    description: s?.description ?? "",
    instructions: s?.instructions ?? "",
    model: s?.model ?? "",
    tools: join(s?.tools),
    requires: join(s?.requires),
    node: s?.node ?? "",
    ask: join(s?.policy?.ask),
    deny: join(s?.policy?.deny),
  };
}

// SpecialistPanel edits one specialist (or creates one when existing is undefined).
export function SpecialistPanel({
  existing,
  onSaved,
  onDeleted,
  onChat,
}: {
  existing?: Specialist;
  onSaved: (s: Specialist) => void;
  onDeleted: () => void;
  onChat: (id: string) => void;
}) {
  const [draft, setDraft] = useState<Draft>(() => draftOf(existing));
  const [memories, setMemories] = useState<Memory[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const [saved, setSaved] = useState(false);

  useEffect(() => {
    if (!existing) return;
    agentClient
      .listMemories({ specialist: existing.id, limit: 50 })
      .then((res) => setMemories(res.memories))
      .catch(() => setMemories([]));
  }, [existing]);

  const set = (k: keyof Draft) => (e: { target: { value: string } }) => {
    setDraft((d) => ({ ...d, [k]: e.target.value }));
    setSaved(false);
  };

  async function save(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    try {
      const res = await agentClient.putSpecialist({
        specialist: {
          id: draft.id.trim(),
          name: draft.name.trim(),
          description: draft.description.trim(),
          instructions: draft.instructions,
          model: draft.model.trim(),
          tools: list(draft.tools),
          requires: list(draft.requires),
          node: draft.node.trim(),
          policy: { allow: existing?.policy?.allow ?? [], ask: list(draft.ask), deny: list(draft.deny) },
        },
      });
      setError(undefined);
      setSaved(true);
      if (res.specialist) onSaved(res.specialist);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  async function remove() {
    if (!existing || !window.confirm(`Delete @${existing.id}? Its sessions stay readable but can't continue.`)) return;
    try {
      await agentClient.deleteSpecialist({ id: existing.id });
      onDeleted();
    } catch (err) {
      setError(errorText(err));
    }
  }

  return (
    <div className="spec">
      <header className="chat-head">
        <div className="chat-title">{existing ? `@${existing.id}` : "New specialist"}</div>
        <div className="muted chat-sub">
          {existing
            ? existing.runsHere
              ? `Can run on: ${existing.runsOn.join(", ")}`
              : `Can't run here (${existing.placementNote})${existing.runsOn.length ? `; can run on ${existing.runsOn.join(", ")}` : ""}`
            : "A permanent agent with its own instructions, tools, permissions and memory, shared by all your nodes."}
        </div>
      </header>
      <form className="spec-form" onSubmit={save}>
        <div className="spec-row">
          <label>
            ID (address it as @id)
            <input value={draft.id} onChange={set("id")} disabled={!!existing} placeholder="netadmin" required spellCheck={false} />
          </label>
          <label>
            Name
            <input value={draft.name} onChange={set("name")} placeholder="Net Admin" />
          </label>
        </div>
        <label>
          What it's for (used to route requests)
          <input value={draft.description} onChange={set("description")} placeholder="Home server, VPN and network" />
        </label>
        <label>
          Instructions
          <textarea
            value={draft.instructions}
            onChange={set("instructions")}
            rows={8}
            placeholder="You manage my infrastructure. Prefer docker compose…"
          />
        </label>
        <div className="spec-row">
          <label>
            Model (blank: node default)
            <input value={draft.model} onChange={set("model")} placeholder="ollama:qwen3 or claude-code" spellCheck={false} />
          </label>
          <label>
            Pin to node (ID or name)
            <input value={draft.node} onChange={set("node")} placeholder="any node" spellCheck={false} />
          </label>
        </div>
        <div className="spec-row">
          <label>
            Tools (blank: all)
            <input value={draft.tools} onChange={set("tools")} placeholder="shell, fs_*, kb_*" spellCheck={false} />
          </label>
          <label>
            Requires capabilities
            <input value={draft.requires} onChange={set("requires")} placeholder="docker, os:linux" spellCheck={false} />
          </label>
        </div>
        <div className="spec-row">
          <label>
            Always ask before
            <input value={draft.ask} onChange={set("ask")} placeholder="kb_record" spellCheck={false} />
          </label>
          <label>
            Never allow
            <input value={draft.deny} onChange={set("deny")} placeholder="fs_write" spellCheck={false} />
          </label>
        </div>
        <p className="muted hint">
          A specialist's permissions can only be stricter than the node's own policy, never looser.
        </p>
        {error && <p className="error">{error}</p>}
        <div className="actions">
          <button type="submit" disabled={busy}>
            {busy ? "Saving…" : saved ? "Saved" : "Save"}
          </button>
          {existing && (
            <>
              <button type="button" className="secondary" disabled={!existing.runsHere} onClick={() => onChat(existing.id)}>
                Chat with @{existing.id}
              </button>
              <button type="button" className="secondary danger" onClick={() => void remove()}>
                Delete
              </button>
            </>
          )}
        </div>
      </form>
      {existing && (
        <section className="memories">
          <h2>Memory</h2>
          {memories.length === 0 ? (
            <p className="muted">Nothing remembered yet. The specialist saves notes with memory_save.</p>
          ) : (
            <ul>
              {memories.map((m, i) => (
                <li key={i}>
                  <span className="muted">{m.time ? new Date(Number(m.time.seconds) * 1000).toLocaleDateString() : ""}</span> {m.text}
                </li>
              ))}
            </ul>
          )}
        </section>
      )}
    </div>
  );
}
