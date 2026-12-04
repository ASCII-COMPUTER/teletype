// Inbox logic with no React Native in it, so it runs under node --test: which box a
// thread shows in, who works on it, and lining up a thread's replies with the work
// (session turns) behind each.

import { Box, EventKind, type SessionEvent, SessionStatus, type Thread, type ThreadMessage } from "@teletype/proto";

export type Folder = "inbox" | "working" | "board" | "done";

/** The boxes. What needs you (approvals, failures) is at the top of the Inbox, not a box of its own. */
export const FOLDERS: { id: Folder; label: string }[] = [
  { id: "inbox", label: "Inbox" },
  { id: "working", label: "Working" },
  { id: "board", label: "Board" },
  { id: "done", label: "Done" },
];

/** How long a board pick stays on the Board, under Picked. */
const PICKED_MS = 2 * 24 * 3600 * 1000;

function ms(ts: Thread["createdAt"]): number {
  return ts ? Number(ts.seconds) * 1000 + Math.floor(ts.nanos / 1e6) : 0;
}

export function inFolder(t: Thread, f: Folder, now = Date.now()): boolean {
  switch (f) {
    case "inbox":
      return t.box === Box.INBOX || t.box === Box.NEEDS_YOU;
    case "working":
      return t.box === Box.WORKING;
    case "board":
      return t.box === Box.BOARD || (!!t.to?.board && t.box !== Box.DONE && now - ms(t.createdAt) < PICKED_MS);
    case "done":
      return t.box === Box.DONE;
  }
}

/** The threads in a box; in the inbox, what needs you comes first. */
export function threadsIn(threads: Thread[], f: Folder): Thread[] {
  const list = threads.filter((t) => inFolder(t, f));
  if (f === "inbox") list.sort((a, b) => Number(b.box === Box.NEEDS_YOU) - Number(a.box === Box.NEEDS_YOU));
  return list;
}

/** Who works on a thread: "@ops", "general", or "board" before a pick, and on which node. */
export function agentOf(t: Thread): { agent: string; node: string } {
  if (t.box === Box.BOARD && !t.session) return { agent: "board", node: "" };
  const spec = t.session?.specialist || t.to?.specialist || "";
  return { agent: spec ? `@${spec}` : "general", node: t.session?.nodeName || t.to?.nodeName || "" };
}

/** A name for an agent from agentOf. */
export function whoLabel(agent: string): string {
  return agent === "general" ? "General" : agent === "board" ? "Board" : agent;
}

/** A short state label for the list, if the thread isn't just sitting in the inbox. */
export function chipOf(t: Thread): "" | "Approve" | "Failed" | "Needs you" | "Working" | "Board" {
  switch (t.box) {
    case Box.NEEDS_YOU:
      if (t.session?.status === SessionStatus.WAITING) return "Approve";
      return t.outcome === "error" ? "Failed" : "Needs you";
    case Box.WORKING:
      return "Working";
    case Box.BOARD:
      return "Board";
  }
  return "";
}

/** The list line: in the Board box, why the board picked who it did; else the summary. */
export function lineOf(t: Thread, f: Folder): string {
  if (f === "board" && t.box !== Box.BOARD && t.assigned?.by === "board" && t.assigned.reason) return `Picked: ${t.assigned.reason}`;
  return t.summary;
}

/** The list in a box, grouped: in the inbox, "Needs you" then "Replies"; on the board, waiting then picked. */
export function groupsOf(list: Thread[], f: Folder): { label: string; threads: Thread[] }[] {
  if (f === "board") {
    return [
      { label: "Waiting for an agent", threads: list.filter((t) => t.box === Box.BOARD) },
      { label: "Picked", threads: list.filter((t) => t.box !== Box.BOARD) },
    ].filter((g) => g.threads.length > 0);
  }
  if (f !== "inbox") return list.length ? [{ label: "", threads: list }] : [];
  return [
    { label: "Needs you", threads: list.filter((t) => t.box === Box.NEEDS_YOU) },
    { label: "Replies", threads: list.filter((t) => t.box !== Box.NEEDS_YOU) },
  ].filter((g) => g.threads.length > 0);
}

