// What the app keeps between launches, in the platform keystore (Keychain, Android
// Keystore): its key seed, which is the device's identity, and how to reach the
// network's nodes. Each node is its own entry; Android warns past 2 KB a value.

import * as SecureStore from "expo-secure-store";
import type { NodeRecord } from "@teletype/surface";

const opts: SecureStore.SecureStoreOptions = { keychainAccessible: SecureStore.AFTER_FIRST_UNLOCK_THIS_DEVICE_ONLY };

const SEED = "teletype.seed";
const DEVICE = "teletype.device";
const NODES = "teletype.nodes";
const node = (id: string) => `teletype.node.${id}`;

export interface Saved {
  seed: Uint8Array;
  /** The name the device paired with. */
  deviceName: string;
  /** The network's nodes, the one it paired with first. Empty when unpaired. */
  nodes: NodeRecord[];
}

const hex = (b: Uint8Array) => Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
const unhex = (s: string) => new Uint8Array((s.match(/../g) ?? []).map((x) => parseInt(x, 16)));

export async function load(): Promise<Partial<Saved>> {
  const [seed, device, ids] = await Promise.all([
    SecureStore.getItemAsync(SEED, opts),
    SecureStore.getItemAsync(DEVICE, opts),
    SecureStore.getItemAsync(NODES, opts),
  ]);
  const nodes: NodeRecord[] = [];
  for (const id of ids ? (JSON.parse(ids) as string[]) : []) {
    const raw = await SecureStore.getItemAsync(node(id), opts);
    if (raw) nodes.push(JSON.parse(raw) as NodeRecord);
  }
  return {
    ...(seed?.length === 64 ? { seed: unhex(seed) } : {}),
    ...(device ? { deviceName: device } : {}),
    nodes,
  };
}

export async function saveSeed(seed: Uint8Array): Promise<void> {
  await SecureStore.setItemAsync(SEED, hex(seed), opts);
}

export async function saveDevice(name: string): Promise<void> {
  await SecureStore.setItemAsync(DEVICE, name, opts);
}

export async function saveNodes(nodes: readonly NodeRecord[]): Promise<void> {
  const before = await SecureStore.getItemAsync(NODES, opts);
  const ids = nodes.map((n) => n.nodeId);
  for (const n of nodes) await SecureStore.setItemAsync(node(n.nodeId), JSON.stringify(n), opts);
  await SecureStore.setItemAsync(NODES, JSON.stringify(ids), opts);
  for (const id of before ? (JSON.parse(before) as string[]) : []) {
    if (!ids.includes(id)) await SecureStore.deleteItemAsync(node(id), opts);
  }
}

/** Forgets the network and the device's key: pairing again makes a new device. */
export async function wipe(): Promise<void> {
  await saveNodes([]);
  await Promise.all([SEED, DEVICE, NODES].map((k) => SecureStore.deleteItemAsync(k, opts)));
}
