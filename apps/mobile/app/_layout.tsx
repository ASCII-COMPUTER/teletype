import "../src/polyfills.ts";

import { useEffect, useRef } from "react";
import { router, Stack } from "expo-router";
import { StatusBar } from "expo-status-bar";
import * as Notifications from "expo-notifications";

import { approvalData, configureNotifications } from "../src/push.ts";
import { TeletypeProvider, useTeletype } from "../src/teletype.tsx";
import { useTheme } from "../src/ui.tsx";

configureNotifications();

/** Opens the session a tapped notification is about. */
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
    if (d) router.push({ pathname: "/session/[id]", params: { id: d.session, node: d.node } });
  }, [response, state.phase]);
  return null;
}

export default function Layout() {
  const t = useTheme();
  return (
    <TeletypeProvider>
      <StatusBar style="auto" />
      <NotificationRouter />
      <Stack
        screenOptions={{
          headerStyle: { backgroundColor: t.bg },
          headerTintColor: t.text,
          headerShadowVisible: false,
          contentStyle: { backgroundColor: t.bg },
        }}
      >
        <Stack.Screen name="index" options={{ title: "TELETYPE" }} />
        <Stack.Screen name="pair" options={{ title: "Pair", headerBackVisible: false }} />
        <Stack.Screen name="new" options={{ title: "New session", presentation: "modal" }} />
        <Stack.Screen name="settings" options={{ title: "Settings" }} />
        <Stack.Screen name="session/[id]" options={{ title: "Session" }} />
      </Stack>
    </TeletypeProvider>
  );
}
