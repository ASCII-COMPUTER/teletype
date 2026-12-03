import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import { Code, ConnectError } from "@connectrpc/connect";
import { Decision, EventKind, SessionStatus, type Session, type SessionEvent, type Specialist } from "@teletype/proto";
import { agentClient } from "./api.ts";
import { SpecialistPanel } from "./SpecialistPanel.tsx";

function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : err instanceof Error ? err.message : String(err);
}

function statusLabel(s: SessionStatus | undefined): string {
  switch (s) {
    case SessionStatus.RUNNING:
      return "working";
    case SessionStatus.WAITING:
      return "needs approval";
    default:
      return "idle";
  }
}

// summarize picks the most telling field of a tool call's input for a one-line header.
function summarize(input: string): string {
  try {
    const v = JSON.parse(input) as Record<string, unknown>;
    if (typeof v.to === "string" && (typeof v.task === "string" || typeof v.tool === "string")) {
      // delegate: who, and what
      return typeof v.task === "string"
        ? `@${v.to}: ${v.task}`
        : `@${v.to} · ${String(v.tool)} ${summarize(JSON.stringify(v.input ?? {}))}`;
    }
    for (const k of ["command", "path", "file_path", "pattern", "url", "query", "kind"]) {
      if (typeof v[k] === "string") return v[k] as string;
    }
  } catch {
    // Not JSON (e.g. truncated input); show it raw.
  }
  return input;
}

// viaLabel names where a mirrored event came from: "@gpu on server".
function viaLabel(ev: SessionEvent): string {
  return ev.viaNode ? `@${ev.viaSpecialist} on ${ev.viaNode}` : `@${ev.viaSpecialist}`;
}

function pretty(input: string): string {
  try {
    return JSON.stringify(JSON.parse(input), null, 2);
  } catch {
    return input;
  }
}

type ToolCall = { call: SessionEvent; approval?: SessionEvent; result?: SessionEvent };
type Item =
  | { type: "event"; ev: SessionEvent }
  | { type: "tool"; tool: ToolCall };

// timeline folds approvals and results into the tool call they belong to.
function timeline(events: SessionEvent[]): Item[] {
  const items: Item[] = [];
  const calls = new Map<string, ToolCall>();
  for (const ev of events) {
    if (ev.kind === EventKind.TOOL_CALL) {
      const tool = { call: ev };
      calls.set(ev.callId, tool);
      items.push({ type: "tool", tool });
    } else if ((ev.kind === EventKind.APPROVAL || ev.kind === EventKind.TOOL_RESULT) && calls.has(ev.callId)) {
      const tool = calls.get(ev.callId)!;
      if (ev.kind === EventKind.APPROVAL) tool.approval = ev;
      else tool.result = ev;
    } else {
      items.push({ type: "event", ev });
    }
  }
  return items;
}

const MENTION = /^@([a-z][a-z0-9-]{0,31})(?:\s|$)/;

type Main = { kind: "new" } | { kind: "session"; id: string } | { kind: "specialist"; id?: string };

