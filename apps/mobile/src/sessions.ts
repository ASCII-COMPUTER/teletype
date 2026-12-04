// Session logic with no React Native in it, so it runs under node --test: finding tool
// calls that wait for approval, and folding a session's events into a timeline.

import { Decision, EventKind, type SessionEvent } from "@teletype/proto";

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

/** "@gpu on server" for an event mirrored from a delegated session. */
export function viaLabel(ev: SessionEvent): string {
  if (!ev.viaSpecialist) return "";
  return ev.viaNode ? `@${ev.viaSpecialist} on ${ev.viaNode}` : `@${ev.viaSpecialist}`;
}
