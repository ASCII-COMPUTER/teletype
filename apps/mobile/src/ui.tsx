// Shared look: colors for light and dark, and the small components screens are built from.

import { type ReactNode, useState } from "react";
import { ActivityIndicator, Platform, Pressable, StyleSheet, Text, type TextStyle, useColorScheme, View, type ViewStyle } from "react-native";
import { Decision, type SessionEvent } from "@teletype/proto";

import { pretty, summarize, type ToolCall, viaLabel } from "./sessions.ts";

export interface Theme {
  bg: string;
  card: string;
  text: string;
  muted: string;
  border: string;
  accent: string;
  accentText: string;
  danger: string;
  warn: string;
  ok: string;
  code: string;
}

const light: Theme = {
  bg: "#f6f6f4",
  card: "#ffffff",
  text: "#1b1b1a",
  muted: "#6e6e69",
  border: "#e2e2dd",
  accent: "#1b1b1a",
  accentText: "#ffffff",
  danger: "#c4362c",
  warn: "#b7791f",
  ok: "#2f855a",
  code: "#efefeb",
};

const dark: Theme = {
  bg: "#111110",
  card: "#1c1c1a",
  text: "#ededea",
  muted: "#9a9a94",
  border: "#2e2e2b",
  accent: "#ededea",
  accentText: "#111110",
  danger: "#f07167",
  warn: "#f6ad55",
  ok: "#68d391",
  code: "#262624",
};

export function useTheme(): Theme {
  return useColorScheme() === "dark" ? dark : light;
}

export const mono = Platform.select({ ios: "Menlo", default: "monospace" });

export function Button({
  title,
  onPress,
  kind = "primary",
  disabled,
  busy,
  style,
}: {
  title: string;
  onPress: () => void;
  kind?: "primary" | "secondary" | "danger";
  disabled?: boolean;
  busy?: boolean;
  style?: ViewStyle;
}) {
  const t = useTheme();
  const bg = kind === "primary" ? t.accent : kind === "danger" ? t.danger : "transparent";
  const fg = kind === "secondary" ? t.text : t.accentText;
  return (
    <Pressable
      accessibilityRole="button"
      onPress={onPress}
      disabled={disabled || busy}
      style={({ pressed }) => [
        styles.button,
        { backgroundColor: bg, borderColor: kind === "secondary" ? t.border : bg, opacity: disabled ? 0.4 : pressed ? 0.7 : 1 },
        style,
      ]}
    >
      {busy ? <ActivityIndicator color={fg} /> : <Text style={[styles.buttonText, { color: fg }]}>{title}</Text>}
    </Pressable>
  );
}

export function Card({ children, style }: { children: ReactNode; style?: ViewStyle }) {
  const t = useTheme();
  return <View style={[styles.card, { backgroundColor: t.card, borderColor: t.border }, style]}>{children}</View>;
}

export function Muted({ children, style }: { children: ReactNode; style?: TextStyle }) {
  const t = useTheme();
  return <Text style={[{ color: t.muted, fontSize: 13 }, style]}>{children}</Text>;
}

export function ErrorText({ children }: { children: ReactNode }) {
  const t = useTheme();
  return <Text style={{ color: t.danger, fontSize: 14, marginVertical: 6 }}>{children}</Text>;
}

export function Dot({ color }: { color: string }) {
  return <View style={[styles.dot, { backgroundColor: color }]} />;
}

export function Section({ title, children, right }: { title: string; children: ReactNode; right?: ReactNode }) {
  const t = useTheme();
  return (
    <View style={{ marginTop: 18 }}>
      <View style={styles.sectionHead}>
        <Text style={[styles.sectionTitle, { color: t.muted }]}>{title}</Text>
        {right}
      </View>
      {children}
    </View>
  );
}

/**
 * A tool call: what it runs, its input (tap to expand), its result, and, while it waits,
 * buttons to answer it.
 */
