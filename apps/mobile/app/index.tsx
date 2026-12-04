// The inbox: threads with agents, in boxes, Needs you first. Approvals can be answered
// right from the list.

import { useCallback, useEffect, useMemo, useState } from "react";
import { ActivityIndicator, Pressable, RefreshControl, ScrollView, SectionList, Text, View } from "react-native";
import { Redirect, router, Stack, useFocusEffect } from "expo-router";
import { useSafeAreaInsets } from "react-native-safe-area-context";
import { type BoxCounts, type Session, type SessionEvent, SessionStatus, type Thread } from "@teletype/proto";
import type { Fleet } from "@teletype/surface";

import { pendingCalls } from "../src/sessions.ts";
import { errorText, inboxOn, isUnpaired, useFleet, usePaired, useTeletype } from "../src/teletype.tsx";
import { agentOf, chipOf, FOLDERS, type Folder, groupsOf, initials, lineOf, threadAgo, threadsIn, whoLabel } from "../src/threads.ts";
import { Avatar, Button, Card, Dot, ErrorText, Muted, Pill, styles, ToolCallCard, useTheme } from "../src/ui.tsx";

export default function Home() {
  const { state } = useTeletype();
  if (state.phase === "loading") {
    return (
      <View style={{ flex: 1, alignItems: "center", justifyContent: "center" }}>
        <ActivityIndicator />
      </View>
    );
  }
  if (state.phase === "unpaired") return <Redirect href="/pair" />;
  return <Inbox />;
}

function NodeStrip({ fleet }: { fleet: Fleet }) {
  const t = useTheme();
  useFleet(fleet);
  return (
    <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 12, paddingHorizontal: 18 }}>
      {fleet.nodes.map((n) => {
        const s = fleet.state(n.nodeId);
        const color = s.state === "connected" ? t.text : s.state === "offline" ? t.danger : t.muted;
        return (
          <View key={n.nodeId} style={{ flexDirection: "row", alignItems: "center", gap: 6 }}>
            <Dot color={color} />
            <Muted style={{ fontSize: 12 }}>{n.nodeName || n.nodeId.slice(0, 8)}</Muted>
          </View>
        );
      })}
    </View>
  );
}

/** A tool call waiting for approval: in a thread's session, or in one outside the inbox (an MCP client's, a CLI chat). */
interface Approval {
  session: Session;
  thread?: Thread;
  call: SessionEvent;
}

/** Who a session outside the inbox is: "Claude Desktop (MCP)", "@ops", or "Chat". */
function looseWho(s: Session): string {
  if (s.model === "mcp" || s.model.startsWith("mcp:")) return `${s.model.slice(4) || "An MCP client"} (MCP)`;
  return s.specialist ? `@${s.specialist}` : "Chat";
}