export function ChatPanel() {
  const [sessions, setSessions] = useState<Session[]>([]);
  const [specialists, setSpecialists] = useState<Specialist[]>([]);
  const [main, setMain] = useState<Main>({ kind: "new" });
  const [defaultModel, setDefaultModel] = useState("");
  const [providers, setProviders] = useState<string[]>([]);
  const [harnesses, setHarnesses] = useState<string[]>([]);
  const [model, setModel] = useState("");
  const [error, setError] = useState<string>();

  const load = useCallback(async () => {
    try {
      const [ses, specs] = await Promise.all([agentClient.listSessions({ limit: 50 }), agentClient.listSpecialists({})]);
      setSessions(ses.sessions);
      setSpecialists(specs.specialists);
    } catch (err) {
      setError(errorText(err));
    }
  }, []);

  useEffect(() => {
    void load();
    agentClient
      .listModels({})
      .then((res) => {
        setDefaultModel(res.defaultModel);
        setProviders(res.providers);
        setHarnesses(res.harnesses);
      })
      .catch((err: unknown) => setError(errorText(err)));
    const timer = setInterval(() => void load(), 5000);
    return () => clearInterval(timer);
  }, [load]);

  const onSession = useCallback((s: Session) => {
    setSessions((list) => [s, ...list.filter((x) => x.id !== s.id)]);
  }, []);

  const opened = useCallback(
    (s: Session) => {
      onSession(s);
      setMain({ kind: "session", id: s.id });
      setError(undefined);
    },
    [onSession],
  );

  // start begins a session from its first message; "@id ..." goes to that specialist.
  const start = useCallback(
    async (text: string) => {
      const res = await agentClient.startSession({ text, model: model.trim() });
      if (res.session) opened(res.session);
    },
    [model, opened],
  );

  async function chatWith(id: string) {
    try {
      const res = await agentClient.createSession({ specialist: id, model: model.trim() });
      if (res.session) opened(res.session);
    } catch (err) {
      setError(errorText(err));
    }
  }

  const selectedSpecialist = main.kind === "specialist" && main.id ? specialists.find((s) => s.id === main.id) : undefined;

  return (
    <div className="chat">
      <aside className="panel chat-side">
        <button type="button" onClick={() => setMain({ kind: "new" })}>
          New chat
        </button>
        <label className="model-pick">
          Model
          <input
            value={model}
            onChange={(e) => setModel(e.target.value)}
            placeholder={defaultModel ? `default (${defaultModel})` : "default"}
            list="providers"
            spellCheck={false}
          />
          <datalist id="providers">
            {providers.map((p) => (
              <option key={p} value={`${p}:`} />
            ))}
            {harnesses.map((h) => (
              <option key={h} value={h} label={`${h} (external harness)`} />
            ))}
          </datalist>
        </label>
        {error && <p className="error">{error}</p>}

        <div className="side-head">
          <h2>Specialists</h2>
          <button type="button" className="link" onClick={() => setMain({ kind: "specialist" })}>
            + New
          </button>
        </div>
        {specialists.length === 0 ? (
          <p className="muted small">None yet. Specialists are permanent agents you can @mention.</p>
        ) : (
          <ul className="sessions">
            {specialists.map((s) => (
              <li key={s.id}>
                <button
                  type="button"
                  className={main.kind === "specialist" && main.id === s.id ? "session active" : "session"}
                  onClick={() => setMain({ kind: "specialist", id: s.id })}
                  title={s.runsHere ? s.description : `Can't run here: ${s.placementNote}`}
                >
                  <span className="session-title">
                    @{s.id}
                    {s.name && <span className="muted"> · {s.name}</span>}
                  </span>
                  <span className="session-meta">
                    <span className={s.runsHere ? "dot" : "dot dot-idle"} />
                    {s.runsHere ? "runs here" : s.runsOn.length ? `runs on ${s.runsOn.join(", ")}` : "no node can run it"}
                  </span>
                </button>
              </li>
            ))}
          </ul>
        )}

        <h2>Sessions</h2>
        {sessions.length === 0 ? (
          <p className="muted small">No sessions yet.</p>
        ) : (
          <ul className="sessions">
            {sessions.map((s) => (
              <li key={s.id}>
                <button
                  type="button"
                  className={main.kind === "session" && main.id === s.id ? "session active" : "session"}
                  onClick={() => setMain({ kind: "session", id: s.id })}
                >
                  <span className="session-title">{s.title || "Untitled"}</span>
                  <span className="session-meta">
                    <span className={s.status === SessionStatus.IDLE ? "dot dot-idle" : "dot"} />
                    {statusLabel(s.status)} · {s.specialist ? `@${s.specialist}` : s.model}
                    {s.originNode && s.nodeName ? ` · on ${s.nodeName}` : ""}
                  </span>
                </button>
              </li>
            ))}
          </ul>
        )}
      </aside>
      <section className="panel chat-main">
        {main.kind === "session" ? (
          <Conversation key={main.id} sessionId={main.id} onSession={onSession} onStart={start} />
        ) : main.kind === "specialist" ? (
          <SpecialistPanel
            key={main.id ?? "new"}
            existing={selectedSpecialist}
            onSaved={(s) => {
              setSpecialists((list) => [...list.filter((x) => x.id !== s.id), s].sort((a, b) => a.id.localeCompare(b.id)));
              setMain({ kind: "specialist", id: s.id });
            }}
            onDeleted={() => {
              setSpecialists((list) => list.filter((x) => x.id !== main.id));
              setMain({ kind: "new" });
            }}
            onChat={(id) => void chatWith(id)}
          />
        ) : (
          <>
            <div className="empty">
              <p className="muted">
                Ask anything. Runs on this node with {model || defaultModel || "the default model"}.
                {specialists.length > 0 && (
                  <>
                    {" "}Start with{" "}
                    {specialists.slice(0, 3).map((s, i) => (
                      <span key={s.id}>
                        {i > 0 && ", "}
                        <code>@{s.id}</code>
                      </span>
                    ))}{" "}
                    to ask a specialist.
                  </>
                )}
              </p>
            </div>
            <Composer
              placeholder="Message, or @specialist message…"
              busy={false}
              onSend={async (text) => {
                try {
                  await start(text);
                } catch (err) {
                  setError(errorText(err));
                  throw err;
                }
              }}
            />
          </>
        )}
      </section>
    </div>
  );
}

