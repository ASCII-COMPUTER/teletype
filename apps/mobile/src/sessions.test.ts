import assert from "node:assert/strict";
import { test } from "node:test";

import { create } from "@bufbuild/protobuf";
import { Decision, EventKind, SessionEventSchema } from "@teletype/proto";

import { isPending, pendingCalls, summarize, timeline } from "./sessions.ts";

const ev = (kind: EventKind, callId = "", decision = Decision.UNSPECIFIED) => create(SessionEventSchema, { kind, callId, decision });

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
