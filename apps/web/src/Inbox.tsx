// The inbox: work is addressed to agents as threads, and their replies come back here.
// Threads live in the shared knowledge base; each thread's work runs in an agent session
// (on any node), which the thread view follows live.

import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from "react";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  Box,
  EventKind,
  SessionStatus,
  type BoxCounts,
  type GetThreadResponse,
  type Member,
  type Session,
  type SessionEvent,
  type Specialist,
  type Thread,
  type ThreadMessage,
} from "@teletype/proto";
import { agentClient, threadClient } from "./api.ts";
import { isSurface } from "./surface/host.ts";
import {
  ApprovalCard,
  Avatar,
  Composer,
  EventView,
  Icon,
  Menu,
  ToolCard,
  ago,
  clock,
  duration,
  errorText,
  initials,
  isPending,
  pendingCalls,
  timeline,
  tsDate,
} from "./ui.tsx";

const POLL_MS = 3000;

export type Folder = "inbox" | "working" | "board" | "done";

/** The boxes. What needs you (approvals, failures) is at the top of the Inbox, not a box of its own. */
export const FOLDERS: { id: Folder; label: string; icon: "inbox" | "working" | "board" | "done" }[] = [
  { id: "inbox", label: "Inbox", icon: "inbox" },
  { id: "working", label: "Working", icon: "working" },
  { id: "board", label: "Board", icon: "board" },
  { id: "done", label: "Done", icon: "done" },
];

/** How long a board pick stays on the Board, under Picked. */
const PICKED_MS = 2 * 24 * 3600 * 1000;

/** Who can be sent work: the network's specialists, and the general agent on each machine. */
export type Directory = { specialists: Specialist[]; members: Member[] };

const FROM = isSurface() ? "desktop" : "web";

/** online says whether a machine (by name) is reachable now. */
export function online(dir: Directory, nodeName: string): boolean {
  const m = dir.members.find((x) => x.name === nodeName);
  return !!m && (m.isSelf || !!m.status?.online);
}

/** Who works on a thread: the agent ("@ops", "general", or "board" before a pick) and its node. */
function agentOf(t: Thread): { agent: string; node: string } {
  if (t.box === Box.BOARD && !t.session) return { agent: "board", node: "" };
  const spec = t.session?.specialist || t.to?.specialist || "";
  return { agent: spec ? `@${spec}` : "general", node: t.session?.nodeName || t.to?.nodeName || "" };
}

function inFolder(t: Thread, f: Folder): boolean {
  switch (f) {
    case "inbox":
      return t.box === Box.INBOX || t.box === Box.NEEDS_YOU;
    case "working":
      return t.box === Box.WORKING;
    case "board":
      return t.box === Box.BOARD || (!!t.to?.board && t.box !== Box.DONE && Date.now() - (tsDate(t.createdAt)?.getTime() ?? 0) < PICKED_MS);
    case "done":
      return t.box === Box.DONE;
  }
}

/** A name for an agent from agentOf. */
function whoLabel(agent: string): string {
  return agent === "general" ? "General" : agent === "board" ? "Board" : agent;
}

function pill(t: Thread): ReactNode {
  switch (t.box) {
    case Box.NEEDS_YOU:
      if (t.session?.status === SessionStatus.WAITING) return <span className="pill need">Approve</span>;
      return t.outcome === "error" ? <span className="pill bad">Failed</span> : <span className="pill need">Needs you</span>;
    case Box.WORKING:
      return (
        <span className="pill wk">
          <span className="spin" />
          Working
        </span>
      );
    case Box.BOARD:
      return <span className="pill brd">On the board</span>;
  }
  return null;
}

/**
 * An address typed in To: "@ops", "server", "@ops on server", "general" (the general
 * agent here), or empty for the board.
 */
function parseTo(text: string): { specialist: string; node: string; general: boolean } {
  let specialist = "";
  let general = false;
  const nodes: string[] = [];
  for (const tok of text.trim().split(/\s+/)) {
    if (!tok || tok === "on" || tok === "anyone" || tok === "board") continue;
    if (tok.toLowerCase() === "general") general = true;
    else if (tok.startsWith("@")) specialist = tok.slice(1);
    else nodes.push(tok);
  }
  return { specialist, node: nodes.join(" "), general };
}

/** The request fields for an address: "general" alone means the general agent on this machine. */
function addressOf(text: string, dir: Directory): { specialist: string; nodeId: string } {
  const { specialist, node, general } = parseTo(text);
  const here = dir.members.find((m) => m.isSelf)?.nodeId ?? "";
  return { specialist, nodeId: node || (general && !specialist ? here : "") };
}

function isBoard(text: string): boolean {
  const { specialist, node, general } = parseTo(text);
  return !specialist && !node && !general;
}

function AddressOptions({ id, dir }: { id: string; dir: Directory }) {
  return (
    <datalist id={id}>
      {dir.specialists.map((s) => (
        <option key={s.id} value={`@${s.id}`} label={s.runsHere ? "runs here" : s.runsOn.length ? `runs on ${s.runsOn.join(", ")}` : "no node can run it"} />
      ))}
      {dir.members.map((m) => (
        <option key={m.nodeId} value={m.name} label={`the general agent on ${m.name}${m.isSelf ? " (this machine)" : ""}`} />
      ))}
    </datalist>
  );
}

