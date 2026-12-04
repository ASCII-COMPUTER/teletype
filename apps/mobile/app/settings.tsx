import { useState } from "react";
import { Alert, ScrollView, Text, View } from "react-native";
import { router } from "expo-router";

import { errorText, useFleet, usePaired, useTeletype } from "../src/teletype.tsx";
import { Button, Card, Dot, ErrorText, Muted, Section, styles, useTheme } from "../src/ui.tsx";

export default function Settings() {
  const t = useTheme();
  const { fleet, keys, deviceName } = usePaired();
  const { push, setPush, unpair, forget } = useTeletype();
  const [checking, setChecking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  useFleet(fleet);

  const check = async () => {
    setChecking(true);
    await fleet.all({ retry: true });
    await fleet.refresh().catch(() => {});
    setChecking(false);
  };

  const confirmUnpair = () =>
    Alert.alert("Unpair this device?", "Every node stops accepting it. To use TELETYPE here again, pair it again.", [
      { text: "Cancel", style: "cancel" },
      {
        text: "Unpair",
        style: "destructive",
        onPress: async () => {
          setBusy(true);
          setError(undefined);
          try {
            await unpair();
            router.replace("/pair");
          } catch (e) {
            setError(`Couldn't reach the network to unpair: ${errorText(e)}`);
          } finally {
            setBusy(false);
          }
        },
      },
    ]);

  const confirmForget = () =>
    Alert.alert(
      "Forget the network?",
      "This device forgets its key and the network without telling it. Unpair it from a node too (teletype devices rm).",
      [
        { text: "Cancel", style: "cancel" },
        {
          text: "Forget",
          style: "destructive",
          onPress: async () => {
            await forget();
            router.replace("/pair");
          },
        },
      ],
    );

  const pushText =
    push === null
      ? "Checking…"
      : push.kind === "on"
        ? "On: you'll get a notification when a tool call waits for approval. It names the tool, not what it does."
        : push.kind === "denied"
          ? "Notifications are off for TELETYPE in the system settings."
          : push.reason;

  return (
    <ScrollView style={styles.screen} contentContainerStyle={styles.content}>
      <Section title="This device">
        <Card>
          <Text style={{ color: t.text, fontSize: 15 }}>{deviceName || "Unnamed"}</Text>
          <Muted>ID {keys.id.slice(0, 12)}</Muted>
        </Card>
      </Section>

      <Section title="Nodes" right={<Button title={checking ? "Checking…" : "Check"} kind="secondary" onPress={() => void check()} disabled={checking} />}>
        {fleet.nodes.map((n) => {
          const s = fleet.state(n.nodeId);
          const color = s.state === "connected" ? t.ok : s.state === "offline" ? t.danger : s.state === "connecting" ? t.warn : t.muted;
          const detail =
            s.state === "connected"
              ? s.conn.route.kind === "direct"
                ? `direct, ${s.conn.route.addr}`
                : "through the relay"
              : s.state === "offline"
                ? s.error.message.split("\n")[0]
                : s.state === "connecting"
                  ? "connecting…"
                  : "not connected";
          return (
            <Card key={n.nodeId}>
              <View style={{ flexDirection: "row", alignItems: "center", gap: 8 }}>
                <Dot color={color} />
                <Text style={{ color: t.text, fontSize: 15 }}>{n.nodeName || n.nodeId.slice(0, 12)}</Text>
              </View>
              <Muted style={{ marginTop: 4 }}>{detail}</Muted>
            </Card>
          );
        })}
      </Section>

      <Section title="Notifications">
        <Card>
          <Muted style={{ marginBottom: 10 }}>{pushText}</Muted>
          {push?.kind === "on" ? (
            <Button title="Turn off" kind="secondary" onPress={() => void setPush(false)} />
          ) : push?.kind === "off" || push?.kind === "error" ? (
            <Button title="Turn on" onPress={() => void setPush(true)} />
          ) : null}
        </Card>
      </Section>

      <Section title="Pairing">
        <Button title="Unpair this device" kind="danger" onPress={confirmUnpair} busy={busy} />
        <Button title="Forget the network" kind="secondary" onPress={confirmForget} style={{ marginTop: 8 }} />
        {error && <ErrorText>{error}</ErrorText>}
      </Section>
    </ScrollView>
  );
}
