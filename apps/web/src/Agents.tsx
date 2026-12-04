// Agents: the network's specialists (permanent agents you @mention) and the general
// agent on each machine. Pick one to edit it or send it work.

import type { Member, Specialist } from "@teletype/proto";
import type { Directory } from "./Inbox.tsx";
import { SpecialistPanel } from "./SpecialistPanel.tsx";
import { Avatar, Icon, initials } from "./ui.tsx";

/** selected: a specialist ID, "new", "node:<nodeId>", or nothing. */
export function Agents({
  dir,
  selected,
  onSelect,
  onSend,
  onChanged,
}: {
  dir: Directory;
  selected?: string;
  onSelect: (id?: string) => void;
  onSend: (to: string) => void;
  onChanged: () => void;
}) {
  const spec = selected && selected !== "new" && !selected.startsWith("node:") ? dir.specialists.find((s) => s.id === selected) : undefined;
  const member = selected?.startsWith("node:") ? dir.members.find((m) => m.nodeId === selected.slice(5)) : undefined;
  const pane = selected ? "detail" : "list";

  return (
    <div className="split" data-pane={pane}>
      <section className="pane-list">
        <div className="list-head top">
          <h2>Agents</h2>
          <button type="button" className="ghost small" onClick={() => onSelect("new")}>
            <Icon name="plus" />
            New specialist
          </button>
        </div>
        <div className="list-scroll">
          <div className="grp">Specialists</div>
          {dir.specialists.length === 0 && <p className="list-empty">None yet. A specialist is a permanent agent with its own instructions, tools and memory.</p>}
          {dir.specialists.map((s) => (
            <SpecialistRow key={s.id} s={s} selected={s.id === selected} onOpen={() => onSelect(s.id)} />
          ))}
          <div className="grp">General agents</div>
          {dir.members.map((m) => (
            <MemberRow key={m.nodeId} m={m} selected={`node:${m.nodeId}` === selected} onOpen={() => onSelect(`node:${m.nodeId}`)} />
          ))}
        </div>
      </section>
      <section className="pane-detail">
        {selected === "new" || spec ? (
          <SpecialistPanel
            key={spec?.id ?? "new"}
            existing={spec}
            onSaved={(s) => {
              onChanged();
              onSelect(s.id);
            }}
            onDeleted={() => {
              onChanged();
              onSelect(undefined);
            }}
            onSend={onSend}
            onBack={() => onSelect(undefined)}
          />
        ) : member ? (
          <GeneralView m={member} onSend={onSend} onBack={() => onSelect(undefined)} />
        ) : (
          <div className="blank">
            <p>
              Specialists are permanent agents you address as <code>@id</code>, with their own instructions, tools, permissions and memory. Every machine
              also has a general agent.
            </p>
            <button type="button" className="pri" onClick={() => onSelect("new")}>
              <Icon name="plus" />
              New specialist
            </button>
          </div>
        )}
      </section>
    </div>
  );
}

function where(s: Specialist): string {
  if (s.runsHere) return s.runsOn.length > 1 ? `here, ${s.runsOn.length - 1} more` : "here";
  return s.runsOn[0] ?? "nowhere";
}

function SpecialistRow({ s, selected, onOpen }: { s: Specialist; selected: boolean; onOpen: () => void }) {
  return (
    <button type="button" className={"item" + (selected ? " sel" : "")} onClick={onOpen}>
      <Avatar text={initials(s.id)} online={s.runsHere || s.runsOn.length > 0} />
      <span className="who">{s.name || s.model || "specialist"}</span>
      <span className="t">{where(s)}</span>
      <span className="s">@{s.id}</span>
      <span className="m">{s.description || (s.runsOn.length ? "" : s.placementNote)}</span>
    </button>
  );
}

function MemberRow({ m, selected, onOpen }: { m: Member; selected: boolean; onOpen: () => void }) {
  const on = m.isSelf || !!m.status?.online;
  return (
    <button type="button" className={"item" + (selected ? " sel" : "")} onClick={onOpen}>
      <Avatar text="G" online={on} />
      <span className="who">{m.isSelf ? "this machine" : on ? "online" : "offline"}</span>
      <span className="t" />
      <span className="s">General on {m.name}</span>
      <span className="m">Any task, with {m.name}'s files and tools.</span>
    </button>
  );
}

function GeneralView({ m, onSend, onBack }: { m: Member; onSend: (to: string) => void; onBack: () => void }) {
  const on = m.isSelf || !!m.status?.online;
  return (
    <div className="detail">
      <header className="pane-head">
        <button type="button" className="ghost icon-only back" onClick={onBack} aria-label="Back to the list">
          <Icon name="back" />
        </button>
        <Avatar text="G" size="xl" online={on} />
        <div className="pane-title">
          <h1>General on {m.name}</h1>
          <p className="sub">{m.isSelf ? "This machine" : on ? "Online" : "Offline right now"}</p>
        </div>
        <div className="tools">
          <button type="button" className="pri" onClick={() => onSend(m.isSelf ? "general" : m.name)}>
            Send work
          </button>
        </div>
      </header>
      <div className="pane-body">
        <div className="prose">
          <p>
            The general agent takes any task on {m.name}, with the machine's own files, shell and harnesses, under its node's permission policy. It can look up
            the shared knowledge base and runbooks as it works.
          </p>
          {m.capabilities.length > 0 && (
            <p>
              Offers:{" "}
              {m.capabilities.map((c) => (
                <span key={c} className="tag">
                  {c}
                </span>
              ))}
            </p>
          )}
        </div>
      </div>
    </div>
  );
}
