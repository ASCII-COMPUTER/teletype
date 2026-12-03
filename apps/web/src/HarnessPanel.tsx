import { useCallback, useEffect, useState } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { HarnessStatus } from "@teletype/proto";
import { agentClient } from "./api.ts";

const names: Record<string, string> = { "claude-code": "Claude Code", codex: "Codex" };

function errorText(err: unknown): string {
  return err instanceof ConnectError ? err.rawMessage : String(err);
}

// HarnessPanel shows the external harnesses on this node: whether each CLI is installed
// and signed in, and with what (a Claude or ChatGPT subscription, or an API key).
export function HarnessPanel() {
  const [harnesses, setHarnesses] = useState<HarnessStatus[]>();
  const [checking, setChecking] = useState(false);
  const [error, setError] = useState<string>();

  const check = useCallback(async () => {
    setChecking(true);
    try {
      const res = await agentClient.listHarnesses({});
      setHarnesses(res.harnesses);
      setError(undefined);
    } catch (err) {
      setError(errorText(err));
    } finally {
      setChecking(false);
    }
  }, []);

  useEffect(() => {
    void check();
  }, [check]);

  return (
    <>
      <div className="side-head">
        <h2>Harnesses</h2>
        <button type="button" className="link" onClick={() => void check()} disabled={checking}>
          {checking ? "Checking…" : "Check again"}
        </button>
      </div>
      {error && <p className="error">{error}</p>}
      {!harnesses ? (
        <p className="muted">{checking ? "Checking sign-in…" : "—"}</p>
      ) : (
        <ul className="members">
          {harnesses.map((h) => (
            <li key={h.name} title={h.problem || h.cli}>
              <span className={h.signedIn ? "dot" : h.cli ? "dot dot-down" : "dot dot-idle"} />
              <span className="member-name">
                {names[h.name] ?? h.name}
                {h.version && <span className="muted"> {h.version}</span>}
              </span>
              <span className="muted small">
                {h.signedIn ? h.account || "signed in" : h.cli ? "not signed in" : "not installed"}
              </span>
            </li>
          ))}
        </ul>
      )}
      {harnesses
        ?.filter((h) => !h.signedIn && h.problem)
        .map((h) => (
          <p key={h.name} className="muted small">
            {names[h.name] ?? h.name}: {h.problem}
          </p>
        ))}
    </>
  );
}
