import { useEffect, useState } from "react";
import { KeyboardAvoidingView, Platform, Pressable, ScrollView, Text, TextInput, View } from "react-native";
import { router } from "expo-router";
import type { Specialist } from "@teletype/proto";

import { agentClient, errorText, usePaired } from "../src/teletype.tsx";
import { Button, ErrorText, Muted, Section, styles, useTheme } from "../src/ui.tsx";

const MENTION = /^@([a-z][a-z0-9-]{0,31})(?:\s|$)/;

/** Starts a session: a first message, optionally to a specialist ("@id ..."). */
export default function NewSession() {
  const t = useTheme();
  const { fleet } = usePaired();
  const [specialists, setSpecialists] = useState<Specialist[]>([]);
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

  const mention = MENTION.exec(text)?.[1];
  const pick = (id: string) => setText((s) => `@${id} ${s.replace(MENTION, "").trimStart()}`);

  const start = async () => {
    setBusy(true);
    setError(undefined);
    try {
      const conn = await fleet.any();
      const res = await agentClient(conn).startSession({ text: text.trim() });
      const s = res.session;
      if (!s) throw new Error("the node didn't return the session");
      router.replace({ pathname: "/session/[id]", params: { id: s.id, node: s.nodeId || conn.node.nodeId } });
    } catch (e) {
      setError(errorText(e));
      setBusy(false);
    }
  };

  return (
    <KeyboardAvoidingView style={styles.screen} behavior={Platform.OS === "ios" ? "padding" : undefined}>
      <ScrollView contentContainerStyle={styles.content} keyboardShouldPersistTaps="handled">
        <TextInput
          style={[styles.input, { color: t.text, borderColor: t.border, backgroundColor: t.card, minHeight: 120, textAlignVertical: "top" }]}
          value={text}
          onChangeText={setText}
          placeholder="What should it do? Start with @specialist to pick one."
          placeholderTextColor={t.muted}
          multiline
          autoFocus
        />
        <Button title="Start" onPress={() => void start()} busy={busy} disabled={!text.trim()} style={{ marginTop: 10 }} />
        {error && <ErrorText>{error}</ErrorText>}
        {specialists.length > 0 && (
          <Section title="Specialists">
            <View style={{ flexDirection: "row", flexWrap: "wrap", gap: 8 }}>
              {specialists.map((s) => (
                <Pressable
                  key={s.id}
                  onPress={() => pick(s.id)}
                  style={{
                    borderWidth: 1,
                    borderRadius: 16,
                    paddingVertical: 6,
                    paddingHorizontal: 12,
                    borderColor: mention === s.id ? t.accent : t.border,
                    backgroundColor: mention === s.id ? t.accent : t.card,
                  }}
                >
                  <Text style={{ color: mention === s.id ? t.accentText : t.text }}>@{s.id}</Text>
                </Pressable>
              ))}
            </View>
            <Muted style={{ marginTop: 8 }}>
              {mention
                ? (specialists.find((s) => s.id === mention)?.description ?? "")
                : "Without one, the node's router (if it has one) picks a specialist, or the general agent answers."}
            </Muted>
          </Section>
        )}
      </ScrollView>
    </KeyboardAvoidingView>
  );
}
