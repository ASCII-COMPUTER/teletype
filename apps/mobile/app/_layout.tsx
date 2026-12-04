import "../src/polyfills.ts";

import { useEffect, useRef } from "react";
import { router, Stack } from "expo-router";
import { StatusBar } from "expo-status-bar";
import * as Notifications from "expo-notifications";

import { approvalData, configureNotifications } from "../src/push.ts";
import { TeletypeProvider, useTeletype } from "../src/teletype.tsx";
import { useTheme } from "../src/ui.tsx";

configureNotifications();

/** Opens the thread a tapped notification is about. */
function NotificationRouter() {
  const { state } = useTeletype();
  const response = Notifications.useLastNotificationResponse();
  const handled = useRef<string>(null);
  useEffect(() => {
    if (state.phase !== "ready" || !response) return;
    const id = response.notification.request.identifier;
    if (handled.current === id) return;
    handled.current = id;
    const d = approvalData(response.notification.request.content.data);
    // An approval outside a thread (an MCP client's, a CLI chat) shows at the top of the inbox.
    if (d?.thread) router.push({ pathname: "/thread/[id]", params: { id: d.thread, node: d.node } });
  }, [response, state.phase]);
  return null;
}

export default function Layout() {
  const t = useTheme();
  return (
    <TeletypeProvider>
      <StatusBar style="light" />
      <NotificationRouter />
      <Stack
        screenOptions={{
          headerStyle: { backgroundColor: t.bg },
          headerTintColor: t.text,
          headerTitleStyle: { fontWeight: "600" },
          headerShadowVisible: false,
          contentStyle: { backgroundColor: t.bg },
        }}
      >
        <Stack.Screen name="index" options={{ title: "Inbox" }} />
        <Stack.Screen name="compose" options={{ title: "New thread", presentation: "modal" }} />
        <Stack.Screen name="thread/[id]" options={{ title: "Thread" }} />
        <Stack.Screen name="pair" options={{ title: "Pair", headerBackVisible: false }} />
        <Stack.Screen name="settings" options={{ title: "Settings" }} />
      </Stack>
    </TeletypeProvider>
  );
}