function describeTo(text: string, dir: Directory): string {
  const { specialist, node, general } = parseTo(text);
  if (!specialist && !node && !general) return "Nobody in particular: it goes on the board, and the best free agent picks it up.";
  if (!specialist && !node) return "The general agent on this machine.";
  if (specialist) {
    const s = dir.specialists.find((x) => x.id === specialist);
    if (!s) return `There's no specialist @${specialist}.`;
    const where = node ? ` on ${node}` : s.runsHere ? " here" : s.runsOn.length ? ` on ${s.runsOn.join(" or ")}` : "";
    return `${s.name || "@" + s.id}${where}${s.description ? ": " + s.description : ""}`;
  }
  return `The general agent on ${node}.`;
}

function toLabel(text: string): string {
  if (isBoard(text)) return "Board";
  const { specialist, node } = parseTo(text);
  const who = specialist ? `@${specialist}` : "General";
  return node ? `${who} on ${node}` : who;
}

/** A model as people say it: "claude-code" → "Claude Code". */
export function modelLabel(model: string): string {
  if (model === "claude-code") return "Claude Code";
  if (model === "codex") return "Codex";
  return model;
}

export type InboxData = {
  threads: Thread[];
  counts?: BoxCounts;
  loaded: boolean;
  error?: string;
  load: () => Promise<void>;
  patch: (id: string, p: Partial<Thread>) => void;
  add: (t: Thread) => void;
};

/** useInbox keeps the thread list fresh. */
export function useInbox(): InboxData {
  const [threads, setThreads] = useState<Thread[]>([]);
  const [counts, setCounts] = useState<BoxCounts>();
  const [error, setError] = useState<string>();
  const [loaded, setLoaded] = useState(false);

  const load = useCallback(async () => {
    try {
      const res = await threadClient.listThreads({});
      setThreads(res.threads);
      setCounts(res.counts);
      setError(undefined);
      setLoaded(true);
    } catch (err) {
      setError(errorText(err));
    }
  }, []);

  useEffect(() => {
    void load();
    const t = setInterval(() => void load(), POLL_MS);
    return () => clearInterval(t);
  }, [load]);

  const patch = useCallback((id: string, p: Partial<Thread>) => {
    setThreads((list) => list.map((t) => (t.id === id ? ({ ...t, ...p } as Thread) : t)));
  }, []);
  const add = useCallback((t: Thread) => setThreads((list) => [t, ...list.filter((x) => x.id !== t.id)]), []);

  return { threads, counts, loaded, error, load, patch, add };
}

/** A session on this machine that waits for you but isn't a thread's: an MCP client's, or a CLI chat. */
export type LooseApproval = { session: Session; calls: SessionEvent[] };

/** useLooseApprovals finds the approvals outside the inbox, so they can be answered in it. */
export function useLooseApprovals(): { items: LooseApproval[]; reload: () => Promise<void> } {
  const [items, setItems] = useState<LooseApproval[]>([]);
  const reload = useCallback(async () => {
    try {
      const res = await agentClient.listSessions({ limit: 50 });
      // A delegated session's approvals show in its parent's.
      const waiting = res.sessions.filter((s) => s.status === SessionStatus.WAITING && !s.threadId && !s.delegation);
      const found = await Promise.all(
        waiting.map(async (session) => {
          try {
            return { session, calls: pendingCalls((await agentClient.getSession({ id: session.id })).events) };
          } catch {
            return { session, calls: [] };
          }
        }),
      );
      setItems(found.filter((f) => f.calls.length > 0));
    } catch {
      // The app shows when the runtime is unreachable.
    }
  }, []);
  useEffect(() => {
    void reload();
    const t = setInterval(() => void reload(), POLL_MS);
    return () => clearInterval(t);
  }, [reload]);
  return { items, reload };
}

/** Who a loose session is: "Claude Desktop (MCP)", "@ops", or "Chat". */
function looseWho(s: Session): string {
  if (s.model === "mcp" || s.model.startsWith("mcp:")) return `${s.model.slice(4) || "An MCP client"} (MCP)`;
  return s.specialist ? `@${s.specialist}` : "Chat";
}

/** Approvals outside threads, under Needs you; heading sets them apart from threads above. */
function LooseApprovals({ loose, heading, onAnswered }: { loose: LooseApproval[]; heading: boolean; onAnswered: () => Promise<void> }) {
  return (
    <>
      {heading && <div className="grp">Outside threads</div>}
      {loose.map(({ session, calls }) => {
        const who = looseWho(session);
        return (
          <div key={session.id} className="loose">
            <div className="loose-head">
              <Avatar text={initials(session.specialist || who)} />
              <span className="who">
                {who}
                {session.nodeName && ` · ${session.nodeName}`}
              </span>
              <span className="t">{ago(tsDate(session.updatedAt))}</span>
              <span className="s">{session.title || "Untitled session"}</span>
            </div>
            {calls.map((call) => (
              <ApprovalCard
                key={call.callId}
                tool={{ call }}
                who={who}
                where={session.nodeName}
                onRespond={async (callId, approve, always) => {
                  await agentClient.respond({ sessionId: session.id, callId, approve, always });
                  await onAnswered();
                }}
              />
            ))}
          </div>
        );
      })}
    </>
  );
}

type Command = { name: "reply" | "forward" | "done"; n: number };

