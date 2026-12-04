// Shared pieces of the UI: icons, avatars, time formatting, a session's timeline
// (tool calls, approvals, events) and the composer.

import { useEffect, useRef, useState, type FormEvent, type KeyboardEvent, type ReactNode, type Ref } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { Timestamp } from "@bufbuild/protobuf/wkt";
import { Decision, EventKind, type SessionEvent } from "@teletype/proto";

export function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : err instanceof Error ? err.message : String(err);
}

// --- Time ---

export function tsDate(t?: Timestamp): Date | undefined {
  return t ? new Date(Number(t.seconds) * 1000 + Math.floor(t.nanos / 1e6)) : undefined;
}

/** ago is a short relative time: "now", "5m", "3h", "2d", or a date. */
export function ago(d?: Date): string {
  if (!d) return "";
  const s = (Date.now() - d.getTime()) / 1000;
  if (s < 60) return "now";
  if (s < 3600) return `${Math.floor(s / 60)}m`;
  if (s < 86400) return `${Math.floor(s / 3600)}h`;
  if (s < 7 * 86400) return `${Math.floor(s / 86400)}d`;
  return d.toLocaleDateString(undefined, { month: "short", day: "numeric" });
}

/** clock is a time of day today, or a date and time before today. */
export function clock(d?: Date): string {
  if (!d) return "";
  const today = new Date().toDateString() === d.toDateString();
  return today
    ? d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" })
    : d.toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

export function duration(ms: number): string {
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  return m < 60 ? `${m}m ${s % 60}s` : `${Math.floor(m / 60)}h ${m % 60}m`;
}

// --- Icons and avatars ---

const ICONS = {
  inbox: (
    <>
      <path d="M3 13l3-8h12l3 8v6H3z" />
      <path d="M3 13h5l1 3h6l1-3h5" />
    </>
  ),
  working: (
    <>
      <circle cx="12" cy="12" r="8" />
      <path d="M12 7v5l3 2" />
    </>
  ),
  done: <path d="M5 12.5l4.5 4.5L19 7.5" />,
  board: (
    <>
      <rect x="3.5" y="4.5" width="17" height="15" rx="2" />
      <path d="M8 9h8M8 13h5" />
    </>
  ),
  agents: (
    <>
      <circle cx="9" cy="8.5" r="3.5" />
      <path d="M2.5 20c.8-3.6 3.4-5.5 6.5-5.5s5.7 1.9 6.5 5.5" />
      <path d="M16 5a3.5 3.5 0 010 7M18 15c1.9.7 3.1 2.3 3.5 5" />
    </>
  ),
  machines: (
    <>
      <rect x="3" y="4" width="18" height="12" rx="2" />
      <path d="M8 20h8M12 16v4" />
    </>
  ),
  runbooks: (
    <>
      <path d="M5 4h11l3 3v13H5z" />
      <path d="M9 9h6M9 13h6M9 17h4" />
    </>
  ),
  plus: <path d="M12 5v14M5 12h14" />,
  search: (
    <>
      <circle cx="11" cy="11" r="6.5" />
      <path d="M20 20l-4.2-4.2" />
    </>
  ),
  back: <path d="M15 5l-7 7 7 7" />,
  up: <path d="M12 19V5M6 11l6-6 6 6" />,
  more: (
    <>
      <circle cx="5" cy="12" r="1.2" />
      <circle cx="12" cy="12" r="1.2" />
      <circle cx="19" cy="12" r="1.2" />
    </>
  ),
  stop: <rect x="7" y="7" width="10" height="10" rx="2" />,
  pin: <path d="M9 4h6l-1 6 3 3H7l3-3zM12 13v7" />,
} as const;

export type IconName = keyof typeof ICONS;

export function Icon({ name }: { name: IconName }) {
  return (
    <svg className="ic" viewBox="0 0 24 24" aria-hidden="true">
      {ICONS[name]}
    </svg>
  );
}

/** initials for an avatar: "@ops" → "OP", "site-reliability" → "SR", "general" → "G". */
export function initials(name: string): string {
  const s = name.replace(/^@/, "").trim();
  if (!s || s.toLowerCase() === "general") return "G";
  if (s.toLowerCase() === "board") return "B";
  const parts = s.split(/[-_\s.]+/).filter(Boolean);
  return (parts.length > 1 ? parts[0]![0]! + parts[1]![0]! : s.slice(0, 2)).toUpperCase();
}

export function Avatar({ text, online, size = "md", me }: { text: string; online?: boolean; size?: "sm" | "md" | "lg" | "xl"; me?: boolean }) {
  return (
    <span className={`av av-${size}${online ? " on" : ""}${me ? " me" : ""}`} aria-hidden="true">
      {text}
    </span>
  );
}

/** Menu is a "···" button with a small popover of actions. */
export function Menu({ items, label = "More" }: { items: { label: string; onClick: () => void; disabled?: boolean; danger?: boolean }[]; label?: string }) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      if (!ref.current?.contains(e.target as Node)) setOpen(false);
    };
    const esc = (e: globalThis.KeyboardEvent) => e.key === "Escape" && setOpen(false);
    document.addEventListener("mousedown", close);
    document.addEventListener("keydown", esc);
    return () => {
      document.removeEventListener("mousedown", close);
      document.removeEventListener("keydown", esc);
    };
  }, [open]);
  return (
    <div className="menu" ref={ref}>
      <button type="button" className="ghost icon-only" aria-label={label} aria-expanded={open} onClick={() => setOpen((o) => !o)}>
        <Icon name="more" />
      </button>
      {open && (
        <div className="menu-pop" role="menu">
          {items.map((it) => (
            <button
              key={it.label}
              type="button"
              role="menuitem"
              className={it.danger ? "danger" : undefined}
              disabled={it.disabled}
              onClick={() => {
                setOpen(false);
                it.onClick();
              }}
            >
              {it.label}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

// --- A session's timeline ---

// summarize picks the most telling field of a tool call's input for a one-line header.
export function summarize(input: string): string {
  try {
    const v = JSON.parse(input) as Record<string, unknown>;
    if (typeof v.to === "string" && (typeof v.task === "string" || typeof v.tool === "string")) {
      // delegate: who, and what
      return typeof v.task === "string" ? `@${v.to}: ${v.task}` : `@${v.to} · ${String(v.tool)} ${summarize(JSON.stringify(v.input ?? {}))}`;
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

export type ToolCall = { call: SessionEvent; approval?: SessionEvent; result?: SessionEvent };
export type Item = { type: "event"; ev: SessionEvent } | { type: "tool"; tool: ToolCall };

// timeline folds approvals and results into the tool call they belong to.
export function timeline(events: SessionEvent[]): Item[] {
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

/**
 * The tool calls in a session's history that still wait for approval: asked in the
 * current turn and not yet answered.
 */
export function pendingCalls(events: SessionEvent[]): SessionEvent[] {
  const pending = new Map<string, SessionEvent>();
  for (const ev of events) {
    switch (ev.kind) {
      case EventKind.TOOL_CALL:
        if (ev.decision === Decision.ASK) pending.set(ev.callId, ev);
        break;
      case EventKind.APPROVAL:
      case EventKind.TOOL_RESULT:
        pending.delete(ev.callId);
        break;
      case EventKind.DONE:
      case EventKind.ERROR:
        pending.clear(); // the turn ended; nothing it asked can be answered now
        break;
    }
  }
  return [...pending.values()];
}

export function isPending(tool: ToolCall, waiting: boolean): boolean {
  const { call, approval, result } = tool;
  return waiting && call.decision === Decision.ASK && !approval && !result;
}

export function EventView({ ev }: { ev: SessionEvent }) {
  switch (ev.kind) {
    case EventKind.USER:
      return <div className="ev-msg user">{ev.text}</div>;
    case EventKind.ASSISTANT:
      if (ev.viaSession) {
        return (
          <div className="ev-msg delegated">
            <span className="via">{viaLabel(ev)}</span> {ev.text}
          </div>
        );
      }
      return <div className="ev-msg">{ev.text}</div>;
    case EventKind.DELEGATION:
      return (
        <p className="ev-note">
          ⇢ <span className="via">{viaLabel(ev)}</span> {ev.text === "tool" ? "is running the call" : "is working on it"}
        </p>
      );
    case EventKind.THINKING:
      return (
        <details className="ev-thinking">
          <summary>Thinking</summary>
          <p>{ev.text}</p>
        </details>
      );
    case EventKind.ERROR:
      return <p className="error">Error: {ev.text}</p>;
    case EventKind.RUNBOOK:
      return (
        <p className="ev-note">
          Saved a runbook: {ev.text} · <a href="#runbooks">Runbooks</a>
        </p>
      );
    case EventKind.DONE: {
      const u = ev.usage;
      const input = u ? u.inputTokens + u.cacheReadTokens + u.cacheWriteTokens : 0n;
      return (
        <p className="ev-note">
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

type Respond = (callId: string, approve: boolean, always?: boolean) => Promise<void>;

/** ToolCard is one tool call in a work log: what ran, and what came back. */
export function ToolCard({ tool }: { tool: ToolCall }) {
  const { call, approval, result } = tool;
  const denied = approval?.decision === Decision.DENY || call.decision === Decision.DENY;
  const state = denied ? "denied" : result ? (result.isError ? "failed" : "") : "running";
  return (
    <details className={"tool" + (call.viaSession ? " delegated" : "")}>
      <summary>
        {call.viaSession && <span className="via">{viaLabel(call)}</span>}
        <span className="tool-name">{call.tool}</span>
        <code className="tool-arg">{summarize(call.inputJson)}</code>
        {state && <span className={state === "running" ? "tool-state" : "tool-state bad"}>{state}</span>}
      </summary>
      <pre>{pretty(call.inputJson)}</pre>
      {result && <pre className={result.isError ? "tool-out bad" : "tool-out"}>{result.text}</pre>}
    </details>
  );
}

/** ApprovalCard asks the user to allow a tool call: the exact command, then allow or deny. */
export function ApprovalCard({ tool, who, where, onRespond }: { tool: ToolCall; who: string; where?: string; onRespond: Respond }) {
  const { call } = tool;
  const [responding, setResponding] = useState(false);
  const short = summarize(call.inputJson);
  const full = pretty(call.inputJson);

  async function answer(approve: boolean, always = false) {
    setResponding(true);
    try {
      await onRespond(call.callId, approve, always);
    } finally {
      setResponding(false);
    }
  }

  return (
    <div className="appr">
      <div className="appr-q">
        <b>{call.viaSession ? viaLabel(call) : who}</b> wants to run <b>{call.tool}</b>
        {where && !call.viaSession && (
          <>
            {" "}
            on <b>{where}</b>
          </>
        )}
      </div>
      <pre>{short === call.inputJson ? full : short}</pre>
      {short !== call.inputJson && full.includes("\n") && (
        <details className="appr-full">
          <summary>Full input</summary>
          <pre>{full}</pre>
        </details>
      )}
      <div className="appr-b">
        <button type="button" className="pri" disabled={responding} onClick={() => void answer(true)}>
          Allow once
        </button>
        <button type="button" className="ghost" disabled={responding} onClick={() => void answer(true, true)}>
          Always allow {call.tool}
        </button>
        <button type="button" className="deny" disabled={responding} onClick={() => void answer(false)}>
          Deny
        </button>
      </div>
    </div>
  );
}

/** Composer is the dock at the bottom of a thread: a message box, chips saying where it goes, send. */
export function Composer({
  placeholder,
  busy,
  onSend,
  onStop,
  inputRef,
  autoFocus = true,
  chips,
}: {
  placeholder: string;
  busy: boolean;
  onSend: (text: string) => Promise<void>;
  onStop?: () => Promise<void>;
  inputRef?: Ref<HTMLTextAreaElement>;
  autoFocus?: boolean;
  chips?: ReactNode;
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
    <form className="dock" onSubmit={submit}>
      <textarea
        value={text}
        onChange={(e) => setText(e.target.value)}
        onKeyDown={onKey}
        placeholder={placeholder}
        rows={2}
        autoFocus={autoFocus}
        ref={inputRef}
        aria-label="Message"
      />
      <div className="dock-row">
        {chips}
        {busy && onStop ? (
          <button type="button" className="ghost dock-stop" onClick={() => void onStop()}>
            <Icon name="stop" />
            Stop
          </button>
        ) : (
          <button type="submit" className="send" disabled={sending || busy || !text.trim()} aria-label="Send" title="Send (Enter)">
            <Icon name="up" />
          </button>
        )}
      </div>
    </form>
  );
}
