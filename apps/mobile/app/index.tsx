import { useCallback, useEffect, useState } from "react";
import { ActivityIndicator, FlatList, Pressable, RefreshControl, Text, View } from "react-native";
import { Redirect, router, Stack, useFocusEffect } from "expo-router";
import { type SessionEvent, SessionStatus } from "@teletype/proto";
import type { Fleet } from "@teletype/surface";

import { ago, isWaiting, type Listed, pendingCalls, statusLabel, who } from "../src/sessions.ts";
import { agentOn, errorText, isUnpaired, listSessions, useFleet, usePaired, useTeletype } from "../src/teletype.tsx";
import { Button, Card, Dot, ErrorText, Muted, Section, styles, ToolCallCard, useTheme } from "../src/ui.tsx";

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
  return <Sessions />;
}

interface Approval {
  listed: Listed;
  call: SessionEvent;
}

/** The calls waiting in the sessions that wait for approval. */
async function waitingCalls(fleet: Fleet, items: Listed[]): Promise<Approval[]> {
  const out = await Promise.all(
    items.filter((l) => isWaiting(l.session)).map(async (listed) => {
      try {
        const res = await (await agentOn(fleet, listed.via)).getSession({ id: listed.session.id });
        return pendingCalls(res.events).map((call) => ({ listed, call }));
      } catch {
        return [];
      }
    }),
  );
  return out.flat();
}

function NodeStrip({ fleet }: { fleet: Fleet }) {
  const t = useTheme();
  useFleet(fleet);
  return (
    <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 12, marginBottom: 4 }}>
      {fleet.nodes.map((n) => {
        const s = fleet.state(n.nodeId);
        const color = s.state === "connected" ? t.ok : s.state === "offline" ? t.danger : s.state === "connecting" ? t.warn : t.muted;
        return (
          <View key={n.nodeId} style={{ flexDirection: "row", alignItems: "center", gap: 6 }}>
            <Dot color={color} />
            <Muted>{n.nodeName || n.nodeId.slice(0, 8)}</Muted>
          </View>
        );
      })}
    </View>
  );
}

function Sessions() {
  const t = useTheme();
  const { fleet, resumed } = usePaired();
  const { forget } = useTeletype();
  const [items, setItems] = useState<Listed[]>();
  const [approvals, setApprovals] = useState<Approval[]>([]);
  const [error, setError] = useState<string>();
  const [unpaired, setUnpaired] = useState(false);
  const [refreshing, setRefreshing] = useState(false);

  const load = useCallback(async () => {
    try {
      const { items, errors } = await listSessions(fleet);
      setItems(items);
      setApprovals(await waitingCalls(fleet, items));
      const errs = [...errors.values()];
      setUnpaired(errs.length > 0 && errs.length === fleet.nodes.length && errs.every(isUnpaired));
      setError(errs.length === fleet.nodes.length && errs.length > 0 ? errorText(errs[0]) : undefined);
    } catch (e) {
      setError(errorText(e));
    }
  }, [fleet]);

  // Reload while the screen shows, every few seconds, and on returning to the app.
  useFocusEffect(
    useCallback(() => {
      void load();
      const timer = setInterval(() => void load(), 5000);
      return () => clearInterval(timer);
    }, [load]),
  );
  useEffect(() => {
    if (resumed) void load();
  }, [resumed, load]);

  const refresh = async () => {
    setRefreshing(true);
    await fleet.all({ retry: true });
    await load();
    setRefreshing(false);
  };

  const answer = (a: Approval) => async (approve: boolean, always: boolean) => {
    const agent = await agentOn(fleet, a.listed.via);
    await agent.respond({ sessionId: a.listed.session.id, callId: a.call.callId, approve, always });
    await load();
  };

  const open = (l: Listed) => router.push({ pathname: "/session/[id]", params: { id: l.session.id, node: l.via } });

  return (
    <>
      <Stack.Screen
        options={{
          headerRight: () => (
            <View style={{ flexDirection: "row", gap: 18 }}>
              <Pressable onPress={() => router.push("/settings")} hitSlop={10}>
                <Text style={{ color: t.text, fontSize: 15 }}>Settings</Text>
              </Pressable>
              <Pressable onPress={() => router.push("/new")} hitSlop={10}>
                <Text style={{ color: t.text, fontSize: 15, fontWeight: "600" }}>New</Text>
              </Pressable>
            </View>
          ),
        }}
      />
      <FlatList
        style={styles.screen}
        contentContainerStyle={styles.content}
        refreshControl={<RefreshControl refreshing={refreshing} onRefresh={refresh} />}
        data={items ?? []}
        keyExtractor={(l) => l.session.id}
        ListHeaderComponent={
          <>
            <NodeStrip fleet={fleet} />
            {unpaired ? (
              <Card>
                <Text style={{ color: t.text, fontSize: 15, marginBottom: 8 }}>This device was unpaired from the network.</Text>
                <Button title="Reset and pair again" onPress={() => void forget()} />
              </Card>
            ) : error ? (
              <ErrorText>{error}</ErrorText>
            ) : null}
            {approvals.length > 0 && (
              <Section title={`Waiting for you (${approvals.length})`}>
                {approvals.map((a) => (
                  <View key={`${a.listed.session.id}/${a.call.callId}`}>
                    <Pressable onPress={() => open(a.listed)}>
                      <Muted style={{ marginTop: 6 }}>
                        {a.listed.session.title || "Untitled"} · {who(a.listed.session)} on {a.listed.session.nodeName}
                      </Muted>
                    </Pressable>
                    <ToolCallCard tool={{ call: a.call }} pending onAnswer={answer(a)} />
                  </View>
                ))}
              </Section>
            )}
            <Section title="Sessions">{null}</Section>
            {!items && <ActivityIndicator style={{ marginTop: 20 }} />}
            {items?.length === 0 && (
              <View style={{ alignItems: "center", marginTop: 30, gap: 12 }}>
                <Muted>No sessions yet.</Muted>
                <Button title="Start one" onPress={() => router.push("/new")} />
              </View>
            )}
          </>
        }
        renderItem={({ item }) => (
          <Pressable onPress={() => open(item)}>
            <Card>
              <View style={styles.row}>
                <Text style={{ color: t.text, fontSize: 15, fontWeight: "600", flex: 1 }} numberOfLines={1}>
                  {item.session.title || "Untitled"}
                </Text>
                <Muted>{ago(item.session)}</Muted>
              </View>
              <View style={[styles.row, { marginTop: 4, justifyContent: "flex-start", gap: 8 }]}>
                <Dot color={isWaiting(item.session) ? t.warn : item.session.status === SessionStatus.RUNNING ? t.ok : t.border} />
                <Muted>
                  {statusLabel(item.session.status)} · {who(item.session)} on {item.session.nodeName || "?"}
                </Muted>
              </View>
            </Card>
          </Pressable>
        )}
      />
    </>
  );
}
