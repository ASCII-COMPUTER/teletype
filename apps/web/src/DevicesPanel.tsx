import { useCallback, useEffect, useMemo, useState } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { Surface } from "@teletype/proto";
import { encode } from "uqr";
import { surfaceClient } from "./api.ts";

function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : String(err);
}

// The pairing code as a QR code, drawn dark on light whatever the theme, for cameras.
function QrCode({ text }: { text: string }) {
  const qr = useMemo(() => encode(text, { ecc: "M", border: 3 }), [text]);
  const path = useMemo(() => {
    let d = "";
    qr.data.forEach((row, y) => row.forEach((on, x) => on && (d += `M${x} ${y}h1v1h-1z`)));
    return d;
  }, [qr]);
  return (
    <svg className="qr" viewBox={`0 0 ${qr.size} ${qr.size}`} role="img" aria-label="Pairing QR code" shapeRendering="crispEdges">
      <rect width={qr.size} height={qr.size} fill="#fff" />
      <path d={path} fill="#000" />
    </svg>
  );
}

/** Surfaces paired with the network: phones, desktop apps and browsers. */
export function DevicesPanel() {
  const [devices, setDevices] = useState<Surface[]>();
  const [pairing, setPairing] = useState<{ code: string; expires: Date; known: Set<string> }>();
  const [message, setMessage] = useState<{ text: string; error?: boolean }>();
  const [busy, setBusy] = useState(false);
  const [copied, setCopied] = useState(false);

  const refresh = useCallback(async () => {
    const res = await surfaceClient.listSurfaces({});
    setDevices(res.surfaces);
    return res.surfaces;
  }, []);

  useEffect(() => {
    refresh().catch((err) => setMessage({ text: errorText(err), error: true }));
  }, [refresh]);

  // While a code is showing, watch for the device that uses it.
  useEffect(() => {
    if (!pairing) return;
    const timer = setInterval(async () => {
      if (Date.now() > pairing.expires.getTime()) {
        setPairing(undefined);
        setMessage({ text: "The pairing code expired." });
        return;
      }
      try {
        const list = await refresh();
        const added = list.find((d) => !pairing.known.has(d.id));
        if (added) {
          setPairing(undefined);
          setMessage({ text: `Paired ${added.name || "a device"}.` });
        }
      } catch {
        // Try again next tick.
      }
    }, 2000);
    return () => clearInterval(timer);
  }, [pairing, refresh]);

  async function pair() {
    setBusy(true);
    setMessage(undefined);
    try {
      const res = await surfaceClient.createPairing({});
      setCopied(false);
      setPairing({
        code: res.code,
        expires: new Date(Number(res.expiresAt?.seconds ?? 0n) * 1000),
        known: new Set((devices ?? []).map((d) => d.id)),
      });
    } catch (err) {
      setMessage({ text: errorText(err), error: true });
    } finally {
      setBusy(false);
    }
  }

  async function revoke(d: Surface) {
    if (!window.confirm(`Unpair ${d.name || "this device"}? It loses access at once, and can't pair again with the same key.`)) return;
    setMessage(undefined);
    try {
      await surfaceClient.revokeSurface({ id: d.id });
      await refresh();
    } catch (err) {
      setMessage({ text: errorText(err), error: true });
    }
  }

  async function copy() {
    if (!pairing) return;
    try {
      await navigator.clipboard.writeText(pairing.code);
      setCopied(true);
    } catch {
      setCopied(false);
    }
  }

  return (
    <>
      <h2>Devices</h2>
      {!devices ? (
        <p className="muted">—</p>
      ) : devices.length === 0 ? (
        <p className="muted">No devices paired. Pair your phone to send work, follow threads and approve tool calls from it.</p>
      ) : (
        <ul className="members">
          {devices.map((d) => (
            <li key={d.id} title={d.id}>
              <span className="dot" />
              <span className="member-name">{d.name || d.id.slice(0, 12)}</span>
              {d.platform && <span className="tag">{d.platform}</span>}
              {d.push && (
                <span className="tag" title="Gets a notification when a tool call needs approval">
                  push
                </span>
              )}
              <span className="seq">
                {d.pairedAt ? new Date(Number(d.pairedAt.seconds) * 1000).toLocaleDateString() : ""}
                <button type="button" className="link" onClick={() => revoke(d)}>
                  Unpair
                </button>
              </span>
            </li>
          ))}
        </ul>
      )}

      <div className="actions">
        {pairing ? (
          <button type="button" className="secondary" onClick={() => setPairing(undefined)}>
            Cancel pairing
          </button>
        ) : (
          <button type="button" onClick={pair} disabled={busy}>
            {busy ? "Creating…" : "Pair a device"}
          </button>
        )}
      </div>

      {pairing && (
        <div className="invite">
          <p className="muted">
            Scan with the TELETYPE app, or paste the code into it. Single use, expires {pairing.expires.toLocaleTimeString()}.
          </p>
          <QrCode text={pairing.code} />
          <pre>{pairing.code}</pre>
          <button type="button" className="secondary" onClick={copy}>
            {copied ? "Copied" : "Copy code"}
          </button>
        </div>
      )}

      {message && <p className={message.error ? "error" : "muted"}>{message.text}</p>}
    </>
  );
}