function Conversation({
  sessionId,
  onSession,
  onStart,
}: {
  sessionId: string;
  onSession: (s: Session) => void;
  onStart: (text: string) => Promise<void>;
}) {
  const [session, setSession] = useState<Session>();
  const [events, setEvents] = useState<SessionEvent[]>([]);
  const [live, setLive] = useState({ text: "", thinking: "" });
  const [error, setError] = useState<string>();
  const scroller = useRef<HTMLDivElement>(null);
  const pinned = useRef(true);

  useEffect(() => {
    const abort = new AbortController();
    let lastSeq = 0n;
    async function watch() {
      while (!abort.signal.aborted) {
        try {
          for await (const res of agentClient.watch({ sessionId, afterSeq: lastSeq }, { signal: abort.signal })) {
            if (res.session) {
              setSession(res.session);
              onSession(res.session);
            }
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
                setLive((l) => ({ ...l, thinking: "" }));
                break;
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
            setError("This session no longer exists.");
            return;
          }
          setError(`Reconnecting: ${errorText(err)}`);
        }
        // The stream ended (daemon restart, slow consumer): resume after the last stored event.
        setLive({ text: "", thinking: "" });
        await new Promise((r) => setTimeout(r, 1000));
        setError(undefined);
      }
    }
    void watch();
    return () => abort.abort();
  }, [sessionId, onSession]);

  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && pinned.current) el.scrollTop = el.scrollHeight;
  }, [events, live]);

  const items = useMemo(() => timeline(events), [events]);
  const busy = session?.status === SessionStatus.RUNNING || session?.status === SessionStatus.WAITING;

  const [distilling, setDistilling] = useState(false);
  async function distill() {
    setDistilling(true);
    try {
      const res = await agentClient.distillRunbook({ sessionId });
      setError(res.runbook ? undefined : `No runbook saved: ${res.skipped}`);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setDistilling(false);
    }
  }

  async function respond(callId: string, approve: boolean, always = false) {
    try {
      await agentClient.respond({ sessionId, callId, approve, always });
    } catch (err) {
      setError(errorText(err));
    }
  }

  return (
    <>
      <header className="chat-head">
        <div className="chat-title-row">
          <div className="chat-title">{session?.title || "New session"}</div>
          {events.length > 0 && (
            <button
              type="button"
              className="secondary small"
              disabled={busy || distilling}
              onClick={() => void distill()}
              title="Distill a reusable procedure from this session into the shared knowledge base"
            >
              {distilling ? "Distilling…" : "Save as runbook"}
            </button>
          )}
        </div>
        <div className="muted chat-sub">
          {session ? (
            <>
              {session.specialist ? `@${session.specialist}` : "general agent"}
              {session.delegation ? ` (delegated by session ${session.delegation.parentSession})` : ""}
              {session.originNode && session.nodeName ? ` on ${session.nodeName}` : ""} ·{" "}
              {clientName(session.model) !== undefined ? `driven by MCP client ${clientName(session.model) || "(unnamed)"}` : session.model} ·{" "}
              <code>{session.workdir}</code> ·{" "}
              {statusLabel(session.status)}
            </>
          ) : (
            "Connecting…"
          )}
        </div>
      </header>
      <div
        className="timeline"
        ref={scroller}
        onScroll={(e) => {
          const el = e.currentTarget;
          pinned.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
        }}
      >
        {items.map((item) =>
          item.type === "tool" ? (
            <ToolCard
              key={`t${item.tool.call.seq}`}
              tool={item.tool}
              waiting={session?.status === SessionStatus.WAITING}
              onRespond={respond}
            />
          ) : (
            <EventView key={`e${item.ev.seq}`} ev={item.ev} />
          ),
        )}
        {live.thinking && (
          <div className="thinking live">
            <span className="muted">Thinking…</span>
            <p>{live.thinking}</p>
          </div>
        )}
        {live.text && <div className="msg assistant">{live.text}</div>}
        {busy && !live.text && !live.thinking && session?.status === SessionStatus.RUNNING && (
          <p className="muted working">Working…</p>
        )}
      </div>
      {error && <p className="error">{error}</p>}
      <Composer
        placeholder={
          session && clientName(session.model) !== undefined
            ? "An MCP client drives this session; approve its calls above, or @specialist to start a new session…"
            : "Reply, or @specialist to start a new session with one…"
        }
        busy={busy}
        onStop={async () => {
          try {
            await agentClient.cancel({ sessionId });
          } catch (err) {
            setError(errorText(err));
          }
        }}
        onSend={async (text) => {
          pinned.current = true;
          try {
            if (MENTION.test(text)) {
              await onStart(text);
              return;
            }
            if (session && clientName(session.model) !== undefined) {
              throw new Error(
                "This session is driven by an MCP client, so it doesn't take messages. Start a new session with @specialist instead.",
              );
            }
            await agentClient.sendMessage({ sessionId, text });
            setError(undefined);
          } catch (err) {
            setError(errorText(err));
            throw err;
          }
        }}
      />
    </>
  );
}

