import { useCallback, useEffect, useState, type ReactNode } from "react";
import type { GetNetworkResponse, NodeInfo } from "@teletype/proto";
import { agentClient, networkClient, nodeClient } from "./api.ts";
import { Agents } from "./Agents.tsx";
import { FOLDERS, Inbox, useInbox, useLooseApprovals, type Directory, type Folder } from "./Inbox.tsx";
import { Machines } from "./Machines.tsx";
import { RunbookPanel } from "./RunbookPanel.tsx";
import { Avatar, Icon, errorText, initials } from "./ui.tsx";

const POLL_MS = 5000;

type Route = { view: "inbox"; folder: Folder; thread?: string } | { view: "agents"; id?: string } | { view: "machines" } | { view: "runbooks" };

/** parseRoute reads the view from the URL: "#working", "#inbox/<thread>", "#agents/ops", "#machines"… */
function parseRoute(): Route {
  const [head = "", ...rest] = window.location.hash.replace(/^#/, "").split("/");
  const tail = rest.join("/");
  switch (head) {
    case "inbox":
    case "needs": // what needs you is at the top of the inbox
    case "working":
    case "board":
    case "done":
      return { view: "inbox", folder: head === "needs" ? "inbox" : head, thread: /^[0-9a-f]+$/.test(tail) ? tail : undefined };
    case "agents":
      return { view: "agents", id: tail ? decodeURIComponent(tail) : undefined };
    case "machines":
    case "node":
      return { view: "machines" };
    case "runbooks":
      return { view: "runbooks" };
    default:
      return { view: "inbox", folder: "inbox" };
  }
}

function routeHash(r: Route): string {
  switch (r.view) {
    case "inbox":
      return r.thread ? `#${r.folder}/${r.thread}` : r.folder === "inbox" ? "" : `#${r.folder}`;
    case "agents":
      return r.id ? `#agents/${encodeURIComponent(r.id)}` : "#agents";
    default:
      return `#${r.view}`;
  }
}

/** bar: the desktop app's node picker, shown at the foot of the sidebar. */
export function App({ bar }: { bar?: ReactNode } = {}) {
  const [route, setRoute] = useState<Route>(parseRoute);
  const [compose, setCompose] = useState<{ to: string; n: number }>();
  const [node, setNode] = useState<NodeInfo>();
  const [network, setNetwork] = useState<GetNetworkResponse>();
  const [dir, setDir] = useState<Directory>({ specialists: [], members: [] });
  const [error, setError] = useState<string>();
  const inbox = useInbox();
  const loose = useLooseApprovals();

  const go = useCallback((r: Route) => {
    setRoute(r);
    const h = routeHash(r);
    if (window.location.hash !== h) history.replaceState(null, "", h || window.location.pathname + window.location.search);
  }, []);

  const refresh = useCallback(async () => {
    const [info, net, specs] = await Promise.allSettled([nodeClient.getNodeInfo({}), networkClient.getNetwork({}), agentClient.listSpecialists({})]);
    if (info.status === "fulfilled") {
      setNode(info.value.node);
      setError(undefined);
    } else {
      setError(`Can't reach the runtime: ${errorText(info.reason)}`);
    }
    if (net.status === "fulfilled") setNetwork(net.value);
    setDir((d) => ({
      specialists: specs.status === "fulfilled" ? specs.value.specialists : d.specialists,
      members: net.status === "fulfilled" ? net.value.members : d.members,
    }));
  }, []);

  useEffect(() => {
    void refresh();
    const timer = setInterval(() => void refresh(), POLL_MS);
    return () => clearInterval(timer);
  }, [refresh]);

  // Links such as "#runbooks" switch views.
  useEffect(() => {
    const onHash = () => setRoute(parseRoute());
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);

  const startCompose = useCallback(
    (to = "") => {
      setCompose((c) => ({ to, n: (c?.n ?? 0) + 1 }));
      go({ view: "inbox", folder: route.view === "inbox" ? route.folder : "inbox" });
    },
    [go, route],
  );

  // C starts a new thread from anywhere.
  useEffect(() => {
    function onKey(e: KeyboardEvent) {
      const el = e.target as HTMLElement | null;
      if (e.metaKey || e.ctrlKey || e.altKey || e.isComposing || e.key !== "c") return;
      if (el && (el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.tagName === "SELECT" || el.isContentEditable)) return;
      e.preventDefault();
      startCompose();
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [startCompose]);

  // The tab says what's waiting.
  const counts = inbox.counts;
  useEffect(() => {
    const n = (counts?.needsYou ?? 0) + loose.items.length + (counts?.unread ?? 0);
    document.title = n > 0 ? `(${n}) Teletype` : "Teletype";
  }, [counts, loose.items.length]);

  const members = network?.members ?? [];
  const up = members.filter((m) => m.isSelf || m.status?.online).length;
  const self = members.find((m) => m.isSelf);

  // What needs you counts on the Inbox, which turns white while anything does.
  const needsYou = (counts?.needsYou ?? 0) + loose.items.length;
  function count(f: Folder): number {
    if (f === "inbox") return needsYou + (counts?.unread ?? 0);
    if (f === "working") return counts?.working ?? 0;
    if (f === "board") return counts?.board ?? 0;
    return 0;
  }

  const onSelectThread = useCallback(
    (id?: string) => {
      setCompose(undefined);
      go({ view: "inbox", folder: route.view === "inbox" ? route.folder : "inbox", thread: id });
    },
    [go, route],
  );
  const closeCompose = useCallback(() => setCompose(undefined), []);

  return (
    <div className="app">
      <aside className="side">
        <div className="brand">
          <span className="mark">T</span>
          <span>Teletype</span>
        </div>
        <button type="button" className="new" onClick={() => startCompose()} title="New thread (C): to an agent, or to the board">
          <Icon name="plus" />
          <span>New thread</span>
          <kbd>C</kbd>
        </button>
        <nav className="navs" aria-label="Threads">
          {FOLDERS.map((f) => {
            const n = count(f.id);
            const sel = route.view === "inbox" && route.folder === f.id;
            return (
              <button
                key={f.id}
                type="button"
                className={"nav" + (sel ? " sel" : "")}
                aria-current={sel ? "page" : undefined}
                onClick={() => {
                  setCompose(undefined);
                  go({ view: "inbox", folder: f.id });
                }}
              >
                <Icon name={f.icon} />
                <span>{f.label}</span>
                {n > 0 && <span className={"c" + (f.id === "inbox" && needsYou > 0 ? " hot" : "")}>{n}</span>}
              </button>
            );
          })}
        </nav>

        <div className="sec">
          <span>Agents</span>
          <button type="button" className={"sec-act" + (route.view === "agents" ? " sel" : "")} onClick={() => go({ view: "agents" })}>
            Manage
          </button>
        </div>
        <div className="agents">
          {dir.specialists.map((s) => (
            <button key={s.id} type="button" className="agent" onClick={() => startCompose(`@${s.id}`)} title={`New thread to @${s.id}${s.description ? ": " + s.description : ""}`}>
              <Avatar text={initials(s.id)} size="sm" online={s.runsHere || s.runsOn.length > 0} />
              <span>@{s.id}</span>
              <i>{s.runsHere ? "here" : (s.runsOn[0] ?? "nowhere")}</i>
            </button>
          ))}
          <button type="button" className="agent" onClick={() => startCompose("general")} title="New thread to the general agent on this machine">
            <Avatar text="G" size="sm" online={!error} />
            <span>General</span>
            <i>{self?.name ?? node?.name ?? ""}</i>
          </button>
        </div>

        <div className="sec">
          <span>Network</span>
        </div>
        <nav className="navs" aria-label="Network">
          <button type="button" className={"nav narrow" + (route.view === "agents" ? " sel" : "")} onClick={() => go({ view: "agents" })}>
            <Icon name="agents" />
            <span>Agents</span>
          </button>
          <button type="button" className={"nav" + (route.view === "machines" ? " sel" : "")} onClick={() => go({ view: "machines" })}>
            <Icon name="machines" />
            <span>Machines</span>
            {members.length > 1 && <span className="c">{members.length}</span>}
          </button>
          <button type="button" className={"nav" + (route.view === "runbooks" ? " sel" : "")} onClick={() => go({ view: "runbooks" })}>
            <Icon name="runbooks" />
            <span>Runbooks</span>
          </button>
        </nav>

        <div className="foot">
          {bar}
          <div className="status" title={node?.nodeId}>
            <span className={error ? "dot dot-down" : "dot"} />
            {node ? (
              <span>
                {node.name} · {error ? "unreachable" : members.length > 1 ? `${up} of ${members.length} online` : "online"}
              </span>
            ) : (
              <span>{error ? "unreachable" : "connecting…"}</span>
            )}
          </div>
        </div>
      </aside>

      <main className="work">
        {error && <div className="banner">{error}</div>}
        {route.view === "inbox" ? (
          <Inbox
            folder={route.folder}
            data={inbox}
            loose={loose}
            dir={dir}
            selected={route.thread}
            onSelect={onSelectThread}
            compose={compose}
            onCompose={startCompose}
            onCloseCompose={closeCompose}
          />
        ) : route.view === "agents" ? (
          <Agents dir={dir} selected={route.id} onSelect={(id) => go({ view: "agents", id })} onSend={startCompose} onChanged={() => void refresh()} />
        ) : route.view === "runbooks" ? (
          <RunbookPanel />
        ) : (
          <Machines node={node} network={network} onChange={refresh} />
        )}
      </main>
    </div>
  );
}
