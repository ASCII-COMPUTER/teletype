import { type FormEvent, useEffect, useState } from "react";
import { ConnectError } from "@connectrpc/connect";
import type { GetPlanResponse } from "@teletype/proto";
import { networkClient } from "./api.ts";
import { isDesktop, openExternal } from "./surface/host.ts";

const REFRESH_MS = 60_000;

/** The hosted relay's plan: seats in use, and who holds them. Nothing for a relay of your own. */
export function RelayPlan({ relayUrl }: { relayUrl: string }) {
  const [plan, setPlan] = useState<GetPlanResponse>();
  const [error, setError] = useState<string>();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState<string>();
  const [seats, setSeats] = useState("");
  const [notice, setNotice] = useState<string>();
  const [link, setLink] = useState<{ href: string; label: string }>();

  async function load() {
    try {
      setPlan(await networkClient.getPlan({}));
      setError(undefined);
    } catch (err) {
      setError(err instanceof ConnectError ? err.rawMessage : String(err));
    }
  }

  useEffect(() => {
    void load();
    const t = setInterval(() => void load(), REFRESH_MS);
    return () => clearInterval(t);
  }, [relayUrl]);

  async function release(nodeId: string, name: string) {
    if (!window.confirm(`Release ${name || nodeId.slice(0, 11)}'s relay seat? It can take a seat again later if one is free.`)) return;
    setBusy(nodeId);
    try {
      await networkClient.releaseRelaySeat({ nodeId });
      await load();
    } catch (err) {
      setError(err instanceof ConnectError ? err.rawMessage : String(err));
    } finally {
      setBusy(undefined);
    }
  }

  async function buy(e: FormEvent) {
    e.preventDefault();
    const n = Number(seats);
    if (!Number.isInteger(n) || n < 1) return;
    setBusy("buy");
    setNotice(undefined);
    setLink(undefined);
    try {
      const res = await networkClient.buyRelaySeats({ paidSeats: n });
      if (res.checkoutUrl) {
        setLink({ href: res.checkoutUrl, label: "Open the checkout" });
        await openExternal(res.checkoutUrl);
        setNotice("The plan updates once the payment goes through.");
      } else {
        setNotice(`The subscription now has ${n} paid seat${n === 1 ? "" : "s"}.`);
        setTimeout(() => void load(), 3000);
      }
    } catch (err) {
      setNotice(err instanceof ConnectError ? err.rawMessage : String(err));
    } finally {
      setBusy(undefined);
    }
  }

  async function billing() {
    setBusy("billing");
    setNotice(undefined);
    setLink(undefined);
    try {
      const res = await networkClient.getBillingPortal({});
      setLink({ href: res.url, label: "Open billing" });
      await openExternal(res.url);
    } catch (err) {
      setNotice(err instanceof ConnectError ? err.rawMessage : String(err));
    } finally {
      setBusy(undefined);
    }
  }

  if (error) return <p className="muted small" title={error}>Relay plan unavailable</p>;
  if (!plan?.hosted) return null;
  const full = plan.relayNodesUsed >= plan.relayNodesAllowed;
  return (
    <div className="relay-plan">
      <p className="muted small">
        {plan.plan === "free" ? "Free plan" : `Plan: ${plan.plan}`}
        {plan.status && plan.status !== "active" ? ` (${plan.status.replace(/_/g, " ")})` : ""} · relay seats{" "}
        {plan.relayNodesUsed}/{plan.relayNodesAllowed}{" "}
        <button type="button" className="link" onClick={() => setOpen(!open)}>
          {open ? "hide" : "details"}
        </button>
      </p>
      {plan.relayRole === "guest" && <p className="muted small">This node is connected as a guest until the relay's control plane learns of it.</p>}
      {full && !open && (
        <p className="muted small">
          Every seat is taken; another node can't use the relay until one is released{plan.billingAvailable ? " or paid for" : ""}.
        </p>
      )}
      {open && (
        <ul className="members">
          {plan.seats.map((s) => (
            <li key={s.nodeId}>
              <span className={s.active ? "dot" : "dot dot-idle"} />
              <span className="member-name" title={s.nodeId}>
                {s.name || s.nodeId.slice(0, 11)}
              </span>
              <span className="muted small">
                {s.active ? `used ${new Date(Number(s.lastSeen?.seconds ?? 0n) * 1000).toLocaleDateString()}` : "lapsed"}
              </span>
              <button type="button" className="link" disabled={busy === s.nodeId} onClick={() => void release(s.nodeId, s.name)}>
                release
              </button>
            </li>
          ))}
          {plan.seats.length === 0 && <li className="muted small">No node has used the relay yet.</li>}
        </ul>
      )}
      {open && plan.billingAvailable && (
        <form className="relay-billing" onSubmit={(e) => void buy(e)}>
          <label className="muted small">
            Paid seats{" "}
            <input
              type="number"
              min={1}
              max={1000}
              value={seats}
              onChange={(e) => setSeats(e.target.value)}
              placeholder={String(plan.relayNodesPaid || 1)}
            />
          </label>
          <button type="submit" disabled={busy === "buy" || !seats}>
            {plan.relayNodesPaid > 0 ? "Change" : "Buy"}
          </button>
          {plan.subscribed && (
            <button type="button" className="link" disabled={busy === "billing"} onClick={() => void billing()}>
              billing
            </button>
          )}
        </form>
      )}
      {(notice || link) && (
        <p className="muted small">
          {notice}{" "}
          {link && (
            <a
              href={link.href}
              target="_blank"
              rel="noopener noreferrer"
              onClick={(e) => {
                // The desktop app's webview doesn't open new windows: hand the link to the browser.
                if (isDesktop()) {
                  e.preventDefault();
                  void openExternal(link.href);
                }
              }}
            >
              {link.label}
            </a>
          )}
        </p>
      )}
    </div>
  );
}
