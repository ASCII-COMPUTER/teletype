// What the web UI needs from wherever it runs when it isn't served by a node: somewhere
// to keep the device key, a name for the device, and (in the desktop app) the node on
// this computer and native notifications.

/** The node on this computer, as the desktop app finds it. */
export interface LocalNode {
  running: boolean;
  /** Its local API, e.g. "http://127.0.0.1:7340". */
  api: string;
  nodeId: string;
  name: string;
  /** Why it isn't reachable, when it isn't. */
  error: string;
}

export interface Host {
  kind: "desktop" | "browser";
  /** e.g. "windows", "macos", "linux", "web". */
  platform: string;
  /** The device key's seed lives here: the OS keychain in the desktop app. */
  getSecret(key: string): Promise<string | null>;
  setSecret(key: string, value: string): Promise<void>;
  deleteSecret(key: string): Promise<void>;
  deviceName(): Promise<string>;
  localNode?(): Promise<LocalNode>;
  /** A pairing code from the node on this computer (its local API is trusted). */
  localPairingCode?(): Promise<string>;
  /** Starts a node on this computer (`teletype daemon`). */
  startNode?(): Promise<void>;
  notify?(title: string, body: string): Promise<void>;
}

/** Whether the web UI runs inside the desktop app. */
export function isDesktop(): boolean {
  return typeof window !== "undefined" && "__TAURI_INTERNALS__" in window;
}

/**
 * Whether the web UI is a surface (it reaches nodes over surface links) rather than a
 * page a node serves: in the desktop app, or a build with VITE_TELETYPE_SURFACE=1.
 */
export function isSurface(): boolean {
  return isDesktop() || import.meta.env.VITE_TELETYPE_SURFACE === "1";
}

export async function loadHost(): Promise<Host> {
  if (isDesktop()) return (await import("./desktop.ts")).desktopHost();
  return browserHost();
}

/** For a surface build in a plain browser: the key in localStorage. */
function browserHost(): Host {
  const prefix = "teletype.secret.";
  return {
    kind: "browser",
    platform: "web",
    getSecret: async (k) => localStorage.getItem(prefix + k),
    setSecret: async (k, v) => localStorage.setItem(prefix + k, v),
    deleteSecret: async (k) => localStorage.removeItem(prefix + k),
    deviceName: async () => "Browser",
  };
}

/** Opens a web page (checkout, billing) in the system browser. */
export async function openExternal(url: string): Promise<void> {
  if (!/^https?:\/\//.test(url)) throw new Error(`not a web address: ${url}`);
  if (isDesktop()) {
    const { invoke } = await import("@tauri-apps/api/core");
    await invoke("plugin:opener|open_url", { url });
    return;
  }
  window.open(url, "_blank", "noopener");
}
