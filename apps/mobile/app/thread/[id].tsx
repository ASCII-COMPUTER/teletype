import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { AppState, FlatList, KeyboardAvoidingView, Platform, Pressable, Text, TextInput, View } from "react-native";
import { Stack, useLocalSearchParams } from "expo-router";
import { Box, EventKind, type GetThreadResponse, type Session, type SessionEvent, SessionStatus, type ThreadMessage } from "@teletype/proto";

import { type Item, isPending, pendingCalls, timeline } from "../../src/sessions.ts";
import { errorText, inboxOn, usePaired } from "../../src/teletype.tsx";
import { agentOf, initials, logEvents, type Row, splitTurns, stripSummary, threadRows, whoLabel } from "../../src/threads.ts";
import { Avatar, ErrorText, EventView, Muted, styles, ToolCallCard, useTheme } from "../../src/ui.tsx";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

function when(m: ThreadMessage): string {
  if (!m.time) return "";
  const d = new Date(Number(m.time.seconds) * 1000);
  return d.toDateString() === new Date().toDateString()
    ? d.toLocaleTimeString(undefined, { hour: "2-digit", minute: "2-digit" })
    : d.toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

function ItemView({
  item,
  who,
  pending,
  onAnswer,
}: {
  item: Item;
  who: string;
  pending: ReadonlySet<string>;
  onAnswer: (callId: string, approve: boolean, always: boolean) => Promise<void>;
}) {
  if (item.type === "tool") {
    const waiting = isPending(item.tool, pending);
    return <ToolCallCard tool={item.tool} pending={waiting} who={who} onAnswer={(a, al) => onAnswer(item.tool.call.callId, a, al)} />;
  }
  const ev = item.ev;
  switch (ev.kind) {
    case EventKind.ASSISTANT:
      return <EventView ev={ev} kind="assistant" />;
    case EventKind.THINKING:
      return <EventView ev={ev} kind="thinking" />;
    case EventKind.ERROR:
      return <EventView ev={ev} kind="error" />;
    case EventKind.DELEGATION:
      return <EventView ev={{ ...ev, text: `delegated to @${ev.viaSpecialist}${ev.viaNode ? ` on ${ev.viaNode}` : ""}` }} kind="note" />;
    default:
      return null;
  }
}

/** A turn's work: one line (a bar of steps) until tapped. Pending approvals always show. */
function WorkLog({
  events,
  who,
  live,
  activity,
  pending,
  onAnswer,
}: {
  events: SessionEvent[];
  who: string;
  live?: boolean;
  activity?: string;
  pending: ReadonlySet<string>;
  onAnswer: (callId: string, approve: boolean, always: boolean) => Promise<void>;
}) {
  const t = useTheme();
  const [open, setOpen] = useState(false);
  const items = timeline(events);
  const waiting = items.filter((i) => i.type === "tool" && isPending(i.tool, pending));
  const rest = items.filter((i) => !(i.type === "tool" && isPending(i.tool, pending)));
  const steps = items.filter((i) => i.type === "tool").length;
  const label = live ? (waiting.length ? "Waiting for you" : `Working${activity ? ` · ${activity}` : "…"}`) : `${steps} step${steps === 1 ? "" : "s"}`;
  const bars = Math.max(1, Math.min(steps, 8));
  return (
    <View style={{ marginVertical: 6, marginLeft: 44 }}>
      <Pressable onPress={() => setOpen((o) => !o)} hitSlop={6} disabled={rest.length === 0} style={{ flexDirection: "row", alignItems: "center", gap: 10 }}>
        <View style={{ flexDirection: "row", gap: 3 }}>
          {Array.from({ length: bars }, (_, i) => (
            <View key={i} style={{ width: 12, height: 4, borderRadius: 2, backgroundColor: live && i === bars - 1 ? t.text : t.border2 }} />
          ))}
        </View>
        <Text style={{ color: live ? t.text : t.muted, fontSize: 12.5, flexShrink: 1 }} numberOfLines={1}>
          {label}
        </Text>
        {rest.length > 0 ? <Text style={{ color: t.muted, fontSize: 12.5, textDecorationLine: "underline" }}>{open ? "hide work" : "show work"}</Text> : null}
      </Pressable>
      {open && (
        <View style={{ borderLeftWidth: 1, borderColor: t.border2, paddingLeft: 10, marginTop: 6 }}>
          {rest.map((item, i) => (
            <ItemView key={i} item={item} who={who} pending={pending} onAnswer={onAnswer} />
          ))}
        </View>
      )}
      {waiting.map((item, i) => (
        <ItemView key={`w${i}`} item={item} who={who} pending={pending} onAnswer={onAnswer} />
      ))}
    </View>
  );
}

/** A message; poster names the agent that posted the thread to the board, for its first message. */
function MessageView({ m, poster }: { m: ThreadMessage; poster?: string }) {
  const t = useTheme();
  const me = m.role === "user" && !poster;
  const who = poster ? poster : me ? "You" : m.specialist ? `@${m.specialist}` : "General";
  const bad = m.outcome === "error";
  const body = me ? m.body : stripSummary(m.body, m.summary);
  return (
    <View style={{ flexDirection: "row", gap: 12, marginVertical: 8 }}>
      <Avatar text={me ? "Y" : initials(who)} size={32} />
      <View style={{ flex: 1, minWidth: 0 }}>
        <Text style={{ color: t.muted, fontSize: 12.5 }}>
          <Text style={{ color: t.text, fontWeight: "600" }}>{who}</Text>
          {"  "}
          {poster ? "posted to the board · " : me ? (m.from ? `from ${m.from} · ` : "") : m.nodeName ? `${m.nodeName} · ` : ""}
          {when(m)}
        </Text>
        {!me && m.summary ? (
          <Text style={{ color: bad ? t.danger : t.text, fontWeight: "500", fontSize: 15, lineHeight: 21, marginTop: 2 }} selectable>
            {m.summary}
          </Text>
        ) : null}
        {body.trim() !== m.summary.trim() || me ? (
          <Text style={{ color: me ? t.text : t.mid, fontSize: 15, lineHeight: 21, marginTop: 2 }} selectable>
            {body}
          </Text>
        ) : null}
      </View>
    </View>
  );
}

/** A thread: its messages, the work behind each reply, approvals, and a reply box. */
export default function ThreadScreen() {
  const t = useTheme();
  const params = useLocalSearchParams<{ id: string; node?: string }>();
  const { fleet, resumed, deviceName } = usePaired();
  const id = params.id;
  const [detail, setDetail] = useState<GetThreadResponse>();
  const [session, setSession] = useState<Session>();
  const [events, setEvents] = useState<SessionEvent[]>([]);
  const [past, setPast] = useState<Record<string, SessionEvent[]>>({});
  const [live, setLive] = useState("");
  const [error, setError] = useState<string>();
  const [text, setText] = useState("");
  const [sending, setSending] = useState(false);
  const list = useRef<FlatList<Row | { type: "live" }>>(null);

  const api = useCallback(() => inboxOn(fleet, params.node), [fleet, params.node]);
  const thread = detail?.thread;
  const currentId = thread?.session?.id ?? "";

  const load = useCallback(async () => {
    try {
      const { inbox } = await api();
      const res = await inbox.getThread({ id });
      setDetail(res);
      if (res.thread?.unread) await inbox.setThreadState({ id, read: true });
    } catch (e) {
      setError(errorText(e));
    }
  }, [api, id]);

  useEffect(() => {
    void load();
    const timer = setInterval(() => void load(), 4000);
    return () => clearInterval(timer);
  }, [load, resumed]);

  // The current session, live.
  useEffect(() => {
    setEvents([]);
    if (!currentId) return;
    const ctrl = new AbortController();
    let after = 0n;
    void (async () => {
      for (let attempt = 0; !ctrl.signal.aborted; attempt++) {
        try {
          const { agent } = await api();
          for await (const r of agent.watch({ sessionId: currentId, afterSeq: after }, { signal: ctrl.signal })) {
            attempt = 0;
            if (r.session) setSession(r.session);
            const ev = r.event;
            if (!ev) continue;
            if (ev.kind === EventKind.TEXT_DELTA) setLive((l) => l + ev.text);
            else if (ev.kind === EventKind.THINKING_DELTA) continue;
            else if (ev.seq > after) {
              after = ev.seq;
              setEvents((es) => [...es, ev]);
              if (ev.kind === EventKind.ASSISTANT || ev.kind === EventKind.DONE || ev.kind === EventKind.ERROR) setLive("");
            }
          }
        } catch (e) {
          if (ctrl.signal.aborted) return;
          setError(errorText(e));
        }
        if (AppState.currentState !== "active") return;
        await sleep(Math.min(1000 * 2 ** attempt, 15000));
      }
    })();
    return () => ctrl.abort();
  }, [api, currentId, resumed]);

  // Earlier sessions' work (before a forward), once.
  useEffect(() => {
    for (const a of detail?.assignments ?? []) {
      if (a.sessionId === currentId || a.sessionId in past) continue;
      setPast((p) => ({ ...p, [a.sessionId]: [] }));
      void api()
        .then(({ agent }) => agent.getSession({ id: a.sessionId }))
        .then((res) => setPast((p) => ({ ...p, [a.sessionId]: res.events })))
        .catch(() => undefined);
    }
  }, [api, detail, currentId, past]);

  const turns = useMemo(() => {
    const out: Record<string, SessionEvent[][]> = {};
    for (const [sid, evs] of Object.entries(past)) out[sid] = splitTurns(evs);
    if (currentId) out[currentId] = splitTurns(events);
    return out;
  }, [past, currentId, events]);
  const { rows, replies } = useMemo(() => threadRows(detail?.messages ?? [], turns), [detail, turns]);
  const pending = useMemo(() => new Set(pendingCalls(events).map((e) => e.callId)), [events]);
  const status = session?.status ?? thread?.session?.status;
  const working = status === SessionStatus.RUNNING || status === SessionStatus.WAITING;
  const liveTurn = currentId ? turns[currentId]?.[replies[currentId] ?? 0] : undefined;

  const respond = useCallback(
    async (callId: string, approve: boolean, always: boolean) => {
      const { agent } = await api();
      await agent.respond({ sessionId: currentId, callId, approve, always });
    },
    [api, currentId],
  );

  const reply = async () => {
    const msg = text.trim();
    if (!msg) return;
    setSending(true);
    try {
      const { inbox } = await api();
      await inbox.replyThread({ id, text: msg, from: deviceName || "phone" });
      setText("");
      setError(undefined);
      await load();
    } catch (e) {
      setError(errorText(e));
    } finally {
      setSending(false);
    }
  };

  const stop = async () => {
    try {
      const { agent } = await api();
      await agent.cancel({ sessionId: currentId });
    } catch (e) {
      setError(errorText(e));
    }
  };

  const toggleDone = async () => {
    try {
      const { inbox } = await api();
      await inbox.setThreadState({ id, done: thread?.box !== Box.DONE });
      await load();
    } catch (e) {
      setError(errorText(e));
    }
  };

  const data: (Row | { type: "live" })[] = [...rows, { type: "live" }];
  const { agent, node } = thread ? agentOf(thread) : { agent: "", node: "" };
  const who = whoLabel(agent);
  const model = session?.model || thread?.session?.model || "";
  const onBoard = thread?.box === Box.BOARD;
  const firstMessage = detail?.messages[0];
  const picks = (detail?.assignments ?? []).filter((a) => a.by === "board");

  return (
    <KeyboardAvoidingView style={styles.screen} behavior={Platform.OS === "ios" ? "padding" : undefined} keyboardVerticalOffset={90}>
      <Stack.Screen
        options={{
          title: thread?.subject || "Thread",
          headerRight: () =>
            thread ? (
              <Pressable onPress={() => void toggleDone()} hitSlop={10}>
                <Text style={{ color: t.text, fontSize: 15, fontWeight: "600" }}>{thread.box === Box.DONE ? "Reopen" : "Done"}</Text>
              </Pressable>
            ) : null,
        }}
      />
      {thread && (
        <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 6, paddingHorizontal: 16, paddingBottom: 10, borderBottomWidth: 1, borderColor: t.border }}>
          {[who, node && `on ${node}`, thread.to?.board ? "from the board" : "", model === "claude-code" ? "Claude Code" : model === "codex" ? "Codex" : model, !thread.live && currentId ? "last known state" : ""]
            .filter(Boolean)
            .map((c) => (
              <Text key={c} style={{ color: t.mid, fontSize: 12, borderWidth: 1, borderColor: t.border2, borderRadius: 7, paddingHorizontal: 8, paddingVertical: 1 }}>
                {c}
              </Text>
            ))}
        </View>
      )}
      <FlatList
        ref={list}
        style={styles.screen}
        contentContainerStyle={{ paddingHorizontal: 16, paddingTop: 8, paddingBottom: 12 }}
        data={data}
        keyExtractor={(r, i) => `${r.type}:${i}`}
        onContentSizeChange={() => list.current?.scrollToEnd({ animated: false })}
        renderItem={({ item: r }) => {
          if (r.type === "message") {
            const first = r.m === firstMessage;
            return (
              <>
                <MessageView m={r.m} poster={first && thread?.postedBySession ? thread.from : undefined} />
                {first &&
                  picks.map((a) => (
                    <Text key={a.sessionId} style={{ color: t.muted, fontSize: 12.5, marginLeft: 44, marginBottom: 4 }}>
                      The board picked{" "}
                      <Text style={{ color: t.mid }}>
                        {a.specialist ? `@${a.specialist}` : "the general agent"}
                        {a.nodeName ? ` on ${a.nodeName}` : ""}
                      </Text>
                      {a.reason ? `: ${a.reason}` : ""}
                    </Text>
                  ))}
                {first && onBoard ? (
                  <Text style={{ color: t.text, fontSize: 13, marginLeft: 44, marginVertical: 6 }}>{thread?.summary || "On the board"}</Text>
                ) : null}
              </>
            );
          }
          if (r.type === "log") return <WorkLog events={r.events} who={who} pending={pending} onAnswer={respond} />;
          return (
            <>
              {liveTurn && working && (
                <WorkLog events={logEvents(liveTurn, true)} who={who} live activity={session?.activity} pending={pending} onAnswer={respond} />
              )}
              {working && live ? <Text style={{ color: t.muted, fontSize: 15, lineHeight: 21, marginVertical: 6, marginLeft: 44 }}>{live}</Text> : null}
              {error ? <ErrorText>{error}</ErrorText> : null}
            </>
          );
        }}
      />
      <View style={{ margin: 10, marginTop: 0, borderWidth: 1, borderColor: t.border2, borderRadius: 14, backgroundColor: t.bg, paddingTop: 10, paddingBottom: 8, paddingHorizontal: 12 }}>
        <TextInput
          style={{ color: t.text, fontSize: 15, maxHeight: 120, minHeight: 36, paddingVertical: 2, textAlignVertical: "top" }}
          value={text}
          onChangeText={setText}
          placeholder={working ? `${who || "The agent"} is working…` : onBoard ? "Add to it before an agent picks it up…" : `Reply to ${who || "the agent"}…`}
          placeholderTextColor={t.muted}
          editable={!working}
          multiline
        />
        <View style={{ flexDirection: "row", alignItems: "center", gap: 8, marginTop: 6 }}>
          <Text style={{ color: t.mid, fontSize: 12, backgroundColor: t.raise, borderRadius: 6, paddingHorizontal: 8, paddingVertical: 2, overflow: "hidden" }} numberOfLines={1}>
            ↩ {who}
            {node ? ` on ${node}` : ""}
          </Text>
          <View style={{ flex: 1 }} />
          {working ? (
            <Pressable onPress={() => void stop()} hitSlop={6} style={{ borderWidth: 1, borderColor: t.border2, borderRadius: 8, paddingHorizontal: 12, paddingVertical: 6 }}>
              <Text style={{ color: t.mid, fontSize: 13.5 }}>Stop</Text>
            </Pressable>
          ) : (
            <Pressable
              onPress={() => void reply()}
              disabled={sending || !text.trim()}
              accessibilityRole="button"
              accessibilityLabel="Send"
              style={{ width: 34, height: 34, borderRadius: 9, backgroundColor: t.accent, alignItems: "center", justifyContent: "center", opacity: sending || !text.trim() ? 0.4 : 1 }}
            >
              <Text style={{ color: t.accentText, fontSize: 18, fontWeight: "700", marginTop: -2 }}>↑</Text>
            </Pressable>
          )}
        </View>
      </View>
    </KeyboardAvoidingView>
  );
}