function Inbox() {
  const t = useTheme();
  const insets = useSafeAreaInsets();
  const { fleet, resumed } = usePaired();
  const { forget } = useTeletype();
  const [threads, setThreads] = useState<Thread[]>();
  const [counts, setCounts] = useState<BoxCounts>();
  const [via, setVia] = useState<string>();
  const [folder, setFolder] = useState<Folder>();
  const [approvals, setApprovals] = useState<Approval[]>([]);
  const [error, setError] = useState<string>();
  const [unpaired, setUnpaired] = useState(false);
  const [refreshing, setRefreshing] = useState(false);

  const load = useCallback(async () => {
    try {
      const { inbox, agent, via } = await inboxOn(fleet, undefined);
      const res = await inbox.listThreads({});
      setThreads(res.threads);
      setCounts(res.counts);
      setVia(via);
      setError(undefined);
      setUnpaired(false);
      // The calls waiting for approval, to answer from here: in threads, and in this node's
      // sessions that aren't a thread's (a delegated session's show in its parent's).
      const waiting: { session: Session; thread?: Thread }[] = res.threads
        .filter((th) => th.session?.status === SessionStatus.WAITING && th.session.id)
        .map((th) => ({ session: th.session!, thread: th }));
      try {
        const own = await agent.listSessions({ limit: 50 });
        for (const s of own.sessions) if (s.status === SessionStatus.WAITING && !s.threadId && !s.delegation) waiting.push({ session: s });
      } catch {
        // Threads still work without it.
      }
      const found = await Promise.all(
        waiting.map(async (w) => {
          try {
            const s = await agent.getSession({ id: w.session.id });
            return pendingCalls(s.events).map((call) => ({ ...w, call }));
          } catch {
            return [];
          }
        }),
      );
      setApprovals(found.flat());
    } catch (e) {
      setError(errorText(e));
      setUnpaired(isUnpaired(e));
    }
  }, [fleet]);

  useFocusEffect(
    useCallback(() => {
      void load();
      const timer = setInterval(() => void load(), 4000);
      return () => clearInterval(timer);
    }, [load]),
  );
  useEffect(() => {
    if (resumed) void load();
  }, [resumed, load]);

  const box: Folder = folder ?? "inbox";
  // Approvals outside threads (MCP clients, CLI chats) go under Needs you, at the top of the inbox.
  const loose = approvals.filter((a) => !a.thread);
  const showLoose = box === "inbox" && loose.length > 0;
  const needsYou = (counts?.needsYou ?? 0) + loose.length;
  const sections = useMemo(() => {
    const out = groupsOf(threadsIn(threads ?? [], box), box).map((g) => ({ title: g.label, data: g.threads }));
    if (showLoose && out[0]?.title !== "Needs you") out.unshift({ title: "Needs you", data: [] });
    return out;
  }, [threads, box, showLoose]);
  const empty = threads !== undefined && sections.length === 0;

  const refresh = async () => {
    setRefreshing(true);
    await fleet.all({ retry: true });
    await load();
    setRefreshing(false);
  };

  const answer = (a: Approval) => async (approve: boolean, always: boolean) => {
    const { agent } = await inboxOn(fleet, via);
    await agent.respond({ sessionId: a.session.id, callId: a.call.callId, approve, always });
    await load();
  };

  const open = (th: Thread) => router.push({ pathname: "/thread/[id]", params: { id: th.id, node: via ?? "" } });

  const count = (f: Folder) =>
    f === "inbox" ? needsYou + (counts?.unread ?? 0) : f === "working" ? (counts?.working ?? 0) : f === "board" ? (counts?.board ?? 0) : 0;

  return (
    <View style={{ flex: 1, backgroundColor: t.bg, paddingTop: insets.top }}>
      <Stack.Screen options={{ headerShown: false }} />
      <View style={{ flexDirection: "row", alignItems: "center", paddingHorizontal: 18, paddingTop: 8, paddingBottom: 4, gap: 14 }}>
        <Text style={{ color: t.text, fontSize: 28, fontWeight: "700", letterSpacing: -0.5, flex: 1 }}>Inbox</Text>
        <Pressable onPress={() => router.push("/settings")} hitSlop={10} accessibilityRole="button">
          <Text style={{ color: t.mid, fontSize: 15 }}>Settings</Text>
        </Pressable>
        <Pressable
          onPress={() => router.push("/compose")}
          accessibilityRole="button"
          accessibilityLabel="New thread"
          style={({ pressed }) => ({
            width: 36,
            height: 36,
            borderRadius: 10,
            backgroundColor: t.accent,
            alignItems: "center",
            justifyContent: "center",
            opacity: pressed ? 0.7 : 1,
          })}
        >
          <Text style={{ color: t.accentText, fontSize: 22, fontWeight: "600", marginTop: -2 }}>+</Text>
        </Pressable>
      </View>
      <NodeStrip fleet={fleet} />
      <View>
        <ScrollView horizontal showsHorizontalScrollIndicator={false} contentContainerStyle={{ gap: 6, paddingHorizontal: 18, paddingVertical: 10 }}>
          {FOLDERS.map((f) => {
            const on = f.id === box;
            const n = count(f.id);
            return (
              <Pressable
                key={f.id}
                onPress={() => setFolder(f.id)}
                style={{
                  flexDirection: "row",
                  gap: 6,
                  alignItems: "center",
                  borderWidth: 1,
                  borderRadius: 99,
                  paddingVertical: 5,
                  paddingHorizontal: 12,
                  borderColor: on ? t.accent : t.border2,
                  backgroundColor: on ? t.accent : "transparent",
                }}
              >
                <Text style={{ color: on ? t.accentText : t.mid, fontWeight: on ? "600" : "500", fontSize: 13 }}>{f.label}</Text>
                {n > 0 && <Text style={{ color: on ? t.accentText : f.id === "inbox" && needsYou > 0 ? t.text : t.muted, fontWeight: "700", fontSize: 13 }}>{n}</Text>}
              </Pressable>
            );
          })}
        </ScrollView>
      </View>
      <SectionList
        style={styles.screen}
        contentContainerStyle={{ paddingBottom: 40 + insets.bottom }}
        refreshControl={<RefreshControl refreshing={refreshing} onRefresh={refresh} tintColor={t.muted} />}
        sections={sections}
        keyExtractor={(th) => th.id}
        stickySectionHeadersEnabled={false}
        renderSectionHeader={({ section }) =>
          section.title ? <Text style={{ color: t.muted, fontSize: 12, paddingHorizontal: 18, paddingTop: 12, paddingBottom: 4 }}>{section.title}</Text> : null
        }
        renderSectionFooter={({ section }) =>
          section.title === "Needs you" && showLoose ? (
            <View style={{ paddingHorizontal: 16, marginBottom: 6 }}>
              {section.data.length > 0 && <Text style={{ color: t.muted, fontSize: 12, paddingHorizontal: 2, paddingTop: 8, paddingBottom: 2 }}>Outside threads</Text>}
              {loose.map((a) => (
                <View key={a.call.callId} style={{ marginTop: 6 }}>
                  <Muted numberOfLines={1}>
                    {looseWho(a.session)}
                    {a.session.nodeName ? ` · ${a.session.nodeName}` : ""} · {a.session.title || "Untitled session"}
                  </Muted>
                  <ToolCallCard tool={{ call: a.call }} pending who={looseWho(a.session)} onAnswer={answer(a)} />
                </View>
              ))}
            </View>
          ) : null
        }
        ListHeaderComponent={
          <View style={{ paddingHorizontal: 16 }}>
            {unpaired ? (
              <Card>
                <Text style={{ color: t.text, fontSize: 15, marginBottom: 8 }}>This device was unpaired from the network.</Text>
                <Button title="Reset and pair again" onPress={() => void forget()} />
              </Card>
            ) : error ? (
              <ErrorText>{error}</ErrorText>
            ) : null}
            {!threads && !error && <ActivityIndicator style={{ marginTop: 20 }} color={t.muted} />}
            {empty && (
              <View style={{ alignItems: "center", marginTop: 40, gap: 14 }}>
                <Muted>{box === "working"
                      ? "No agent is working on anything."
                      : box === "board"
                        ? "Nothing on the board. Send work to nobody in particular and the best free agent picks it up."
                        : box === "done"
                          ? "Nothing done yet."
                          : "Nothing new. Replies from your agents land here."}</Muted>
                {box === "inbox" && <Button title="Send work to an agent" onPress={() => router.push("/compose")} />}
              </View>
            )}
          </View>
        }
        renderItem={({ item }) => {
          const { agent, node } = agentOf(item);
          const chip = chipOf(item);
          const mine = approvals.filter((a) => a.thread?.id === item.id);
          const who = whoLabel(agent);
          const line = lineOf(item, box);
          return (
            <View>
              <Pressable onPress={() => open(item)} style={({ pressed }) => ({ backgroundColor: pressed ? t.raise : "transparent" })}>
                <View style={{ flexDirection: "row", gap: 12, paddingHorizontal: 18, paddingVertical: 10 }}>
                  <Avatar text={initials(agent)} />
                  <View style={{ flex: 1, minWidth: 0 }}>
                    <View style={styles.row}>
                      <Text style={{ color: item.unread ? t.mid : t.muted, fontSize: 12.5, flex: 1 }} numberOfLines={1}>
                        {who}
                        {node ? ` · ${node}` : ""}
                      </Text>
                      <View style={{ flexDirection: "row", alignItems: "center", gap: 6 }}>
                        {item.unread && <Dot color={t.text} />}
                        <Muted style={{ fontSize: 12 }}>{threadAgo(item)}</Muted>
                      </View>
                    </View>
                    <Text style={{ color: item.unread ? t.text : t.mid, fontSize: 15, fontWeight: item.unread ? "600" : "500", marginTop: 1 }} numberOfLines={1}>
                      {item.subject || "(no subject)"}
                    </Text>
                    {chip || line ? (
                      <View style={{ flexDirection: "row", marginTop: 3 }}>
                        {chip ? <Pill label={chip} /> : null}
                        <Muted style={{ flex: 1, lineHeight: 18 }} numberOfLines={2}>
                          {line}
                        </Muted>
                      </View>
                    ) : null}
                  </View>
                </View>
              </Pressable>
              {mine.map((a) => (
                <View key={a.call.callId} style={{ marginLeft: 64, marginRight: 16 }}>
                  <ToolCallCard tool={{ call: a.call }} pending who={who} onAnswer={answer(a)} />
                </View>
              ))}
            </View>
          );
        }}
      />
    </View>
  );
}
