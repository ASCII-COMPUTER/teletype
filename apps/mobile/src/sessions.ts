// Session logic with no React Native in it, so it runs under node --test: merging the
// session lists of several nodes, finding tool calls that wait for approval, and
// folding events into a timeline.

import { Decision, EventKind, type Session, type SessionEvent, SessionStatus } from "@teletype/proto";

/** A session, and the node to call about it. */
export interface Listed {
  session: Session;
  /** The node to send its RPCs to: the one running it when we can reach it. */
  via: string;
}

function millis(s: Session): number {
  const t = s.updatedAt ?? s.createdAt;
  return t ? Number(t.seconds) * 1000 + Math.floor(t.nanos / 1e6) : 0;
}

/**
 * Merges the session lists of several nodes. A node lists its own sessions and the
 * ones it started elsewhere, so a session can show up twice; the running node's
 * copy wins, and calls go to it if it answered.
 */
export function mergeSessions(lists: { nodeId: string; sessions: Session[] }[]): Listed[] {
  const answered = new Set(lists.map((l) => l.nodeId));
  const best = new Map<string, { s: Session; from: string; own: boolean }>();
  for (const { nodeId, sessions } of lists) {
    for (const s of sessions) {
      const own = s.nodeId === nodeId;
      const prev = best.get(s.id);
      if (!prev || (own && !prev.own) || (own === prev.own && millis(s) > millis(prev.s))) best.set(s.id, { s, from: nodeId, own });
    }
  }
  return [...best.values()]
    .map(({ s, from, own }) => ({ session: s, via: own || !answered.has(s.nodeId) ? from : s.nodeId }))
    .sort((a, b) => millis(b.session) - millis(a.session));
}

/** Whether a session is waiting for the user. */
export function isWaiting(s: Session): boolean {
  return s.status === SessionStatus.WAITING;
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

export type ToolCall = { call: SessionEvent; approval?: SessionEvent; result?: SessionEvent };
export type Item = { type: "event"; ev: SessionEvent } | { type: "tool"; tool: ToolCall };

/** Folds approvals and results into the tool call they belong to. Live-only events are left out. */
export function timeline(events: SessionEvent[]): Item[] {
  const items: Item[] = [];
  const calls = new Map<string, ToolCall>();
  for (const ev of events) {
    if (ev.kind === EventKind.TEXT_DELTA || ev.kind === EventKind.THINKING_DELTA) continue;
    if (ev.kind === EventKind.TOOL_CALL) {
      const tool: ToolCall = { call: ev };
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

/** Whether a folded tool call still waits for an answer. */
export function isPending(t: ToolCall, pending: ReadonlySet<string>): boolean {
  return t.call.decision === Decision.ASK && !t.approval && !t.result && pending.has(t.call.callId);
}

/** The most telling field of a tool call's input, for a one-line summary. */
export function summarize(input: string): string {
  try {
    const v = JSON.parse(input) as Record<string, unknown>;
    if (typeof v.to === "string" && (typeof v.task === "string" || typeof v.tool === "string")) {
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

export function pretty(input: string): string {
  try {
    return JSON.stringify(JSON.parse(input), null, 2);
  } catch {
    return input;
  }
}

export function statusLabel(s: SessionStatus | undefined): string {
  switch (s) {
    case SessionStatus.RUNNING:
      return "working";
    case SessionStatus.WAITING:
      return "needs approval";
    default:
      return "idle";
  }
}

/** "@gpu on server" for an event mirrored from a delegated session. */
export function viaLabel(ev: SessionEvent): string {
  if (!ev.viaSpecialist) return "";
  return ev.viaNode ? `@${ev.viaSpecialist} on ${ev.viaNode}` : `@${ev.viaSpecialist}`;
}

/** Who a session runs as. */
export function who(s: Session): string {
  return s.specialist ? `@${s.specialist}` : "agent";
}

/** "now", "5m", "3h", "2d". */
export function ago(s: Session, now = Date.now()): string {
  const secs = Math.max(0, Math.round((now - millis(s)) / 1000));
  if (secs < 60) return "now";
  if (secs < 3600) return `${Math.floor(secs / 60)}m`;
  if (secs < 86400) return `${Math.floor(secs / 3600)}h`;
  return `${Math.floor(secs / 86400)}d`;
}
