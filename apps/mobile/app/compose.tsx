import { useEffect, useState } from "react";
import { KeyboardAvoidingView, Platform, Pressable, ScrollView, Text, TextInput, View } from "react-native";
import { router } from "expo-router";
import type { Specialist } from "@teletype/proto";

import { agentClient, errorText, inboxOn, usePaired } from "../src/teletype.tsx";
import { initials, parseTo } from "../src/threads.ts";
import { Avatar, Button, ErrorText, Muted, Section, styles, useTheme } from "../src/ui.tsx";

function Chip({ label, avatar, on, onPress }: { label: string; avatar: string; on: boolean; onPress: () => void }) {
  const t = useTheme();
  return (
    <Pressable
      onPress={onPress}
      style={{
        flexDirection: "row",
        alignItems: "center",
        gap: 7,
        borderWidth: 1,
        borderRadius: 99,
        paddingVertical: 3,
        paddingLeft: 4,
        paddingRight: 12,
        borderColor: on ? t.accent : t.border2,
        backgroundColor: on ? t.accent : "transparent",
      }}
    >
      <Avatar text={avatar} size={24} />
      <Text style={{ color: on ? t.accentText : t.mid, fontWeight: on ? "600" : "400" }}>{label}</Text>
    </Pressable>
  );
}

/** Sends work to an agent as a new thread; the reply lands in the inbox. */
export default function Compose() {
  const t = useTheme();
  const { fleet, deviceName } = usePaired();
  const [specialists, setSpecialists] = useState<Specialist[]>([]);
  const [to, setTo] = useState("");
  const [text, setText] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();

  useEffect(() => {
    fleet
      .any()
      .then((c) => agentClient(c).listSpecialists({}))
      .then((res) => setSpecialists(res.specialists))
      .catch((e: unknown) => setError(errorText(e)));
  }, [fleet]);

  const { specialist, node, general, board } = parseTo(to);
  const picked = specialists.find((s) => s.id === specialist);

  const send = async () => {
    setBusy(true);
    setError(undefined);
    try {
      const { inbox, via } = await inboxOn(fleet, undefined);
      // "General" alone is the general agent on the node this phone talks to.
      const nodeId = node || (general && !specialist ? via : "");
      const res = await inbox.sendThread({ text: text.trim(), specialist, nodeId, from: deviceName || "phone" });
      const th = res.thread;
      if (!th) throw new Error("the node didn't return the thread");
      router.replace({ pathname: "/thread/[id]", params: { id: th.id, node: via } });
    } catch (e) {
      setError(errorText(e));
      setBusy(false);
    }
  };

  return (
    <KeyboardAvoidingView style={styles.screen} behavior={Platform.OS === "ios" ? "padding" : undefined}>
      <ScrollView contentContainerStyle={styles.content} keyboardShouldPersistTaps="handled">
        <Section title="To">
          <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 8 }}>
            <Chip label="Board" avatar="B" on={board} onPress={() => setTo("")} />
            <Chip label="General" avatar="G" on={general && !specialist && !node} onPress={() => setTo("general")} />
            {specialists.map((s) => (
              <Chip key={s.id} label={`@${s.id}`} avatar={initials(s.id)} on={specialist === s.id && !node} onPress={() => setTo(`@${s.id}`)} />
            ))}
            {fleet.nodes.map((n) => (
              <Chip
                key={n.nodeId}
                label={`General on ${n.nodeName || n.nodeId.slice(0, 8)}`}
                avatar="G"
                on={!specialist && node === n.nodeName}
                onPress={() => setTo(n.nodeName)}
              />
            ))}
          </View>
          <Muted style={{ marginTop: 8 }}>
            {picked
              ? `${picked.name || "@" + picked.id}${picked.runsOn.length ? ` · runs on ${picked.runsOn.join(" or ")}` : ""}${picked.description ? `: ${picked.description}` : ""}`
              : node
                ? `The general agent on ${node}.`
                : board
                  ? "Nobody in particular: it goes on the board, and the best free agent picks it up."
                  : "The general agent on the node this phone talks to."}
          </Muted>
        </Section>
        <TextInput
          style={[styles.input, { color: t.text, borderColor: t.border2, backgroundColor: t.bg, borderRadius: 14, minHeight: 140, textAlignVertical: "top", marginTop: 14 }]}
          value={text}
          onChangeText={setText}
          placeholder="What should it do? The first line is the subject."
          placeholderTextColor={t.muted}
          multiline
          autoFocus
        />
        <Button title="Send" onPress={() => void send()} busy={busy} disabled={!text.trim()} style={{ marginTop: 10 }} />
        {error && <ErrorText>{error}</ErrorText>}
        <Muted style={{ marginTop: 10 }}>
          {board ? "It waits on the Board until an agent picks it up" : "It goes to Working while the agent is on it"}; the reply lands in your inbox.
        </Muted>
      </ScrollView>
    </KeyboardAvoidingView>
  );
}