export function Inbox({
  folder,
  data,
  loose,
  dir,
  selected,
  onSelect,
  compose,
  onCompose,
  onCloseCompose,
}: {
  folder: Folder;
  data: InboxData;
  loose: { items: LooseApproval[]; reload: () => Promise<void> };
  dir: Directory;
  selected?: string;
  onSelect: (id?: string) => void;
  compose?: { to: string; n: number };
  onCompose: (to?: string) => void;
  onCloseCompose: () => void;
}) {
  const { threads, counts, loaded, error, load, patch, add } = data;
  const [query, setQuery] = useState("");
  const [cmd, setCmd] = useState<Command>();
  const search = useRef<HTMLInputElement>(null);

  const visible = useMemo(() => {
    const q = query.trim().toLowerCase();
    const list = threads.filter((t) => {
      if (!inFolder(t, folder)) return false;
      if (!q) return true;
      const { agent, node } = agentOf(t);
      return [t.subject, t.summary, agent, node].some((s) => s.toLowerCase().includes(q));
    });
    // In the inbox, what needs you comes first.
    if (folder === "inbox") list.sort((a, b) => Number(b.box === Box.NEEDS_YOU) - Number(a.box === Box.NEEDS_YOU));
    return list;
  }, [threads, folder, query]);

  const showLoose = folder === "inbox" && loose.items.length > 0 && !query;
  const groups = useMemo(() => {
    if (folder === "board") {
      return [
        { label: "Waiting for an agent", items: visible.filter((t) => t.box === Box.BOARD) },
        { label: "Picked", items: visible.filter((t) => t.box !== Box.BOARD) },
      ].filter((g) => g.items.length > 0);
    }
    if (folder !== "inbox") return [{ label: "", items: visible }];
    return [
      { label: "Needs you", items: visible.filter((t) => t.box === Box.NEEDS_YOU) },
      { label: "Replies", items: visible.filter((t) => t.box !== Box.NEEDS_YOU) },
    ].filter((g) => g.items.length > 0 || (g.label === "Needs you" && showLoose));
  }, [folder, visible, showLoose]);

  const current = threads.find((t) => t.id === selected);

  // After a thread leaves the list (done), open the next one, as mail does.
  const advance = useCallback(
    (id: string) => {
      const i = visible.findIndex((t) => t.id === id);
      const next = visible[i + 1] ?? visible[i - 1];
      onSelect(next && next.id !== id ? next.id : undefined);
    },
    [visible, onSelect],
  );

  // Keyboard: j/k move, r reply, f forward, e done, / search, esc back.
  useEffect(() => {
    function onKey(e: KeyboardEvent) {
      const el = e.target as HTMLElement | null;
      if (e.metaKey || e.ctrlKey || e.altKey || e.isComposing) return;
      if (el && (el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.tagName === "SELECT" || el.isContentEditable)) {
        if (e.key === "Escape") el.blur();
        return;
      }
      const i = visible.findIndex((t) => t.id === selected);
      switch (e.key) {
        case "j":
        case "ArrowDown":
          if (visible.length) onSelect(visible[Math.min(i + 1, visible.length - 1)]!.id);
          break;
        case "k":
        case "ArrowUp":
          if (visible.length) onSelect(visible[Math.max(i - 1, 0)]!.id);
          break;
        case "r":
        case "f":
        case "e":
          if (!selected) return;
          setCmd((c) => ({ name: e.key === "r" ? "reply" : e.key === "f" ? "forward" : "done", n: (c?.n ?? 0) + 1 }));
          break;
        case "/":
          search.current?.focus();
          break;
        case "Escape":
          if (compose) onCloseCompose();
          else onSelect(undefined);
          break;
        default:
          return;
      }
      e.preventDefault();
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [visible, selected, compose, onSelect, onCloseCompose]);

  const pane = compose || current ? "detail" : "list";
  const label = FOLDERS.find((f) => f.id === folder)!.label;
  const needsYou = (counts?.needsYou ?? 0) + loose.items.length;
  const note =
    folder === "inbox"
      ? [needsYou && `${needsYou} need${needsYou === 1 ? "s" : ""} you`, counts?.unread && `${counts.unread} unread`].filter(Boolean).join(" · ")
      : folder === "working"
          ? counts?.working
            ? `${counts.working} running`
            : ""
          : folder === "board"
            ? counts?.board
              ? `${counts.board} waiting`
              : ""
            : "";

  return (
    <div className="split" data-pane={pane}>
      <section className="pane-list">
        <label className="search">
          <Icon name="search" />
          <input ref={search} type="search" value={query} onChange={(e) => setQuery(e.target.value)} placeholder="Search threads" aria-label="Search threads" />
          <kbd>/</kbd>
        </label>
        <div className="list-head">
          <h2>{label}</h2>
          {note && <span>{note}</span>}
        </div>
        {error && <p className="error pad">{error}</p>}
        <div className="list-scroll">
          {groups.map((g) => (
            <Fragment key={g.label || "all"}>
              {g.label && <div className="grp">{g.label}</div>}
              {g.items.map((t) => (
                <ThreadRow key={t.id} t={t} dir={dir} picked={folder === "board" && t.box !== Box.BOARD} selected={t.id === selected} onOpen={() => onSelect(t.id)} />
              ))}
              {g.label === "Needs you" && showLoose && <LooseApprovals loose={loose.items} heading={g.items.length > 0} onAnswered={loose.reload} />}
            </Fragment>
          ))}
          {loaded && visible.length === 0 && !showLoose && <p className="list-empty">{query ? "No threads match." : emptyText(folder)}</p>}
        </div>
      </section>

      <section className="pane-detail">
        {compose ? (
          <ComposeView
            key={compose.n}
            initialTo={compose.to}
            dir={dir}
            onCancel={onCloseCompose}
            onSent={(t) => {
              add(t);
              onSelect(t.id);
            }}
          />
        ) : current ? (
          <ThreadView
            key={current.id}
            thread={current}
            dir={dir}
            cmd={cmd}
            onBack={() => onSelect(undefined)}
            onChanged={load}
            onPatch={(p) => patch(current.id, p)}
            onDone={() => advance(current.id)}
          />
        ) : (
          <div className="blank">
            <p>Send work to an agent; its reply lands here.</p>
            <button type="button" className="pri" onClick={() => onCompose()}>
              <Icon name="plus" />
              New thread
            </button>
            <p className="keys">
              <kbd>C</kbd> new · <kbd>J</kbd>
              <kbd>K</kbd> move · <kbd>R</kbd> reply · <kbd>F</kbd> forward · <kbd>E</kbd> done · <kbd>/</kbd> search
            </p>
          </div>
        )}
      </section>
    </div>
  );
}

function ThreadRow({ t, dir, picked, selected, onOpen }: { t: Thread; dir: Directory; picked?: boolean; selected: boolean; onOpen: () => void }) {
  const { agent, node } = agentOf(t);
  const reason = picked && t.assigned?.by === "board" ? t.assigned.reason : "";
  return (
    <button type="button" className={"item" + (selected ? " sel" : "") + (t.unread ? " u" : "")} onClick={onOpen}>
      <Avatar text={initials(agent)} online={!!node && online(dir, node)} />
      <span className="who">
        {whoLabel(agent)}
        {node && ` · ${node}`}
      </span>
      <span className="t">{ago(tsDate(t.updatedAt))}</span>
      <span className="s">
        {t.pinned && <Icon name="pin" />}
        {t.subject || "(no subject)"}
      </span>
      <span className="m">
        {pill(t)}
        {reason ? `Picked: ${reason}` : t.summary}
      </span>
    </button>
  );
}

function emptyText(f: Folder): string {
  switch (f) {
    case "inbox":
      return "Nothing new. Replies from your agents land here.";
    case "working":
      return "No agent is working on anything right now.";
    case "board":
      return "Nothing on the board. Send work to nobody in particular and the best free agent picks it up.";
    case "done":
      return "Nothing done yet. Mark a thread done with E.";
  }
}

function ComposeView({ initialTo, dir, onSent, onCancel }: { initialTo: string; dir: Directory; onSent: (t: Thread) => void; onCancel: () => void }) {
  const [to, setTo] = useState(initialTo);
  const [workdir, setWorkdir] = useState("");
  const [model, setModel] = useState("");
  const [more, setMore] = useState(false);
  const [error, setError] = useState<string>();
  const parsed = parseTo(to);
  const board = isBoard(to);

  async function send(text: string) {
    try {
      const res = await threadClient.sendThread({
        text,
        ...addressOf(to, dir),
        workdir: workdir.trim(),
        model: model.trim(),
        from: FROM,
      });
      if (res.thread) onSent(res.thread);
    } catch (err) {
      setError(errorText(err));
      throw err;
    }
  }

  const self = dir.members.find((m) => m.isSelf);
  const picks: { to: string; label: string; avatar: string; on: boolean }[] = [
    { to: "", label: "Board", avatar: "B", on: false },
    { to: "general", label: "General", avatar: "G", on: true },
    ...dir.specialists.map((s) => ({ to: `@${s.id}`, label: `@${s.id}`, avatar: initials(s.id), on: s.runsHere || s.runsOn.length > 0 })),
    ...dir.members
      .filter((m) => m !== self)
      .map((m) => ({ to: m.name, label: `General on ${m.name}`, avatar: "G", on: !!m.status?.online })),
  ];

  return (
    <div className="detail">
      <header className="pane-head">
        <button type="button" className="ghost icon-only back" onClick={onCancel} aria-label="Back">
          <Icon name="back" />
        </button>
        <div className="pane-title">
          <h1>New thread</h1>
          <p className="sub">Send work to an agent, or post it to the board. The reply comes back to your inbox.</p>
        </div>
        <div className="tools">
          <button type="button" className="ghost" onClick={onCancel}>
            Discard<kbd>Esc</kbd>
          </button>
        </div>
      </header>
      <div className="pane-body">
        <div className="compose">
          <label className="field">
            <span>To</span>
            <input
              value={to}
              onChange={(e) => setTo(e.target.value)}
              list="compose-to"
              placeholder="@specialist, a machine, general, or empty for the board"
              spellCheck={false}
              autoFocus={!initialTo}
            />
          </label>
          <AddressOptions id="compose-to" dir={dir} />
          <p className="hint">{describeTo(to, dir)}</p>
          <div className="picks">
            {picks.map((p) => {
              const sel = p.to === "" ? board : p.to === "general" ? parsed.general && !parsed.specialist && !parsed.node : p.to === to.trim();
              return (
                <button key={p.to || "board"} type="button" className={"pick" + (sel ? " sel" : "")} onClick={() => setTo(p.to)}>
                  <Avatar text={p.avatar} size="sm" online={p.on} />
                  {p.label}
                </button>
              );
            })}
          </div>
          {more ? (
            <>
              <label className="field">
                <span>Folder</span>
                <input value={workdir} onChange={(e) => setWorkdir(e.target.value)} placeholder="working directory on that machine (default: the node's)" spellCheck={false} />
              </label>
              <label className="field">
                <span>Model</span>
                <input value={model} onChange={(e) => setModel(e.target.value)} placeholder="default, or claude-code, codex, provider:model" spellCheck={false} />
              </label>
            </>
          ) : (
            <button type="button" className="link" onClick={() => setMore(true)}>
              Folder and model…
            </button>
          )}
        </div>
      </div>
      {error && <p className="error pad">{error}</p>}
      <Composer
        placeholder={board ? "What needs doing? The first line is the subject." : "What should it do? The first line is the subject."}
        busy={false}
        onSend={send}
        autoFocus={!!initialTo}
        chips={
          <>
            <span className="to">→ {toLabel(to)}</span>
            {model.trim() && <span className="to">{modelLabel(model.trim())}</span>}
          </>
        }
      />
    </div>
  );
}

/** splitTurns splits a session's events into turns, each starting with a user message. */
function splitTurns(events: SessionEvent[]): SessionEvent[][] {
  const turns: SessionEvent[][] = [];
  let cur: SessionEvent[] | undefined;
  for (const ev of events) {
    if (ev.kind === EventKind.USER && !ev.viaSession) {
      cur = [];
      turns.push(cur);
    }
    if (!cur) {
      cur = [];
      turns.push(cur);
    }
    cur.push(ev);
  }
  return turns;
}

/** The current session, followed live. */
function useSessionWatch(sessionId: string | undefined) {
  const [session, setSession] = useState<Session>();
  const [events, setEvents] = useState<SessionEvent[]>([]);
  const [live, setLive] = useState({ text: "", thinking: "" });
  const [problem, setProblem] = useState<string>();

  useEffect(() => {
    setEvents([]);
    setSession(undefined);
    setProblem(undefined);
    if (!sessionId) return;
    const abort = new AbortController();
    let lastSeq = 0n;
    async function watch() {
      while (!abort.signal.aborted) {
        try {
          for await (const res of agentClient.watch({ sessionId, afterSeq: lastSeq }, { signal: abort.signal })) {
            setProblem(undefined);
            if (res.session) setSession(res.session);
            const ev = res.event;
            if (!ev) continue;
            switch (ev.kind) {
              case EventKind.TEXT_DELTA:
                setLive((l) => ({ ...l, text: l.text + ev.text }));
                continue;
              case EventKind.THINKING_DELTA:
                setLive((l) => ({ ...l, thinking: l.thinking + ev.text }));
                continue;
              case EventKind.THINKING:
              case EventKind.ASSISTANT:
              case EventKind.TOOL_CALL:
              case EventKind.DONE:
              case EventKind.ERROR:
                setLive({ text: "", thinking: "" });
                break;
            }
            if (ev.seq <= lastSeq) continue;
            lastSeq = ev.seq;
            setEvents((list) => [...list, ev]);
          }
        } catch (err) {
          if (abort.signal.aborted) return;
          if (err instanceof ConnectError && err.code === Code.NotFound) {
            setProblem("The work log isn't available: the session's machine doesn't have it.");
            return;
          }
          setProblem(
            err instanceof ConnectError && err.code === Code.Unavailable
              ? "The agent's machine is offline: its work log will show when it's back."
              : `Reconnecting: ${errorText(err)}`,
          );
        }
        setLive({ text: "", thinking: "" });
        await new Promise((r) => setTimeout(r, 3000));
      }
    }
    void watch();
    return () => abort.abort();
  }, [sessionId]);

  return { session, events, live, problem };
}

/** A turn's work, between the user's message and the agent's reply. */
function WorkLog({
  events,
  who,
  node,
  live,
  waiting,
  activity,
  onRespond,
}: {
  events: SessionEvent[];
  who: string;
  node: string;
  live?: boolean;
  waiting?: boolean;
  activity?: string;
  onRespond: (callId: string, approve: boolean, always?: boolean) => Promise<void>;
}) {
  const [open, setOpen] = useState(false);
  // The user's message and the final reply are shown as messages, not in the log.
  let body = events.filter((e) => !(e.kind === EventKind.USER && !e.viaSession));
  if (!live) {
    const last = body.findLastIndex((e) => e.kind === EventKind.ASSISTANT && !e.viaSession);
    if (last >= 0) body = body.filter((_, i) => i !== last);
  }
  const items = timeline(body);
  const pending = items.flatMap((i) => (i.type === "tool" && isPending(i.tool, !!waiting) ? [i.tool] : []));
  const rest = items.filter((i) => !(i.type === "tool" && isPending(i.tool, !!waiting)));
  const steps = items.filter((i) => i.type === "tool").length;
  const first = tsDate(events[0]?.time);
  const last = tsDate(events[events.length - 1]?.time);
  const took = first && last ? duration(last.getTime() - first.getTime()) : "";
  // A turn that only answered has no work to show.
  if (!live && rest.every((i) => i.type === "event" && i.ev.kind === EventKind.DONE)) return null;

  const label = live
    ? waiting
      ? "Waiting for you"
      : `Working${activity ? ` · ${activity}` : ""}`
    : `${steps} step${steps === 1 ? "" : "s"}${took ? ` · ${took}` : ""}`;
  const shown = rest.length > 0;

  return (
    <>
      <div className={"steps" + (live ? " live" : "") + (waiting ? " waiting" : "")}>
        <button type="button" className="steps-btn" onClick={() => setOpen((o) => !o)} aria-expanded={open} disabled={!shown}>
          <span className="bar" aria-hidden="true">
            {Array.from({ length: Math.max(1, Math.min(steps, 8)) }, (_, i) => (
              <i key={i} />
            ))}
          </span>
          <span className="steps-label">{label}</span>
          {shown && <span className="steps-toggle">{open ? "hide work" : "show work"}</span>}
        </button>
      </div>
      {open && (
        <div className="worklog">
          {rest.map((item) =>
            item.type === "tool" ? <ToolCard key={`t${item.tool.call.seq}`} tool={item.tool} /> : <EventView key={`e${item.ev.seq}`} ev={item.ev} />,
          )}
        </div>
      )}
      {pending.map((tool) => (
        <ApprovalCard key={`p${tool.call.seq}`} tool={tool} who={who} where={node} onRespond={onRespond} />
      ))}
    </>
  );
}

/** stripSummary drops a trailing "Summary:" line, which the reply shows on top. */
function stripSummary(body: string, summary: string): string {
  const lines = body.trimEnd().split("\n");
  const last = lines[lines.length - 1]?.replace(/[*_]/g, "").trim().toLowerCase() ?? "";
  if (summary && lines.length > 1 && /^(summary|tl;?dr):/.test(last)) return lines.slice(0, -1).join("\n").trimEnd();
  return body;
}

function MessageView({ m, dir, poster }: { m: ThreadMessage; dir: Directory; poster?: string }) {
  const when = clock(tsDate(m.time));
  if (m.role === "user" && poster) {
    // An agent posted this to the board.
    return (
      <div className="m2">
        <Avatar text={initials(poster.split(" on ")[0] ?? poster)} />
        <div>
          <div className="h">
            <b>{poster}</b>
            posted to the board · {when}
          </div>
          <div className="body">{m.body}</div>
        </div>
      </div>
    );
  }
  if (m.role === "user") {
    return (
      <div className="m2 me">
        <Avatar text="Y" me />
        <div>
          <div className="h">
            <b>You</b>
            {m.from && `from ${m.from} · `}
            {when}
          </div>
          <div className="body">{m.body}</div>
        </div>
      </div>
    );
  }
  const who = m.specialist ? `@${m.specialist}` : "General";
  const rest = stripSummary(m.body, m.summary);
  return (
    <div className={"m2" + (m.outcome === "error" ? " bad" : m.outcome === "cancelled" ? " stopped" : "")}>
      <Avatar text={initials(who)} online={!!m.nodeName && online(dir, m.nodeName)} />
      <div>
        <div className="h">
          <b>{who}</b>
          {m.nodeName && `${m.nodeName} · `}
          {when}
        </div>
        {m.summary && <p className="sum">{m.summary}</p>}
        {rest.trim() !== m.summary.trim() && <div className="body">{rest}</div>}
      </div>
    </div>
  );
}

function ThreadView({
  thread,
  dir,
  cmd,
  onBack,
  onChanged,
  onPatch,
  onDone,
}: {
  thread: Thread;
  dir: Directory;
  cmd?: Command;
  onBack: () => void;
  onChanged: () => Promise<void>;
  onPatch: (p: Partial<Thread>) => void;
  onDone: () => void;
}) {
  const id = thread.id;
  const [detail, setDetail] = useState<GetThreadResponse>();
  const [past, setPast] = useState<Record<string, SessionEvent[]>>({});
  const [error, setError] = useState<string>();
  const [notice, setNotice] = useState<string>();
  const [forward, setForward] = useState(false);
  const replyRef = useRef<HTMLTextAreaElement>(null);
  const scroller = useRef<HTMLDivElement>(null);
  const pinnedBottom = useRef(true);

  const currentId = thread.session?.id || undefined;
  const watched = useSessionWatch(currentId);
  const session = watched.session ?? thread.session;
  const waiting = session?.status === SessionStatus.WAITING;
  const working = waiting || session?.status === SessionStatus.RUNNING;

  // The thread's messages, again whenever the list says it changed.
  const version = `${thread.messageCount}:${thread.box}:${thread.updatedAt?.seconds}:${currentId}`;
  useEffect(() => {
    let stop = false;
    threadClient
      .getThread({ id })
      .then((res) => !stop && setDetail(res))
      .catch((err: unknown) => !stop && setError(errorText(err)));
    return () => {
      stop = true;
    };
  }, [id, version]);

  // Work logs of earlier sessions (before a forward), fetched once.
  useEffect(() => {
    for (const a of detail?.assignments ?? []) {
      if (a.sessionId === currentId || a.sessionId in past) continue;
      setPast((p) => ({ ...p, [a.sessionId]: [] }));
      agentClient
        .getSession({ id: a.sessionId })
        .then((res) => setPast((p) => ({ ...p, [a.sessionId]: res.events })))
        .catch(() => undefined);
    }
  }, [detail, currentId, past]);

  // Reading it marks it read, on every device.
  useEffect(() => {
    if (!thread.unread) return;
    onPatch({ unread: false });
    threadClient
      .setThreadState({ id, read: true })
      .then(onChanged)
      .catch(() => undefined);
  }, [id, thread.unread, onChanged, onPatch]);

  const setState = useCallback(
    async (s: { done?: boolean; pinned?: boolean; read?: boolean }) => {
      try {
        await threadClient.setThreadState({ id, ...s });
        await onChanged();
      } catch (err) {
        setError(errorText(err));
      }
    },
    [id, onChanged],
  );

  const toggleDone = useCallback(async () => {
    const done = thread.box !== Box.DONE;
    if (done) {
      onPatch({ box: Box.DONE });
      onDone();
    }
    await setState({ done });
  }, [thread.box, onPatch, onDone, setState]);

  // Keyboard commands from the inbox.
  const lastCmd = useRef(cmd?.n ?? 0);
  useEffect(() => {
    if (!cmd || cmd.n === lastCmd.current) return;
    lastCmd.current = cmd.n;
    if (cmd.name === "reply") replyRef.current?.focus();
    else if (cmd.name === "forward") setForward(true);
    else void toggleDone();
  }, [cmd, toggleDone]);

  const respond = useCallback(
    async (callId: string, approve: boolean, always = false) => {
      if (!currentId) return;
      try {
        await agentClient.respond({ sessionId: currentId, callId, approve, always });
      } catch (err) {
        setError(errorText(err));
      }
    },
    [currentId],
  );

  async function stop() {
    if (!currentId) return;
    try {
      await agentClient.cancel({ sessionId: currentId });
    } catch (err) {
      setError(errorText(err));
    }
  }

  async function saveRunbook() {
    if (!currentId) return;
    setNotice("Distilling a runbook from this thread's work…");
    try {
      const res = await agentClient.distillRunbook({ sessionId: currentId });
      setNotice(res.runbook ? `Saved the runbook “${res.runbook.title}”.` : `No runbook saved: ${res.skipped}`);
    } catch (err) {
      setNotice(undefined);
      setError(errorText(err));
    }
  }

  const { agent, node } = agentOf(thread);
  const who = whoLabel(agent);
  const onBoard = thread.box === Box.BOARD;

  const turns = useMemo(() => {
    const out: Record<string, SessionEvent[][]> = {};
    for (const [sid, evs] of Object.entries(past)) out[sid] = splitTurns(evs);
    if (currentId) out[currentId] = splitTurns(watched.events);
    return out;
  }, [past, currentId, watched.events]);

  // Each agent reply follows its turn's work log: a session's k-th reply is its k-th turn.
  const body = useMemo(() => {
    const used: Record<string, number> = {};
    const nodes: ReactNode[] = [];
    (detail?.messages ?? []).forEach((m, i) => {
      if (m.role === "agent" && m.sessionId) {
        const k = used[m.sessionId] ?? 0;
        used[m.sessionId] = k + 1;
        const turn = turns[m.sessionId]?.[k];
        const by = m.specialist ? `@${m.specialist}` : "General";
        if (turn) nodes.push(<WorkLog key={`w${i}`} events={turn} who={by} node={m.nodeName} onRespond={respond} />);
      }
      nodes.push(<MessageView key={`m${i}`} m={m} dir={dir} poster={i === 0 && thread.postedBySession ? thread.from : undefined} />);
      // Where a board pick happened, say who was picked and why.
      if (i === 0) {
        for (const a of detail?.assignments ?? []) {
          if (a.by !== "board") continue;
          const by = a.specialist ? `@${a.specialist}` : "the general agent";
          nodes.push(
            <p key={`p${a.sessionId}`} className="pickline">
              The board picked <b>{by}{a.nodeName && ` on ${a.nodeName}`}</b>{a.reason && `: ${a.reason}`}
            </p>,
          );
        }
      }
    });
    return { nodes, used };
  }, [detail, turns, respond, dir, thread.postedBySession, thread.from]);

  const liveTurn = currentId ? turns[currentId]?.[body.used[currentId] ?? 0] : undefined;

  useEffect(() => {
    const el = scroller.current;
    if (el && pinnedBottom.current) el.scrollTop = el.scrollHeight;
  }, [body, liveTurn, watched.live]);

  const placeholder = onBoard
    ? "Add to it before an agent picks it up…"
    : !currentId
    ? "It never reached an agent. Reply to try again…"
    : working
      ? waiting
        ? "Waiting for your approval above…"
        : `${who} is working; you can reply when it's done, or stop it.`
      : `Reply to ${who}…`;
  const workdir = session?.workdir || thread.workdir;
  const forwardedFrom = thread.to?.specialist && thread.to.specialist !== (session?.specialist ?? "") ? thread.to.specialist : "";

  return (
    <div className="detail">
      <header className="pane-head">
        <button type="button" className="ghost icon-only back" onClick={onBack} aria-label="Back to the list">
          <Icon name="back" />
        </button>
        <div className="pane-title">
          <h1>{thread.subject || "(no subject)"}</h1>
          <div className="chips">
            <span className="chip">{who}</span>
            {node && <span className="chip">on {node}</span>}
            {forwardedFrom && <span className="chip">sent to @{forwardedFrom}</span>}
            {thread.to?.board && !onBoard && <span className="chip">from the board</span>}
            {session?.model && <span className="chip">{modelLabel(session.model)}</span>}
            {workdir && (
              <span className="chip">
                <code>{workdir}</code>
              </span>
            )}
            {!thread.live && currentId && <span className="chip dim">last known state</span>}
          </div>
        </div>
        <div className="tools">
          <button type="button" className="ghost" onClick={() => setForward((f) => !f)} title={working ? "Reassign: stop the agent and hand it to another (F)" : "Forward (F)"}>
            {working ? "Reassign" : "Forward"}
            <kbd>F</kbd>
          </button>
          <button type="button" className="ghost" onClick={() => void toggleDone()} title="Done (E)">
            {thread.box === Box.DONE ? "Move to inbox" : "Done"}
            <kbd>E</kbd>
          </button>
          <Menu
            items={[
              { label: thread.pinned ? "Unpin" : "Pin", onClick: () => void setState({ pinned: !thread.pinned }) },
              { label: "Mark unread", onClick: () => void setState({ read: false }), disabled: thread.outcome === "" },
              { label: "Save as runbook", onClick: () => void saveRunbook(), disabled: !currentId || working },
              { label: "Stop the agent", onClick: () => void stop(), disabled: !working, danger: true },
            ]}
          />
        </div>
      </header>
      {forward && <ForwardForm thread={thread} working={working} who={who} dir={dir} onClose={() => setForward(false)} onForwarded={onChanged} />}

      <div
        className="pane-body"
        ref={scroller}
        onScroll={(e) => {
          const el = e.currentTarget;
          pinnedBottom.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
        }}
      >
        <div className="convo">
          {!detail && !error && <p className="muted">Loading…</p>}
          {body.nodes}
          {onBoard && (
            <div className="steps live">
              <span className="steps-btn">
                <span className="bar" aria-hidden="true">
                  <i />
                </span>
                <span className="steps-label">{thread.summary || "On the board"}</span>
              </span>
            </div>
          )}
          {liveTurn && working && <WorkLog events={liveTurn} who={who} node={node} live waiting={waiting} activity={session?.activity} onRespond={respond} />}
          {working && watched.live.text && (
            <div className="m2 streaming">
              <Avatar text={initials(who)} online />
              <div>
                <div className="h">
                  <b>{who}</b>writing…
                </div>
                <div className="body">{watched.live.text}</div>
              </div>
            </div>
          )}
          {working && watched.problem && <p className="muted small">{watched.problem}</p>}
          {notice && <p className="muted small">{notice}</p>}
        </div>
      </div>

      {error && <p className="error pad">{error}</p>}
      <Composer
        inputRef={replyRef}
        autoFocus={false}
        placeholder={placeholder}
        busy={working}
        onStop={stop}
        chips={
          <>
            <span className="to">
              ↩ {who}
              {node && ` on ${node}`}
            </span>
            {session?.model && <span className="to">{modelLabel(session.model)}</span>}
          </>
        }
        onSend={async (text) => {
          pinnedBottom.current = true;
          try {
            await threadClient.replyThread({ id, text, from: FROM });
            setError(undefined);
            await onChanged();
          } catch (err) {
            setError(errorText(err));
            throw err;
          }
        }}
      />
    </div>
  );
}

function ForwardForm({
  thread,
  working,
  who,
  dir,
  onClose,
  onForwarded,
}: {
  thread: Thread;
  working: boolean;
  who: string;
  dir: Directory;
  onClose: () => void;
  onForwarded: () => Promise<void>;
}) {
  const [to, setTo] = useState("");
  const [note, setNote] = useState("");
  // A board pick the user moves teaches the board, even after it finished.
  const boardPick = thread.assigned?.by === "board";
  const [teach, setTeach] = useState(boardPick);
  const reassign = working || (boardPick && teach);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  async function submit(e: FormEvent) {
    e.preventDefault();
    const { specialist, nodeId } = addressOf(to, dir);
    if (!specialist && !nodeId) {
      setError("To whom? A @specialist, a machine, or general.");
      return;
    }
    setBusy(true);
    try {
      await threadClient.forwardThread({ id: thread.id, specialist, nodeId, note: note.trim(), from: FROM, reassign });
      await onForwarded();
      onClose();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="forward" onSubmit={submit}>
      <label className="field">
        <span>{working ? "Reassign to" : "Forward to"}</span>
        <input value={to} onChange={(e) => setTo(e.target.value)} list="forward-to" placeholder="@reviewer, a machine, or general" spellCheck={false} autoFocus />
      </label>
      <AddressOptions id="forward-to" dir={dir} />
      {to.trim() && <p className="hint">{describeTo(to, dir)}</p>}
      {working && <p className="hint">This stops {who} first.</p>}
      {!working && boardPick && (
        <label className="check">
          <input type="checkbox" checked={teach} onChange={(e) => setTeach(e.target.checked)} />
          The board picked the wrong agent: learn from this
        </label>
      )}
      <textarea value={note} onChange={(e) => setNote(e.target.value)} rows={2} placeholder="A note for them (optional). They get the thread's messages." />
      {error && <p className="error">{error}</p>}
      <div className="actions">
        <button type="submit" className="pri" disabled={busy}>
          {busy ? (reassign ? "Reassigning…" : "Forwarding…") : reassign ? "Reassign" : "Forward"}
        </button>
        <button type="button" className="ghost" onClick={onClose}>
          Cancel
        </button>
      </div>
    </form>
  );
}
