// Push notifications: the app gets an Expo push token and registers it with the network
// (SurfaceService.SetPush; any node will do, the registration syncs to all). Nodes then
// notify the phone when a tool call waits for approval. The notification only names
// the tool; the app fetches the call itself over the encrypted link.

import { createClient } from "@connectrpc/connect";
import { SurfaceService } from "@teletype/proto";
import type { Fleet } from "@teletype/surface";
import Constants from "expo-constants";
import * as Device from "expo-device";
import * as Notifications from "expo-notifications";
import { Platform } from "react-native";

/** The Android channel nodes send approvals to (push.channelApprovals in the runtime). */
export const APPROVALS_CHANNEL = "approvals";

export type PushState =
  | { kind: "on" }
  | { kind: "off"; reason: string }
  | { kind: "denied" }
  | { kind: "unavailable"; reason: string }
  | { kind: "error"; reason: string };

/** What a notification from a node carries. */
export interface ApprovalData {
  kind: "approval";
  node: string;
  session: string;
  call: string;
  /** The thread the session works on; empty if it isn't a thread's. */
  thread: string;
}

export function approvalData(data: unknown): ApprovalData | null {
  const d = data as Partial<ApprovalData> | null;
  return d && d.kind === "approval" && typeof d.node === "string" && typeof d.session === "string"
    ? { kind: "approval", node: d.node, session: d.session, call: typeof d.call === "string" ? d.call : "", thread: typeof d.thread === "string" ? d.thread : "" }
    : null;
}

/** Shows notifications while the app is open too (the thread may not be). */
export function configureNotifications(): void {
  Notifications.setNotificationHandler({
    handleNotification: async () => ({
      shouldShowBanner: true,
      shouldShowList: true,
      shouldPlaySound: true,
      shouldSetBadge: false,
    }),
  });
  if (Platform.OS === "android") {
    void Notifications.setNotificationChannelAsync(APPROVALS_CHANNEL, {
      name: "Approvals",
      description: "A tool call is waiting for your approval",
      importance: Notifications.AndroidImportance.HIGH,
    });
  }
}

function projectId(): string | undefined {
  const extra = Constants.expoConfig?.extra as { eas?: { projectId?: string } } | undefined;
  return extra?.eas?.projectId ?? Constants.easConfig?.projectId;
}

/**
 * Turns push on: asks for permission (if ask is set and it wasn't decided yet), gets a
 * token and registers it with the network.
 */
export async function enablePush(fleet: Fleet, { ask }: { ask: boolean }): Promise<PushState> {
  if (!Device.isDevice) return { kind: "unavailable", reason: "Push notifications need a real device." };
  const id = projectId();
  if (!id) return { kind: "unavailable", reason: "This build has no EAS project ID (set EAS_PROJECT_ID when building)." };
  let perm = await Notifications.getPermissionsAsync();
  if (!perm.granted && perm.canAskAgain && ask) perm = await Notifications.requestPermissionsAsync();
  if (!perm.granted) return perm.canAskAgain ? { kind: "off", reason: "Not turned on yet." } : { kind: "denied" };
  try {
    const token = (await Notifications.getExpoPushTokenAsync({ projectId: id })).data;
    const conn = await fleet.any();
    await createClient(SurfaceService, conn.transport).setPush({ service: "expo", token });
    return { kind: "on" };
  } catch (e) {
    return { kind: "error", reason: e instanceof Error ? e.message : String(e) };
  }
}

/** Stops the network notifying this device. */
export async function disablePush(fleet: Fleet): Promise<PushState> {
  const conn = await fleet.any();
  await createClient(SurfaceService, conn.transport).setPush({ service: "", token: "" });
  return { kind: "off", reason: "Turned off." };
}