/** Initials for an avatar: "@ops" → "OP", "site-reliability" → "SR", "general" → "G". */
export function initials(name: string): string {
  const s = name.replace(/^@/, "").trim();
  if (!s || s.toLowerCase() === "general") return "G";
  if (s.toLowerCase() === "board") return "B";
  const parts = s.split(/[-_\s.]+/).filter(Boolean);
  return (parts.length > 1 ? parts[0]![0]! + parts[1]![0]! : s.slice(0, 2)).toUpperCase();
}

/** Whether an agent is on it (running or waiting on an approval). */
export function isWorking(t: Thread): boolean {
  const s = t.session?.status;
  return s === SessionStatus.RUNNING || s === SessionStatus.WAITING;
}

/** "now", "5m", "3h", "2d". */
export function threadAgo(t: Thread, now = Date.now()): string {
  const ts = t.updatedAt ?? t.createdAt;
  const ms = ts ? Number(ts.seconds) * 1000 + Math.floor(ts.nanos / 1e6) : now;
  const secs = Math.max(0, Math.round((now - ms) / 1000));
  if (secs < 60) return "now";
  if (secs < 3600) return `${Math.floor(secs / 60)}m`;
  if (secs < 86400) return `${Math.floor(secs / 3600)}h`;
  return `${Math.floor(secs / 86400)}d`;
}

/**
 * An address typed or picked for To: "@ops", "server", "@ops on server", "general" (the
 * general agent on the node the phone talks to), or empty for the board.
 */
export function parseTo(text: string): { specialist: string; node: string; general: boolean; board: boolean } {
  let specialist = "";
  let general = false;
  const nodes: string[] = [];
  for (const tok of text.trim().split(/\s+/)) {
    if (!tok || tok === "on" || tok === "anyone" || tok === "board") continue;
    if (tok.toLowerCase() === "general") general = true;
    else if (tok.startsWith("@")) specialist = tok.slice(1);
    else nodes.push(tok);
  }
  const node = nodes.join(" ");
  return { specialist, node, general, board: !specialist && !node && !general };
}

/** Splits a session's events into turns, each starting with a user message. */
export function splitTurns(events: SessionEvent[]): SessionEvent[][] {
  const turns: SessionEvent[][] = [];
  let cur: SessionEvent[] | undefined;
  for (const ev of events) {
    if (ev.kind === EventKind.TEXT_DELTA || ev.kind === EventKind.THINKING_DELTA) continue;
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

/**
 * The work shown in a log: a turn without the user's message and (once the turn is
 * over) the final reply, which the thread shows as messages.
 */
export function logEvents(turn: SessionEvent[], live: boolean): SessionEvent[] {
  let out = turn.filter((e) => !(e.kind === EventKind.USER && !e.viaSession));
  if (!live) {
    let last = -1;
    out.forEach((e, i) => {
      if (e.kind === EventKind.ASSISTANT && !e.viaSession) last = i;
    });
    if (last >= 0) out = out.filter((_, i) => i !== last);
  }
  return out;
}

export type Row = { type: "message"; m: ThreadMessage } | { type: "log"; events: SessionEvent[]; node: string };

/**
 * A thread as rows: its messages, each agent reply after the work log of its turn (a
 * session's k-th reply is its k-th turn). replies counts each session's replies, to
 * find the turn in progress.
 */
export function threadRows(messages: ThreadMessage[], turns: Record<string, SessionEvent[][]>): { rows: Row[]; replies: Record<string, number> } {
  const rows: Row[] = [];
  const replies: Record<string, number> = {};
  for (const m of messages) {
    if (m.role === "agent" && m.sessionId) {
      const k = replies[m.sessionId] ?? 0;
      replies[m.sessionId] = k + 1;
      const turn = turns[m.sessionId]?.[k];
      if (turn) {
        const events = logEvents(turn, false);
        if (events.some((e) => e.kind !== EventKind.DONE)) rows.push({ type: "log", events, node: m.nodeName });
      }
    }
    rows.push({ type: "message", m });
  }
  return { rows, replies };
}

/** Drops a trailing "Summary:" line, which the reply shows on top. */
export function stripSummary(body: string, summary: string): string {
  const lines = body.trimEnd().split("\n");
  const last = (lines[lines.length - 1] ?? "").replace(/[*_]/g, "").trim().toLowerCase();
  if (summary && lines.length > 1 && /^(summary|tl;?dr):/.test(last)) return lines.slice(0, -1).join("\n").trimEnd();
  return body;
}