export function ToolCallCard({
  tool,
  pending,
  onAnswer,
  expanded: startExpanded = false,
}: {
  tool: ToolCall;
  pending: boolean;
  onAnswer?: (approve: boolean, always: boolean) => Promise<void>;
  expanded?: boolean;
}) {
  const t = useTheme();
  const [expanded, setExpanded] = useState(startExpanded);
  const [busy, setBusy] = useState<string>();
  const [error, setError] = useState<string>();
  const { call, approval, result } = tool;
  const via = viaLabel(call);
  const state = pending
    ? { label: "waiting for you", color: t.warn }
    : approval?.decision === Decision.DENY || (call.decision === Decision.DENY && !approval)
      ? { label: "denied", color: t.danger }
      : result
        ? { label: result.isError ? "failed" : "done", color: result.isError ? t.danger : t.ok }
        : { label: "running", color: t.muted };

  const answer = async (key: string, approve: boolean, always: boolean) => {
    if (!onAnswer) return;
    setBusy(key);
    setError(undefined);
    try {
      await onAnswer(approve, always);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(undefined);
    }
  };

  return (
    <Card style={pending ? { borderColor: t.warn } : undefined}>
      <Pressable onPress={() => setExpanded((x) => !x)}>
        <View style={styles.row}>
          <Text style={[styles.toolName, { color: t.text }]}>{call.tool}</Text>
          <Text style={{ color: state.color, fontSize: 12 }}>{state.label}</Text>
        </View>
        {via ? <Muted>{via}</Muted> : null}
        <Text style={[styles.code, { color: t.text, fontFamily: mono }]} numberOfLines={expanded ? undefined : 3}>
          {expanded ? pretty(call.inputJson) : summarize(call.inputJson)}
        </Text>
        {call.text && !pending ? <Muted>{call.text}</Muted> : null}
      </Pressable>
      {expanded && result ? (
        <Text style={[styles.code, { color: result.isError ? t.danger : t.muted, fontFamily: mono, backgroundColor: t.code }]} numberOfLines={40}>
          {result.text}
        </Text>
      ) : null}
      {pending && onAnswer ? (
        <View style={[styles.row, { marginTop: 10, gap: 8 }]}>
          <Button title="Approve" onPress={() => void answer("approve", true, false)} busy={busy === "approve"} disabled={!!busy} style={{ flex: 1 }} />
          <Button title="Always" kind="secondary" onPress={() => void answer("always", true, true)} busy={busy === "always"} disabled={!!busy} />
          <Button title="Deny" kind="danger" onPress={() => void answer("deny", false, false)} busy={busy === "deny"} disabled={!!busy} />
        </View>
      ) : null}
      {error ? <ErrorText>{error}</ErrorText> : null}
    </Card>
  );
}

/** A plain event in a session: a message, reasoning, an error, the end of a turn. */
export function EventView({ ev, kind }: { ev: SessionEvent; kind: "user" | "assistant" | "thinking" | "error" | "note" }) {
  const t = useTheme();
  if (kind === "user") {
    return (
      <View style={[styles.bubble, { backgroundColor: t.accent, alignSelf: "flex-end" }]}>
        <Text style={{ color: t.accentText, fontSize: 15 }}>{ev.text}</Text>
      </View>
    );
  }
  if (kind === "assistant") {
    return (
      <View style={{ marginVertical: 6 }}>
        {ev.viaSpecialist ? <Muted>{viaLabel(ev)}</Muted> : null}
        <Text style={{ color: t.text, fontSize: 15, lineHeight: 21 }} selectable>
          {ev.text}
        </Text>
      </View>
    );
  }
  if (kind === "thinking") {
    return (
      <Text style={{ color: t.muted, fontSize: 13, fontStyle: "italic", marginVertical: 4 }} numberOfLines={6}>
        {ev.text}
      </Text>
    );
  }
  if (kind === "error") return <ErrorText>{ev.text}</ErrorText>;
  return <Muted style={{ marginVertical: 4, textAlign: "center" }}>{ev.text}</Muted>;
}

export const styles = StyleSheet.create({
  screen: { flex: 1 },
  content: { padding: 16, paddingBottom: 40 },
  button: {
    minHeight: 44,
    paddingHorizontal: 16,
    borderRadius: 10,
    borderWidth: 1,
    alignItems: "center",
    justifyContent: "center",
  },
  buttonText: { fontSize: 15, fontWeight: "600" },
  card: { borderWidth: 1, borderRadius: 12, padding: 12, marginVertical: 5 },
  dot: { width: 8, height: 8, borderRadius: 4 },
  row: { flexDirection: "row", alignItems: "center", justifyContent: "space-between" },
  sectionHead: { flexDirection: "row", alignItems: "center", justifyContent: "space-between", marginBottom: 6 },
  sectionTitle: { fontSize: 12, fontWeight: "700", letterSpacing: 0.8, textTransform: "uppercase" },
  toolName: { fontSize: 15, fontWeight: "600" },
  code: { fontSize: 12.5, marginTop: 6, padding: 6, borderRadius: 6 },
  bubble: { borderRadius: 14, paddingVertical: 8, paddingHorizontal: 12, marginVertical: 6, maxWidth: "85%" },
  input: { borderWidth: 1, borderRadius: 10, paddingHorizontal: 12, paddingVertical: 10, fontSize: 15 },
});
