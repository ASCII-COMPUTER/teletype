// The desktop app's host: Tauri commands from apps/desktop/src-tauri.

import { invoke } from "@tauri-apps/api/core";
import { isPermissionGranted, requestPermission, sendNotification } from "@tauri-apps/plugin-notification";

import type { Host, LocalNode } from "./host.ts";

interface DeviceInfo {
  name: string;
  platform: string;
}

export async function desktopHost(): Promise<Host> {
  const info = await invoke<DeviceInfo>("device_info");
  let allowed: boolean | undefined;
  return {
    kind: "desktop",
    platform: info.platform,
    getSecret: (key) => invoke<string | null>("secret_get", { key }),
    setSecret: (key, value) => invoke<void>("secret_set", { key, value }),
    deleteSecret: (key) => invoke<void>("secret_delete", { key }),
    deviceName: async () => info.name,
    localNode: () => invoke<LocalNode>("local_node"),
    localPairingCode: () => invoke<string>("local_pairing_code"),
    startNode: () => invoke<void>("start_node"),
    async notify(title, body) {
      allowed ??= (await isPermissionGranted()) || (await requestPermission()) === "granted";
      if (allowed) sendNotification({ title, body });
    },
  };
}
