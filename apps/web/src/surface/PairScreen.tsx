// Shown until this device is paired: pair with the node on this computer (the desktop
// app can ask it for a code, or start it), or paste a code from any node.

import { type FormEvent, useEffect, useState } from "react";
import { ConnectError } from "@connectrpc/connect";

import type { LocalNode } from "./host.ts";
import { useSurface } from "./state.tsx";

function errorText(err: unknown): string {
  if (err instanceof ConnectError) return err.rawMessage;
  return err instanceof Error ? err.message : String(err);
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

export function PairScreen() {
  const { host, pair } = useSurface();
  const [local, setLocal] = useState<LocalNode>();
  const [name, setName] = useState("");
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState<string>();
  const [error, setError] = useState<string>();

  useEffect(() => {
    void host.deviceName().then((n) => setName((cur) => cur || n));
    void host.localNode?.().then(setLocal, () => {});
  }, [host]);

  async function run(label: string, f: () => Promise<void>) {
    setBusy(label);
    setError(undefined);
    try {
      await f();
    } catch (err) {
      setError(errorText(err));
    } finally {
      setBusy(undefined);
    }
  }

  const deviceName = () => name.trim() || "Desktop";

  const pairLocal = () => run("local", async () => pair(await host.localPairingCode!(), deviceName()));

  const startLocal = () =>
    run("start", async () => {
      await host.startNode!();
      // The daemon takes a moment to open its API.
      for (let i = 0; i < 30; i++) {
        await sleep(500);
        const n = await host.localNode!();
        setLocal(n);
        if (n.running) return;
      }
      throw new Error("the node didn't start; see the desktop app's log");
    });

  function submit(ev: FormEvent) {
    ev.preventDefault();
    if (code.trim()) void run("code", () => pair(code, deviceName()));
  }

  return (
    <div className="shell">
      <header className="topbar">
        <div className="brand">
          <img src="/icon.svg" alt="" width={24} height={24} />
          <span>TELETYPE</span>
        </div>
      </header>
      <main className="pair-screen">
        <section className="panel">
          <h2>Pair this device</h2>
          <p className="muted">
            Pairing with one node pairs this device with its whole network. The device key stays on this computer
            {host.kind === "desktop" ? ", in the system keychain" : ""}.
          </p>

          <label className="model-pick">
            Device name
            <input value={name} onChange={(e) => setName(e.target.value)} placeholder="Desktop" maxLength={64} />
          </label>

          {local && (
            <div className="pair-local">
              <h3>This computer</h3>
              {local.running ? (
                <>
                  <p className="muted">
                    <span className="dot" /> {local.name} · <code>{local.nodeId.slice(0, 11)}</code>
                  </p>
                  <button type="button" disabled={!!busy} onClick={pairLocal}>
                    {busy === "local" ? "Pairing…" : "Pair with this node"}
                  </button>
                </>
              ) : (
                <>
                  <p className="muted">No node is running here{local.error ? ` (${local.error})` : ""}.</p>
                  {host.startNode && (
                    <button type="button" disabled={!!busy} onClick={startLocal}>
                      {busy === "start" ? "Starting…" : "Start a node on this computer"}
                    </button>
                  )}
                </>
              )}
            </div>
          )}

          <form className="pair-code" onSubmit={submit}>
            <h3>Pairing code</h3>
            <p className="muted small">
              On any node of the network, run <code>teletype pair</code> or open Node → Devices in its web UI.
            </p>
            <textarea value={code} onChange={(e) => setCode(e.target.value)} placeholder="tt-pair-…" rows={3} spellCheck={false} />
            <button type="submit" disabled={!!busy || !code.trim()}>
              {busy === "code" ? "Pairing…" : "Pair"}
            </button>
          </form>

          {error && <p className="error">{error}</p>}
        </section>
      </main>
    </div>
  );
}
