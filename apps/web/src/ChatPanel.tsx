import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent } from "react";
import { Code, ConnectError } from "@connectrpc/connect";
import { Decision, EventKind, SessionStatus, type Session, type SessionEvent } from "@teletype/proto";
import { agentClient } from "./api.ts";

function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : String(err);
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
    for (const k of ["command", "path", "query", "kind"]) {
      if (typeof v[k] === "string") return v[k] as string;
    }
  } catch {
    // Not JSON (e.g. truncated input); show it raw.
  }
  return input;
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

export function ChatPanel() {
  const [sessions, setSessions] = useState<Session[]>([]);
  const [selected, setSelected] = useState<string>();
  const [defaultModel, setDefaultModel] = useState("");
  const [providers, setProviders] = useState<string[]>([]);
  const [model, setModel] = useState("");
  const [error, setError] = useState<string>();

  const loadSessions = useCallback(async () => {
    try {
      const res = await agentClient.listSessions({ limit: 50 });
      setSessions(res.sessions);
    } catch (err) {
      setError(errorText(err));
    }
  }, []);

  useEffect(() => {
    void loadSessions();
    agentClient
      .listModels({})
      .then((res) => {
        setDefaultModel(res.defaultModel);
        setProviders(res.providers);
        setModel((m) => m || res.defaultModel);
      })
      .catch((err: unknown) => setError(errorText(err)));
    const timer = setInterval(() => void loadSessions(), 5000);
    return () => clearInterval(timer);
  }, [loadSessions]);

  const onSession = useCallback((s: Session) => {
    setSessions((list) => {
      const rest = list.filter((x) => x.id !== s.id);
      return [s, ...rest];
    });
  }, []);

  async function create(text?: string): Promise<string | undefined> {
    try {
      const res = await agentClient.createSession({ model: model.trim() });
      if (!res.session) return undefined;
      onSession(res.session);
      setSelected(res.session.id);
      setError(undefined);
      if (text) await agentClient.sendMessage({ sessionId: res.session.id, text });
      return res.session.id;
    } catch (err) {
      setError(errorText(err));
      return undefined;
    }
  }

  return (
    <div className="chat">
      <aside className="panel chat-side">
        <form
          className="new-chat"
          onSubmit={(e) => {
            e.preventDefault();
            void create();
          }}
        >
          <label>
            Model
            <input
              value={model}
              onChange={(e) => setModel(e.target.value)}
              placeholder={defaultModel}
              list="providers"
              spellCheck={false}
            />
            <datalist id="providers">
              {providers.map((p) => (
                <option key={p} value={`${p}:`} />
              ))}
            </datalist>
          </label>
          <button type="submit">New chat</button>
        </form>
        {error && <p className="error">{error}</p>}
        <h2>Sessions</h2>
        {sessions.length === 0 ? (
          <p className="muted">No sessions yet.</p>
        ) : (
          <ul className="sessions">
            {sessions.map((s) => (
              <li key={s.id}>
                <button
                  type="button"
                  className={s.id === selected ? "session active" : "session"}
                  onClick={() => setSelected(s.id)}
                >
                  <span className="session-title">{s.title || "Untitled"}</span>
                  <span className="session-meta">
                    <span className={s.status === SessionStatus.IDLE ? "dot dot-idle" : "dot"} />
                    {statusLabel(s.status)} · {s.model}
                  </span>
                </button>
              </li>
            ))}
          </ul>
        )}
      </aside>
      <section className="panel chat-main">
        {selected ? (
          <Conversation key={selected} sessionId={selected} onSession={onSession} />
        ) : (
          <Composer
            placeholder={`Ask anything. Runs on this node with ${model || defaultModel || "the default model"}.`}
            busy={false}
            onSend={async (text) => {
              await create(text);
            }}
          />
        )}
      </section>
    </div>
  );
}

function Conversation({ sessionId, onSession }: { sessionId: string; onSession: (s: Session) => void }) {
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
        <div className="chat-title">{session?.title || "New session"}</div>
        <div className="muted chat-sub">
          {session ? (
            <>
              {session.model} · <code>{session.workdir}</code> · {statusLabel(session.status)}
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
        placeholder="Reply…"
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
      return <div className="msg assistant">{ev.text}</div>;
    case EventKind.THINKING:
      return (
        <details className="thinking">
          <summary>Thinking</summary>
          <p>{ev.text}</p>
        </details>
      );
    case EventKind.ERROR:
      return <p className="error">Error: {ev.text}</p>;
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
    <details className={pending ? "tool pending" : "tool"} open={pending || undefined}>
      <summary>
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
