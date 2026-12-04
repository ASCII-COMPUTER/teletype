import { type FormEvent, useEffect, useState } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { GetBackupsResponse } from "@teletype/proto";
import { networkClient } from "./api.ts";

const REFRESH_MS = 5 * 60_000;

function size(n: bigint): string {
  const x = Number(n);
  if (x >= 1e6) return `${(x / 1e6).toFixed(1)} MB`;
  if (x >= 1e3) return `${Math.round(x / 1e3)} KB`;
  return `${x} B`;
}

function errText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : String(err);
}

/** The network's encrypted backups on the hosted relay. Nothing when the relay doesn't keep them. */
export function Backups({ relayUrl }: { relayUrl: string }) {
  const [status, setStatus] = useState<GetBackupsResponse>();
  const [error, setError] = useState<string>();
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<string>();
  // A new recovery code: shown once, until dismissed.
  const [code, setCode] = useState<string>();
  const [joinCode, setJoinCode] = useState("");

  async function load() {
    try {
      setStatus(await networkClient.getBackups({}));
      setError(undefined);
    } catch (err) {
      setError(errText(err));
    }
  }

  useEffect(() => {
    void load();
    const t = setInterval(() => void load(), REFRESH_MS);
    return () => clearInterval(t);
  }, [relayUrl]);

  async function act(f: () => Promise<void>) {
    setBusy(true);
    setNotice(undefined);
    try {
      await f();
      await load();
    } catch (err) {
      setNotice(errText(err));
    } finally {
      setBusy(false);
    }
  }

  const enable = () =>
    act(async () => {
      const res = await networkClient.enableBackups({});
      setCode(res.recoveryCode);
    });

  const join = (e: FormEvent) => {
    e.preventDefault();
    void act(async () => {
      await networkClient.enableBackups({ recoveryCode: joinCode });
      setJoinCode("");
      setNotice("This node now uploads backups too.");
    });
  };

  const now = () =>
    act(async () => {
      const res = await networkClient.backUpNow({});
      setNotice(`Backed up ${res.backup?.entries ?? 0n} entries.`);
    });

  const disable = () => {
    if (!window.confirm("Turn backups off for the whole network? This deletes every backup, and the recovery code stops working.")) return;
    void act(async () => {
      await networkClient.disableBackups({});
      setNotice("Backups are off.");
    });
  };

  if (error) return <p className="muted small" title={error}>Backups unavailable</p>;
  if (!status?.available) return null;
  const newest = status.backups[0];
  return (
    <div className="backups">
      {code && (
        <div className="recovery-code">
          <p className="small">
            <strong>Save this recovery code</strong> somewhere safe, away from these machines (a password manager, or on paper). It's
            the only way to restore: the backups are encrypted with it, and it isn't kept anywhere but on this node.
          </p>
          <code className="wrap">{code}</code>
          <div className="row">
            <button type="button" onClick={() => void navigator.clipboard.writeText(code)}>
              Copy
            </button>
            <button type="button" className="link" onClick={() => setCode(undefined)}>
              I've saved it
            </button>
          </div>
        </div>
      )}
      {!status.enabled ? (
        <p className="muted small">
          Backups are off.{" "}
          <button type="button" className="link" disabled={busy} onClick={() => void enable()}>
            turn on
          </button>
        </p>
      ) : (
        <>
          <p className="muted small" title={status.lastError || undefined}>
            Backups on · {newest ? `last ${newest.createdAt ? new Date(Number(newest.createdAt.seconds) * 1000).toLocaleString() : ""}` : "none yet"} ·{" "}
            {size(status.usedBytes)} of {size(status.quotaBytes)}
            {status.thisNode && (
              <>
                {" "}
                <button type="button" className="link" disabled={busy} onClick={() => void now()}>
                  back up now
                </button>
              </>
            )}{" "}
            <button type="button" className="link" disabled={busy} onClick={disable}>
              turn off
            </button>
          </p>
          {status.lastError && <p className="muted small">Last backup failed: {status.lastError}</p>}
          {!status.thisNode && (
            <form className="relay-billing" onSubmit={join}>
              <input
                value={joinCode}
                onChange={(e) => setJoinCode(e.target.value)}
                placeholder="tt-backup-… to upload from this node too"
                spellCheck={false}
                autoComplete="off"
              />
              <button type="submit" disabled={busy || !joinCode.trim()}>
                Add
              </button>
            </form>
          )}
        </>
      )}
      {notice && <p className="muted small">{notice}</p>}
    </div>
  );
}
