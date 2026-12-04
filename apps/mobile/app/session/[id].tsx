import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { AppState, FlatList, KeyboardAvoidingView, Platform, Text, TextInput, View } from "react-native";
import { Stack, useLocalSearchParams } from "expo-router";
import { EventKind, type Session, type SessionEvent, SessionStatus } from "@teletype/proto";

import { type Item, isPending, pendingCalls, statusLabel, timeline, who } from "../../src/sessions.ts";
import { agentOn, errorText, usePaired } from "../../src/teletype.tsx";
import { Button, ErrorText, EventView, Muted, styles, ToolCallCard, useTheme } from "../../src/ui.tsx";

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

/** Follows a session live: its history, streaming text, approvals, and a composer. */
export default function SessionScreen() {
  const t = useTheme();
  const params = useLocalSearchParams<{ id: string; node?: string }>();
  const { fleet, resumed } = usePaired();
  const id = params.id;
  const nodeId = params.node || fleet.nodes[0]!.nodeId;
  const [session, setSession] = useState<Session>();
  const [events, setEvents] = useState<SessionEvent[]>([]);
  const [live, setLive] = useState("");
  const [error, setError] = useState<string>();
  const [text, setText] = useState("");
  const [sending, setSending] = useState(false);
  const list = useRef<FlatList<Item>>(null);

  // Loads the history, then watches for new events; reconnects when the link drops.
  useEffect(() => {
    const ctrl = new AbortController();
    let after = 0n;
    void (async () => {
      for (let attempt = 0; !ctrl.signal.aborted; attempt++) {
        try {
          if (!fleet.node(nodeId)) await fleet.refresh();
          const agent = await agentOn(fleet, nodeId);
          if (after === 0n) {
            const res = await agent.getSession({ id }, { signal: ctrl.signal });
            setSession(res.session);
            setEvents(res.events);
            after = res.events.reduce((m, e) => (e.seq > m ? e.seq : m), 0n);
          }
          setError(undefined);
          for await (const r of agent.watch({ sessionId: id, afterSeq: after }, { signal: ctrl.signal })) {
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
        // The app went to the background (and dropped its links): wait for it to return.
        if (AppState.currentState !== "active") return;
        await sleep(Math.min(1000 * 2 ** attempt, 15000));
      }
    })();
    return () => ctrl.abort();
  }, [fleet, id, nodeId, resumed]);

  const items = useMemo(() => timeline(events), [events]);
  const pending = useMemo(() => new Set(pendingCalls(events).map((e) => e.callId)), [events]);
  const running = session?.status === SessionStatus.RUNNING || session?.status === SessionStatus.WAITING;

  const respond = useCallback(
    async (callId: string, approve: boolean, always: boolean) => {
      const agent = await agentOn(fleet, nodeId);
      await agent.respond({ sessionId: id, callId, approve, always });
    },
    [fleet, nodeId, id],
  );

  const send = async () => {
    const msg = text.trim();
    if (!msg) return;
    setSending(true);
    try {
      await (await agentOn(fleet, nodeId)).sendMessage({ sessionId: id, text: msg });
      setText("");
    } catch (e) {
      setError(errorText(e));
    } finally {
      setSending(false);
    }
  };

  const cancel = async () => {
    try {
      await (await agentOn(fleet, nodeId)).cancel({ sessionId: id });
    } catch (e) {
      setError(errorText(e));
    }
  };

  const renderItem = ({ item }: { item: Item }) => {
    if (item.type === "tool") {
      const waiting = isPending(item.tool, pending);
      return (
        <ToolCallCard
          tool={item.tool}
          pending={waiting}
          expanded={waiting}
          onAnswer={(approve, always) => respond(item.tool.call.callId, approve, always)}
        />
      );
    }
    const ev = item.ev;
    switch (ev.kind) {
      case EventKind.USER:
        return <EventView ev={ev} kind="user" />;
      case EventKind.ASSISTANT:
        return <EventView ev={ev} kind="assistant" />;
      case EventKind.THINKING:
        return <EventView ev={ev} kind="thinking" />;
      case EventKind.ERROR:
        return <EventView ev={ev} kind="error" />;
      case EventKind.DELEGATION:
        return <EventView ev={{ ...ev, text: `delegated to @${ev.viaSpecialist}${ev.viaNode ? ` on ${ev.viaNode}` : ""}` }} kind="note" />;
      case EventKind.RUNBOOK:
        return <EventView ev={{ ...ev, text: `runbook: ${ev.text}` }} kind="note" />;
      default:
        return null; // DONE and the like
    }
  };

  return (
    <KeyboardAvoidingView style={styles.screen} behavior={Platform.OS === "ios" ? "padding" : undefined} keyboardVerticalOffset={90}>
      <Stack.Screen options={{ title: session?.title || "Session" }} />
      {session && (
        <View style={{ paddingHorizontal: 16, paddingBottom: 6 }}>
          <Muted>
            {statusLabel(session.status)} · {who(session)} on {session.nodeName} · {session.model}
          </Muted>
        </View>
      )}
      <FlatList
        ref={list}
        style={styles.screen}
        contentContainerStyle={{ paddingHorizontal: 16, paddingBottom: 12 }}
        data={items}
        keyExtractor={(item, i) => (item.type === "tool" ? `t:${item.tool.call.callId}` : `e:${item.ev.seq}:${i}`)}
        renderItem={renderItem}
        onContentSizeChange={() => list.current?.scrollToEnd({ animated: false })}
        ListFooterComponent={
          <>
            {live ? <Text style={{ color: t.text, fontSize: 15, lineHeight: 21, marginVertical: 6 }}>{live}</Text> : null}
            {error ? <ErrorText>{error}</ErrorText> : null}
          </>
        }
      />
      <View style={{ flexDirection: "row", gap: 8, padding: 12, borderTopWidth: 1, borderColor: t.border, backgroundColor: t.bg }}>
        <TextInput
          style={[styles.input, { flex: 1, color: t.text, borderColor: t.border, backgroundColor: t.card, maxHeight: 120 }]}
          value={text}
          onChangeText={setText}
          placeholder={running ? "Working…" : "Message"}
          placeholderTextColor={t.muted}
          multiline
        />
        {running ? (
          <Button title="Stop" kind="secondary" onPress={() => void cancel()} />
        ) : (
          <Button title="Send" onPress={() => void send()} busy={sending} disabled={!text.trim()} />
        )}
      </View>
    </KeyboardAvoidingView>
  );
}
