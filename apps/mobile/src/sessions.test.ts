import assert from "node:assert/strict";
import { test } from "node:test";

import { create } from "@bufbuild/protobuf";
import { timestampFromMs } from "@bufbuild/protobuf/wkt";
import { Decision, EventKind, SessionEventSchema, SessionSchema, SessionStatus } from "@teletype/proto";

import { ago, isPending, mergeSessions, pendingCalls, summarize, timeline } from "./sessions.ts";

const session = (id: string, nodeId: string, updated: number, status = SessionStatus.IDLE) =>
  create(SessionSchema, { id, nodeId, status, updatedAt: timestampFromMs(updated) });

const ev = (kind: EventKind, callId = "", decision = Decision.UNSPECIFIED) => create(SessionEventSchema, { kind, callId, decision });

test("mergeSessions", () => {
  const merged = mergeSessions([
    // a lists its own session s1 and s2, which it started on b (a stale copy).
    { nodeId: "a", sessions: [session("s1", "a", 1000), session("s2", "b", 2000), session("s3", "c", 500)] },
    { nodeId: "b", sessions: [session("s2", "b", 3000, SessionStatus.WAITING), session("s4", "b", 100)] },
  ]);
  assert.deepEqual(
    merged.map((l) => [l.session.id, l.via]),
    [
      ["s2", "b"], // the running node's copy, newest first
      ["s1", "a"],
      ["s3", "a"], // c didn't answer: go through the node that started it
      ["s4", "b"],
    ],
  );
  assert.equal(merged[0]!.session.status, SessionStatus.WAITING);
  // A stale copy from the starting node never replaces the running node's.
  const again = mergeSessions([
    { nodeId: "b", sessions: [session("s2", "b", 1000)] },
    { nodeId: "a", sessions: [session("s2", "b", 9000)] },
  ]);
  assert.equal(again[0]!.via, "b");
  assert.equal(Number(again[0]!.session.updatedAt!.seconds), 1);
});

test("pendingCalls", () => {
  const events = [
    ev(EventKind.USER),
    ev(EventKind.TOOL_CALL, "c1", Decision.ASK),
    ev(EventKind.TOOL_CALL, "c2", Decision.ALLOW),
    ev(EventKind.APPROVAL, "c1", Decision.ALLOW),
    ev(EventKind.TOOL_CALL, "c3", Decision.ASK),
    ev(EventKind.TOOL_CALL, "sub/c9", Decision.ASK), // mirrored from a delegated session
  ];
  assert.deepEqual(
    pendingCalls(events).map((e) => e.callId),
    ["c3", "sub/c9"],
  );
  // A finished turn answers nothing more.
  assert.deepEqual(pendingCalls([...events, ev(EventKind.DONE)]), []);
  assert.deepEqual(pendingCalls([...events, ev(EventKind.DONE), ev(EventKind.TOOL_CALL, "c4", Decision.ASK)]).length, 1);
});

test("timeline", () => {
  const events = [
    ev(EventKind.USER),
    ev(EventKind.TEXT_DELTA),
    ev(EventKind.TOOL_CALL, "c1", Decision.ASK),
    ev(EventKind.APPROVAL, "c1", Decision.ALLOW),
    ev(EventKind.TOOL_RESULT, "c1"),
    ev(EventKind.TOOL_CALL, "c2", Decision.ASK),
    ev(EventKind.ASSISTANT),
  ];
  const items = timeline(events);
  assert.deepEqual(
    items.map((i) => i.type),
    ["event", "tool", "tool", "event"],
  );
  const [, t1, t2] = items;
  assert.ok(t1?.type === "tool" && t1.tool.approval && t1.tool.result);
  const pending = new Set(pendingCalls(events).map((e) => e.callId));
  assert.ok(t1?.type === "tool" && !isPending(t1.tool, pending));
  assert.ok(t2?.type === "tool" && isPending(t2.tool, pending));
});

test("summarize", () => {
  assert.equal(summarize(`{"command":"ls -la"}`), "ls -la");
  assert.equal(summarize(`{"to":"gpu","task":"train it"}`), "@gpu: train it");
  assert.equal(summarize(`{"to":"gpu","tool":"shell","input":{"command":"nvidia-smi"}}`), "@gpu · shell nvidia-smi");
  assert.equal(summarize(`{"path`), `{"path`);
});

test("ago", () => {
  const s = session("s", "a", 1_000_000);
  assert.equal(ago(s, 1_000_000 + 30_000), "now");
  assert.equal(ago(s, 1_000_000 + 5 * 60_000), "5m");
  assert.equal(ago(s, 1_000_000 + 3 * 3600_000), "3h");
  assert.equal(ago(s, 1_000_000 + 2 * 86400_000), "2d");
});
