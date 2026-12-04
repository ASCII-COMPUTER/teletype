// Shared look ("Studio": white on near-black) and the small components screens are built from.

import { type ReactNode, useState } from "react";
import { ActivityIndicator, Platform, Pressable, StyleSheet, Text, type TextStyle, View, type ViewStyle } from "react-native";
import { Decision, type SessionEvent } from "@teletype/proto";

import { pretty, summarize, type ToolCall, viaLabel } from "./sessions.ts";

export interface Theme {
  bg: string;
  /** Panels and cards. */
  card: string;
  /** Raised surfaces inside a card: approval cards, selected rows. */
  raise: string;
  text: string;
  /** Body text a step below the foreground. */
  mid: string;
  muted: string;
  border: string;
  border2: string;
  accent: string;
  accentText: string;
  danger: string;
  code: string;
}

const studio: Theme = {
  bg: "#09090b",
  card: "#0f0f12",
  raise: "#16161a",
  text: "#fafafa",
  mid: "#b4b4bb",
  muted: "#71717a",
  border: "#1f1f24",
  border2: "#2a2a30",
  accent: "#fafafa",
  accentText: "#000000",
  danger: "#f87171",
  code: "#09090b",
};

/** The app is dark only, like the web UI. */
export function useTheme(): Theme {
  return studio;
}

export const mono = Platform.select({ ios: "Menlo", default: "monospace" });

export function Button({
  title,
  onPress,
  kind = "primary",
  disabled,
  busy,
  style,
  small,
}: {
  title: string;
  onPress: () => void;
  kind?: "primary" | "secondary" | "danger";
  disabled?: boolean;
  busy?: boolean;
  style?: ViewStyle;
  small?: boolean;
}) {
  const t = useTheme();
  const bg = kind === "primary" ? t.accent : "transparent";
  const fg = kind === "primary" ? t.accentText : kind === "danger" ? t.danger : t.mid;
  const border = kind === "secondary" ? t.border2 : bg;
  return (
    <Pressable
      accessibilityRole="button"
      onPress={onPress}
      disabled={disabled || busy}
      style={({ pressed }) => [
        styles.button,
        small && styles.buttonSmall,
        { backgroundColor: bg, borderColor: border, opacity: disabled ? 0.4 : pressed ? 0.7 : 1 },
        style,
      ]}
    >
      {busy ? <ActivityIndicator color={fg} /> : <Text style={[styles.buttonText, small && { fontSize: 13.5 }, { color: fg }]}>{title}</Text>}
    </Pressable>
  );
}

export function Card({ children, style }: { children: ReactNode; style?: ViewStyle }) {
  const t = useTheme();
  return <View style={[styles.card, { backgroundColor: t.card, borderColor: t.border }, style]}>{children}</View>;
}

export function Muted({ children, style, numberOfLines }: { children: ReactNode; style?: TextStyle; numberOfLines?: number }) {
  const t = useTheme();
  return (
    <Text style={[{ color: t.muted, fontSize: 13 }, style]} numberOfLines={numberOfLines}>
      {children}
    </Text>
  );
}

export function ErrorText({ children }: { children: ReactNode }) {
  const t = useTheme();
  return <Text style={{ color: t.danger, fontSize: 14, marginVertical: 6 }}>{children}</Text>;
}

export function Dot({ color }: { color: string }) {
  return <View style={[styles.dot, { backgroundColor: color }]} />;
}

/** A round avatar with initials; a white dot when the agent's machine is online. */
export function Avatar({ text, online, size = 34 }: { text: string; online?: boolean; size?: number }) {
  const t = useTheme();
  return (
    <View
      style={{
        width: size,
        height: size,
        borderRadius: size / 2,
        backgroundColor: t.raise,
        borderWidth: 1,
        borderColor: t.border2,
        alignItems: "center",
        justifyContent: "center",
      }}
    >
      <Text style={{ color: t.mid, fontSize: Math.round(size * 0.32), fontWeight: "600" }}>{text}</Text>
      {online ? (
        <View
          style={{
            position: "absolute",
            right: -2,
            bottom: -2,
            width: 10,
            height: 10,
            borderRadius: 5,
            backgroundColor: t.text,
            borderWidth: 2,
            borderColor: t.bg,
          }}
        />
      ) : null}
    </View>
  );
}

