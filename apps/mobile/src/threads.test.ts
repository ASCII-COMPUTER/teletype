import assert from "node:assert/strict";
import { test } from "node:test";

import { create } from "@bufbuild/protobuf";
import {
  Box,
  EventKind,
  SessionEventSchema,
  SessionSchema,
  SessionStatus,
  ThreadAddressSchema,
  ThreadMessageSchema,
  ThreadSchema,
} from "@teletype/proto";

import { agentOf, chipOf, groupsOf, initials, parseTo, splitTurns, stripSummary, threadRows, threadsIn } from "./threads.ts";

const thread = (id: string, box: Box, status = SessionStatus.IDLE) =>
  create(ThreadSchema, { id, box, session: create(SessionSchema, { id: `s-${id}`, status, specialist: "ops", nodeName: "server" }) });

const ev = (kind: EventKind, text = "", seq = 0) => create(SessionEventSchema, { kind, text, seq: BigInt(seq) });

test("threadsIn puts what needs you first in the inbox", () => {
  const all = [thread("a", Box.INBOX), thread("b", Box.NEEDS_YOU, SessionStatus.WAITING), thread("c", Box.WORKING), thread("d", Box.DONE)];
  assert.deepEqual(threadsIn(all, "inbox").map((t) => t.id), ["b", "a"]);
  assert.deepEqual(threadsIn(all, "needs").map((t) => t.id), ["b"]);
  assert.deepEqual(threadsIn(all, "working").map((t) => t.id), ["c"]);
  assert.equal(chipOf(all[1]!), "Approve");
  assert.equal(chipOf(all[0]!), "");
  assert.deepEqual(agentOf(all[0]!), { agent: "@ops", node: "server" });
  assert.deepEqual(agentOf(create(ThreadSchema, { to: create(ThreadAddressSchema, { nodeName: "desk" }) })), { agent: "general", node: "desk" });
});

test("parseTo", () => {
  assert.deepEqual(parseTo("@ops on server"), { specialist: "ops", node: "server" });
  assert.deepEqual(parseTo("desk"), { specialist: "", node: "desk" });
  assert.deepEqual(parseTo(" general "), { specialist: "", node: "" });
});

test("threadRows lines replies up with their turns", () => {
  const events = [
    ev(EventKind.USER, "check it", 1),
    ev(EventKind.TOOL_CALL, "", 2),
    ev(EventKind.ASSISTANT, "all good", 3),
    ev(EventKind.DONE, "", 4),
    ev(EventKind.USER, "again", 5),
    ev(EventKind.ASSISTANT, "still good", 6),
    ev(EventKind.DONE, "", 7),
    ev(EventKind.USER, "third", 8),
    ev(EventKind.TEXT_DELTA, "wor", 0),
  ];
  const turns = { s1: splitTurns(events) };
  assert.equal(turns.s1.length, 3);
  const msg = (role: string, body: string, sessionId = "") => create(ThreadMessageSchema, { role, body, sessionId, nodeName: "server" });
  const { rows, replies } = threadRows(
    [msg("user", "check it"), msg("agent", "all good", "s1"), msg("user", "again", "s1"), msg("agent", "still good", "s1"), msg("user", "third", "s1")],
    turns,
  );
  // The first reply has a log (a tool call); the second only answered, so it has none.
  assert.deepEqual(
    rows.map((r) => (r.type === "log" ? `log:${r.events.map((e) => e.seq).join(",")}` : r.m.body)),
    ["check it", "log:2,4", "all good", "again", "still good", "third"],
  );
  // The turn in progress is the third.
  assert.equal(replies.s1, 2);
  assert.equal(turns.s1[replies.s1!]![0]!.text, "third");
});

test("stripSummary", () => {
  assert.equal(stripSummary("Did it.\n\n**Summary:** done", "done"), "Did it.");
  assert.equal(stripSummary("Summary: only line", "only line"), "Summary: only line");
  assert.equal(stripSummary("No summary here", ""), "No summary here");
});

test("groupsOf and initials", () => {
  const needs = create(ThreadSchema, { id: "a", box: Box.NEEDS_YOU });
  const reply = create(ThreadSchema, { id: "b", box: Box.INBOX });
  assert.deepEqual(
    groupsOf([needs, reply], "inbox").map((g) => [g.label, g.threads.map((t) => t.id)]),
    [
      ["Needs you", ["a"]],
      ["Replies", ["b"]],
    ],
  );
  assert.deepEqual(groupsOf([reply], "inbox").map((g) => g.label), ["Replies"]);
  assert.deepEqual(groupsOf([], "done"), []);
  assert.equal(initials("@ops"), "OP");
  assert.equal(initials("site-reliability"), "SR");
  assert.equal(initials("general"), "G");
});