function EventView({ ev }: { ev: SessionEvent }) {
  switch (ev.kind) {
    case EventKind.USER:
      return <div className="msg user">{ev.text}</div>;
    case EventKind.ASSISTANT:
      if (ev.viaSession) {
        return (
          <div className="msg delegated">
            <span className="via">{viaLabel(ev)}</span> {ev.text}
          </div>
        );
      }
      return <div className="msg assistant">{ev.text}</div>;
    case EventKind.DELEGATION:
      return (
        <p className="delegation">
          ⇢ <span className="via">{viaLabel(ev)}</span> {ev.text === "tool" ? "is running the call" : "is working on it"}
          <span className="muted"> · session {ev.viaSession}</span>
        </p>
      );
    case EventKind.THINKING:
      return (
        <details className="thinking">
          <summary>Thinking</summary>
          <p>{ev.text}</p>
        </details>
      );
    case EventKind.ERROR:
      return <p className="error">Error: {ev.text}</p>;
    case EventKind.RUNBOOK:
      return (
        <p className="runbook-saved">
          ≡ {ev.text} · <a href="#runbooks">Runbooks</a>
        </p>
      );
    case EventKind.DONE: {
      const u = ev.usage;
      const input = u ? u.inputTokens + u.cacheReadTokens + u.cacheWriteTokens : 0n;
      return (
        <p className="muted turn-end">
          {ev.text === "cancelled" ? "Stopped · " : ev.text === "max_tokens" ? "Hit the output limit · " : ""}
          {ev.model}
          {u && ` · ${input.toLocaleString()} in (${u.cacheReadTokens.toLocaleString()} cached) · ${u.outputTokens.toLocaleString()} out`}
        </p>
      );
    }
    default:
      return null;
  }
}