/** A small state label: solid white for what needs you, outlined otherwise. */
export function Pill({ label }: { label: string }) {
  const t = useTheme();
  const solid = label === "Approve" || label === "Needs you";
  const bad = label === "Failed";
  return (
    <View
      style={{
        borderRadius: 99,
        paddingHorizontal: 8,
        paddingVertical: 1,
        marginRight: 6,
        backgroundColor: solid ? t.text : "transparent",
        borderWidth: solid ? 0 : 1,
        borderColor: bad ? t.danger : t.border2,
        alignSelf: "flex-start",
      }}
    >
      <Text style={{ color: solid ? t.accentText : bad ? t.danger : t.mid, fontSize: 11.5, fontWeight: "600" }}>{label}</Text>
    </View>
  );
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
 * A tool call: what it runs, its input (tap to expand), its result. While it waits,
 * it's an approval card: the exact command, then Allow once, Always, or Deny.
 */
export function ToolCallCard({
  tool,
  pending,
  onAnswer,
  who,
  expanded: startExpanded = false,
}: {
  tool: ToolCall;
  pending: boolean;
  onAnswer?: (approve: boolean, always: boolean) => Promise<void>;
  who?: string;
  expanded?: boolean;
}) {
  const t = useTheme();
  const [expanded, setExpanded] = useState(startExpanded);
  const [busy, setBusy] = useState<string>();
  const [error, setError] = useState<string>();
  const { call, approval, result } = tool;
  const via = viaLabel(call);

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

  if (pending) {
    return (
      <View style={[styles.card, { backgroundColor: t.raise, borderColor: t.border2, padding: 14 }]}>
        <Text style={{ color: t.mid, fontSize: 13.5 }}>
          <Text style={{ color: t.text, fontWeight: "600" }}>{via || who || "The agent"}</Text> wants to run{" "}
          <Text style={{ color: t.text, fontWeight: "600" }}>{call.tool}</Text>
        </Text>
        <Pressable onPress={() => setExpanded((x) => !x)}>
          <Text style={[styles.code, { color: t.text, fontFamily: mono, backgroundColor: t.code, borderColor: t.border }]} numberOfLines={expanded ? undefined : 4}>
            {expanded ? pretty(call.inputJson) : summarize(call.inputJson)}
          </Text>
        </Pressable>
        {onAnswer ? (
          <View style={[styles.row, { marginTop: 10, gap: 8, justifyContent: "flex-start" }]}>
            <Button title="Allow once" small onPress={() => void answer("approve", true, false)} busy={busy === "approve"} disabled={!!busy} />
            <Button title="Always" small kind="secondary" onPress={() => void answer("always", true, true)} busy={busy === "always"} disabled={!!busy} />
            <View style={{ flex: 1 }} />
            <Button title="Deny" small kind="danger" onPress={() => void answer("deny", false, false)} busy={busy === "deny"} disabled={!!busy} />
          </View>
        ) : null}
        {error ? <ErrorText>{error}</ErrorText> : null}
      </View>
    );
  }

  const state =
    approval?.decision === Decision.DENY || (call.decision === Decision.DENY && !approval)
      ? { label: "denied", color: t.danger }
      : result
        ? { label: result.isError ? "failed" : "", color: result.isError ? t.danger : t.muted }
        : { label: "running", color: t.muted };

  return (
    <Pressable onPress={() => setExpanded((x) => !x)} style={[styles.tool, { borderColor: t.border, backgroundColor: t.bg }]}>
      <View style={[styles.row, { gap: 8 }]}>
        <Text style={{ color: t.text, fontFamily: mono, fontSize: 12.5, fontWeight: "600" }}>{call.tool}</Text>
        <Text style={{ color: t.muted, fontFamily: mono, fontSize: 12.5, flex: 1 }} numberOfLines={1}>
          {summarize(call.inputJson)}
        </Text>
        {state.label ? <Text style={{ color: state.color, fontSize: 11.5 }}>{state.label}</Text> : null}
      </View>
      {via ? <Muted style={{ fontSize: 12 }}>{via}</Muted> : null}
      {expanded ? (
        <Text style={[styles.code, { color: t.mid, fontFamily: mono, backgroundColor: t.card, borderColor: t.border }]}>{pretty(call.inputJson)}</Text>
      ) : null}
      {expanded && result ? (
        <Text style={[styles.code, { color: result.isError ? t.danger : t.mid, fontFamily: mono, backgroundColor: t.card, borderColor: t.border }]} numberOfLines={40}>
          {result.text}
        </Text>
      ) : null}
    </Pressable>
  );
}

/** A plain event in a session: a message, reasoning, an error, the end of a turn. */
export function EventView({ ev, kind }: { ev: SessionEvent; kind: "user" | "assistant" | "thinking" | "error" | "note" }) {
  const t = useTheme();
  if (kind === "user") {
    return (
      <View style={[styles.bubble, { backgroundColor: t.raise, alignSelf: "flex-end" }]}>
        <Text style={{ color: t.text, fontSize: 15 }}>{ev.text}</Text>
      </View>
    );
  }
  if (kind === "assistant") {
    return (
      <View style={{ marginVertical: 4 }}>
        {ev.viaSpecialist ? <Muted>{viaLabel(ev)}</Muted> : null}
        <Text style={{ color: t.mid, fontSize: 14, lineHeight: 20 }} selectable>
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
  return <Muted style={{ marginVertical: 4 }}>{ev.text}</Muted>;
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
  buttonSmall: { minHeight: 34, paddingHorizontal: 12, borderRadius: 8 },
  buttonText: { fontSize: 15, fontWeight: "600" },
  card: { borderWidth: 1, borderRadius: 12, padding: 12, marginVertical: 5 },
  tool: { borderWidth: 1, borderRadius: 9, paddingVertical: 8, paddingHorizontal: 10, marginVertical: 3 },
  dot: { width: 7, height: 7, borderRadius: 4 },
  row: { flexDirection: "row", alignItems: "center", justifyContent: "space-between" },
  sectionHead: { flexDirection: "row", alignItems: "center", justifyContent: "space-between", marginBottom: 6 },
  sectionTitle: { fontSize: 12.5, fontWeight: "500" },
  code: { fontSize: 12.5, marginTop: 8, paddingVertical: 8, paddingHorizontal: 10, borderRadius: 8, borderWidth: 1, overflow: "hidden" },
  bubble: { borderRadius: 14, paddingVertical: 8, paddingHorizontal: 12, marginVertical: 6, maxWidth: "85%" },
  input: { borderWidth: 1, borderRadius: 10, paddingHorizontal: 12, paddingVertical: 10, fontSize: 15 },
});