function ToolCard({
  tool,
  waiting,
  onRespond,
}: {
  tool: ToolCall;
  waiting: boolean;
  onRespond: (callId: string, approve: boolean, always?: boolean) => Promise<void>;
}) {
  const { call, approval, result } = tool;
  const pending = waiting && call.decision === Decision.ASK && !approval && !result;
  const denied = approval?.decision === Decision.DENY || call.decision === Decision.DENY;
  const [responding, setResponding] = useState(false);

  async function answer(approve: boolean, always = false) {
    setResponding(true);
    await onRespond(call.callId, approve, always);
    setResponding(false);
  }

  return (
    <details
      className={(pending ? "tool pending" : "tool") + (call.viaSession ? " delegated" : "")}
      open={pending || undefined}
    >
      <summary>
        {call.viaSession && <span className="via">{viaLabel(call)}</span>}
        <span className="tool-name">{call.tool}</span>
        <code className="tool-arg">{summarize(call.inputJson)}</code>
        <span className={result?.isError || denied ? "tool-state bad" : "tool-state"}>
          {pending ? "needs approval" : denied ? "denied" : result ? (result.isError ? "failed" : "done") : "running"}
        </span>
      </summary>
      <pre>{pretty(call.inputJson)}</pre>
      {result && <pre className={result.isError ? "tool-out bad" : "tool-out"}>{result.text}</pre>}
      {pending && (
        <div className="actions">
          <button type="button" disabled={responding} onClick={() => void answer(true)}>
            Allow
          </button>
          <button type="button" className="secondary" disabled={responding} onClick={() => void answer(true, true)}>
            Always allow {call.tool}
          </button>
          <button type="button" className="secondary danger" disabled={responding} onClick={() => void answer(false)}>
            Deny
          </button>
        </div>
      )}
    </details>
  );
}

function Composer({
  placeholder,
  busy,
  onSend,
  onStop,
}: {
  placeholder: string;
  busy: boolean;
  onSend: (text: string) => Promise<void>;
  onStop?: () => Promise<void>;
}) {
  const [text, setText] = useState("");
  const [sending, setSending] = useState(false);

  async function submit(e?: FormEvent) {
    e?.preventDefault();
    const t = text.trim();
    if (!t || busy || sending) return;
    setSending(true);
    try {
      await onSend(t);
      setText("");
    } catch {
      // The caller shows the error; keep the draft.
    } finally {
      setSending(false);
    }
  }

  function onKey(e: KeyboardEvent<HTMLTextAreaElement>) {
    if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void submit();
    }
  }

  return (
    <form className="composer" onSubmit={submit}>
      <textarea
        value={text}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={onKey}
        placeholder={placeholder}
        rows={3}
        autoFocus
      />
      {busy && onStop ? (
        <button type="button" className="secondary" onClick={() => void onStop()}>
          Stop
        </button>
      ) : (
        <button type="submit" disabled={sending || !text.trim()}>
          Send
        </button>
      )}
    </form>
  );
}

/** clientName returns the MCP client driving a session ("mcp:<client>" models), or undefined. */
function clientName(model: string): string | undefined {
  if (model === "mcp") return "";
  return model.startsWith("mcp:") ? model.slice(4) : undefined;
}
