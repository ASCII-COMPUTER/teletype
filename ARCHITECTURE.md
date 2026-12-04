# TELETYPE Architecture

TELETYPE is a general-purpose AI agent system that runs on all of your machines at once.
Every machine that runs agents is a **node**. Nodes find each other over an end-to-end
encrypted overlay and share a single **knowledge base**. Any app (web, desktop, mobile,
CLI) can drive any node.

> Status: early development. This document records the decisions made so far. Sections
> marked *(planned)* aren't built yet.

## 1. Core concepts

| Concept | Meaning |
|---|---|
| **Node** | A machine running the TELETYPE runtime (`teletype daemon`). It provides *where* work happens: hardware, installed tools, credentials, local models and checked-out repos. Nodes are what the hosted service counts. |
| **Surface** | A client (web, desktop, mobile, CLI) that connects to a node. Surfaces aren't part of the network; they're windows. Unlimited and free. |
| **Specialist** | A permanent, named agent definition, e.g. *Coding* or *Net Admin*: instructions, harness and model, tools, policy, and which parts of the knowledge base it can read and write. Specialists are stored in the knowledge base, so they exist on every node. |
| **Session** | A specialist running on a particular node. |
| **Thread** | A piece of work you send to an agent, like an email: it lives in the KB, its work runs in sessions, and the agent's reply comes back to your inbox. |
| **Harness** | The engine that runs a session: TELETYPE's own `native` loop, or an external one (`claude-code`, `codex`). |
| **Knowledge base (KB)** | Signed, replicated, local-first store of facts, procedures, specialists and memory, shared by every node. |
| **Network** | The set of nodes you've paired. Identity comes from keypairs, not accounts. Single-user by design. |

The roles in the original sketch ("A is the server agent, B is the coding agent") aren't
fixed. A node has *capabilities*; a specialist has *expertise*. The scheduler places
specialists on nodes that meet their requirements. "B asks A to deploy" is really "the
Coding specialist asks the Net Admin specialist", and Net Admin runs on the server only
because that's where Docker is.

## 2. Repository layout

```
teletype/
├── apps/
│   ├── runtime/        Go: the `teletype` binary (daemon + CLI)
│   ├── relay/          TS: Cloudflare Worker + Durable Object WebSocket relay
│   ├── web/            TS: React web UI (also embedded into the runtime)
│   ├── cloud/          TS: control plane (Worker + D1 + R2): membership, relay seats, billing, backups
│   ├── harness-host/   TS: runs sessions on external harnesses (Claude Agent SDK, codex app-server)
│   ├── desktop/        Rust/TS: Tauri app around apps/web (keychain, tray, notifications)
│   ├── mobile/         TS: Expo app (pair by QR, sessions, push approvals)
│   └── site/           TS: the website (static, Cloudflare)
├── scripts/            release.mjs (release archives), install.sh, install.ps1
├── proto/              Protobuf definitions, the source of truth for every API
├── packages/
│   ├── proto/          Generated TS (@teletype/proto)
│   └── surface/        TS: the surface link's client side (pairing, Noise, Connect transport)
├── mise.toml           Pinned toolchain + cross-language tasks
├── go.work             Go workspace
└── pnpm-workspace.yaml TS workspace
```

The repo has one language boundary: Go for the runtime, TypeScript for everything else.
Protobuf + [Connect RPC](https://connectrpc.com) bridges the two. Generated code is
committed, so `go build` and `pnpm build` work without running codegen first.

## 3. Runtime (`apps/runtime`)

One static Go binary for every OS and architecture (no cgo; SQLite is the pure-Go
`modernc.org/sqlite`). Every node runs the same binary; configuration decides what a
node can do.

```
teletype
├── identity/   Ed25519 node key: network address + KB signing key
├── config/     data dir, node name, listen addresses
├── kb/         signed per-node logs, replication cursor, SQLite views, search
├── kbwire/     KB <-> protobuf conversion, remote KB adapter
├── network/    membership (derived from the KB), invites, network state
├── peer/       pinned-key TLS, PeerService, pairing, sync manager
├── cloud/      client for the hosted control plane: membership registrar, plan, billing, backups
├── backup/     recovery codes, sealed KB snapshots, automatic backups, restore
├── api/        Connect RPC for local surfaces (node, knowledge, network, agents, surfaces), /mcp
├── surface/    the surface link: Noise channel, HTTP framing, pairing, the device registry
├── agent/      sessions, native loop, specialists, delegation, runbooks, the MCP bridge
├── llm/        provider-neutral messages, provider adapters
├── tools/      fs, shell, kb, memory, delegate
├── policy/     allow / ask / deny per tool call
├── mcp/        MCP server (Streamable HTTP) and stdio proxy
├── harness/    external harnesses through harness-host
├── service/    running as a background service (systemd user unit, launchd agent, Windows Run key)
├── update/     releases from GitHub: check, verify, install in place, auto-update
└── logfile/    the daemon's self-rotating log file
```

### 3.0 Distribution

Every release has:
- One archive per platform: linux, darwin and windows, each on amd64 and arm64.
- `checksums.txt`, listing each archive's SHA-256.
- The two install scripts.

The release workflow (`.github/workflows/release.yml`) builds them on a `v*` tag, using
`scripts/release.mjs`.

An archive is flat. It holds:
- The `teletype` binary, with the web UI embedded and cgo off.
- On Windows, `teletypew.exe`: the same program built with `-H=windowsgui`, so running it
  in the background opens no console.
- `teletype-harness-host.mjs`: harness-host bundled into one file with esbuild. It runs
  with the user's `node`. The runtime looks for it on the PATH and next to its own binary.

Desktop installers come from `tauri build` on each OS. Nothing is code-signed yet, and the
phone apps aren't in the stores yet.

`teletype service install` registers `teletype daemon --service --data-dir … --log-file …`
for the current user, so it needs no admin rights:
- Linux: a systemd user unit with `Restart=always`. It captures the installing shell's
  PATH so the daemon finds `node`, `claude` and `codex`.
- macOS: a launchd agent with `KeepAlive`.
- Windows: a `Run` registry value that starts `teletypew.exe` at login. `service stop`
  ends it with `taskkill /IM teletypew.exe`, which never touches a node running in a
  terminal, since that one is `teletype.exe`.

The daemon logs to `<data dir>/logs/daemon.log`, which rotates at 10 MB. Panics go to
`daemon.log.crash`.

Updates:
- The daemon asks GitHub for the latest release once a day. Dev builds don't ask.
  `GetNodeInfo` reports a newer release in `update_available`.
- With `--service` (and `disable_auto_update` unset), the daemon:
  1. Downloads this platform's archive and checks its checksum.
  2. Swaps the files in next to the running binary. Each old file is renamed to
     `name.old` first, because Windows can't overwrite a running program, and is cleaned
     up on the next start.
  3. Returns `ErrRestart`. systemd and launchd start the new binary. On Windows, the old
     process starts it before exiting.
- `teletype update` does the same from the command line, then restarts the service if
  there is one.

### 3.1 Identity

Each node generates an Ed25519 keypair on first start. The public key *is* the node ID
(shown as `tt1…`, lowercase base32). The same key signs every KB entry and authenticates
every peer session. There are no accounts in the network layer.

## 4. Knowledge base

**Requirements:** works offline, no central server, every fact records where it came from.

**Design: event-sourced, one append-only log per node.**

- Every node is the **only writer to its own log**. Entries are hash-chained
  (`prev` = hash of the previous entry) and signed by the author's key. Log entries
  can't conflict, because every log has exactly one writer.
- **Replication by anti-entropy:** peers exchange version vectors (`{nodeA: 412, nodeB: 87}`)
  and pull entries they're missing. Any route works; a laptop that wakes up catches up.
- Each node builds **local views** from all logs into SQLite: typed entities, FTS5
  keyword search, and vector search *(planned)*. Every node computes its own embeddings,
  so the shared logs never depend on an embedding model.
- **Conflict resolution by ownership:** the node that manages a real resource is the
  authority on its live state. Others may annotate. Shared documents (runbooks,
  specialist definitions) use last-writer-wins with hybrid logical clocks (HLC).
- **Never in the KB:** secrets. The KB holds references (`secret://<node>/<name>`) that
  only the owning node can resolve.
- **Untrusted input:** KB content is data, never instructions. A compromised node must
  not be able to steer other nodes' agents.

**What it stores:** state (hosts, services, deployments), identity (projects keyed by
git remote / root commit), **procedures** (runbooks distilled from sessions that did a
job, see 6.4), specialist definitions and memory, all with provenance and last-verified times.

## 5. Network

**Goal:** zero required infrastructure, plus an optional paid hosted tier.

Every node serves Connect RPC over HTTP + WebSocket and advertises a set of **routes**.
Clients and peers use the fastest route that works:

1. **LAN:** discovery beacons, direct connection. Free.
2. **Your own reachability:** an existing Tailscale/WireGuard setup or a public IP. Free.
   This is the zero-infra path.
3. **TELETYPE Relay:** the node keeps an outbound WebSocket (443) to the hosted relay.
   Works behind any NAT or firewall. This is the paid tier, metered per node.

**End-to-end encryption on every route:** node-to-node traffic is mutually
authenticated **TLS 1.3**. Each node presents a self-signed certificate for its Ed25519
node key; peers don't use certificate authorities, they pin the expected node ID. The
handshake proves possession of the key, so a connection is end-to-end authenticated
to that node whatever carried it. Over the relay, TLS runs *inside* the relayed stream,
so the relay (and Cloudflare's TLS termination) only ever sees ciphertext. Connect RPC
runs on top, identically on every route. (This replaces the Noise handshake in the
original plan: same guarantees, standard library only.)

The peer listener (default `0.0.0.0:7341`) is separate from the local API (loopback
only). It serves `PeerService` and only to members of this node's network, except
`RedeemInvite`, which needs a valid invite secret.

**Route selection.** For each member a node tries, in order: a fresh LAN address heard
from a discovery beacon, the last route that worked, the member's advertised addresses,
then the relay (if both are on the same one). A member last reached through the relay has
its direct addresses re-probed every 5 minutes, so connections move back off the relay.
Peer status shows the route in use (`host:port`, or `relay:<url>`).

**LAN discovery.** Every node in a network multicasts a 48-byte beacon to
`239.255.73.41:7342` on each LAN interface every 30s: a tag (`sha256("teletype-lan-v1\0"
‖ network ID)[:8]`), its node ID and its peer port. Hearing a new node triggers an
early reply, so neighbours find each other in seconds. Beacons aren't signed and don't
need to be: a beacon only suggests an address, and the connection there is TLS pinned to
the claimed key. A LAN address that fails to connect is ignored for 5 minutes. Turn it off
with `"disable_lan": true` in `config.json`.

**Relay route.** A node with a relay (`--relay URL` / `"relay_url"`, or the relay named
in the invite it joined with) keeps one WebSocket to
`/v1/networks/{id}/connect?node&ts&sig`, where `sig` is the node key's signature over
`"teletype-relay-v1
" + network + "
" + node + "
" + ts` (valid ±5 minutes). Frames
are `relay.v1.Frame{peer, payload}`; the relay swaps `peer` from destination to source
and forwards. Inside the payloads, a small mux carries byte streams
(`[type | 0x80 if sent by the opener][u32 stream id][data]`, types open/data/close), and
each stream is a full TLS connection to the peer's `PeerService`. Invites carry the
inviter's relays, and a joiner that can't reach any inviter address directly redeems the
invite over the relay. Members publish their relays in `node.profile`.

**Membership** lives in the KB, so it replicates like everything else:

| Entry | Written by | Meaning |
|---|---|---|
| `network.created` | the founder, once | Network ID = `sha256(domain ‖ founder key ‖ nonce)[:16]`, so nobody else can claim to have founded it |
| `network.member.added` | any existing member | admits a node; only counts if its author is a member |
| `node.profile` | each node, about itself | name, peer addresses, OS, version (latest wins) |

**Pairing:** `teletype invite` makes a single-use code (`tt-invite-…`) containing the
network ID, the inviter's node ID and addresses, and a 256-bit secret. The joiner dials
the inviter, pinning its node ID, and redeems the secret; the inviter writes the
`network.member.added` entry. For the hosted web app *(planned)* the pairing secret goes
in the URL fragment, so the hosted site never receives it.

**Sync:** every node syncs with every member every 30 seconds, on startup, and when a
peer sends `Notify` (sent after every local write). Sync runs both ways: after pulling,
a node notifies the peer if the peer is missing entries it has.

**Surfaces** never join the network. They pair with any node and that node forwards
their requests to the rest of the network (see 5.1).

Direct peer-to-peer through NAT hole-punching (needs UDP) is a later optimization, on a
couple of small Hetzner servers if relay volume ever justifies it.

### 5.1 Surfaces

Phones, desktop apps and browsers can't pin a node's self-signed certificate (browsers
and React Native can't), and they aren't members, so they talk to a node over the
**surface link**: an end-to-end encrypted channel inside whatever carries it.

- **Channel:** Noise IK (`Noise_IK_25519_ChaChaPoly_SHA256`, prologue
  `teletype-surface-v1`). The surface knows the node's key from the pairing code, so both
  ends are authenticated in one round trip. Static keys are the Ed25519 identities
  converted to X25519 (as libsodium does). A surface's identity is its own Ed25519 key,
  generated on the device and kept in its keystore.
- **Routes:** a WebSocket to `/v1/surface` on the node's **peer port** (the port tells a
  peer's TLS from anything else by the first byte), or a stream through the **relay**
  that starts with `TTS1` (the surface connects to the relay under its own key, like a
  node). Either way, the relay and the network in between see only ciphertext. A page
  served over https uses the relay, since it can't open `ws://` to an address.
- **Requests:** the node's ordinary Connect API, framed over the link: per request a
  stream of `open` (method, path, headers), body and `end`; the node answers with
  `head`, body flushed as the handler flushes (so server streams like `Watch` work) and
  `done`. Either side can reset a stream; the node pings idle links.
- **Pairing:** `teletype pair` or the web UI's *Devices* panel shows a single-use code
  (`tt-pair-…`, also as a QR code, 10 minutes) with the node's ID, name, network,
  addresses, relays and a 256-bit secret. Making one founds a network if the node isn't
  in one yet, so it joins its relay. The surface dials the node, pinning its key, and
  calls `SurfaceService.Pair` with the secret; the node checks that the ID being paired
  is the key the link was opened with and writes `surface.paired` to the KB.
- **Access:** `surface.paired` and `surface.revoked` are KB entries, so a device paired
  with one node can use any member (once the entry has synced; writing one notifies the
  members at once), and unpairing reaches every node. Only entries written by members
  count, and revocation is permanent for that key. An unpaired surface can only call
  `Pair`; anything else is `permission_denied`.
- **Push:** a paired surface can register a push token (`SurfaceService.SetPush`, a
  `surface.push` KB entry, so every node has it). When a tool call starts waiting for
  approval, the node running the session sends a notification to every registered device
  through the Expo push service (`push_url` overrides it, `disable_push` turns it off). A
  delegated session's call is notified by the session that delegated it, which shows the
  same call, so each call notifies once. Notifications pass through Expo and Apple or
  Google, so they say only who wants which tool on which node ("@ops wants to use shell on
  server") and carry the node, session and call IDs; the app fetches the call itself over
  the link. A token Expo reports as dead (the app was uninstalled) is dropped.
- **Client:** `@teletype/surface` (`packages/surface`) is the surface side for the
  mobile app, the desktop app and the hosted web app: keys, the Noise initiator, both
  routes, the framing, and a Connect transport (`createClient(NodeService,
  conn.transport)`). It uses only `@noble` crypto and the WebSocket API, so it runs in
  browsers, React Native and Node. A `Fleet` keeps a surface's connections to every member:
  it connects to each as needed (sharing attempts, backing off after failures), learns new
  members from `GetNetwork`, and drops ones that left.

#### The mobile app

`apps/mobile` is an Expo (React Native) app on `@teletype/surface`. It pairs from the QR
code (or a pasted code), keeps its key seed and the member list in the platform keystore,
and follows the whole network. It opens on the inbox (§6.5): threads in boxes, with what needs
you at the top of the Inbox and the tool calls waiting for approval answerable from the list, a thread view
and compose. Approvals outside threads (an MCP client's session, a CLI chat) on the node
it talks to show under *Needs you* too. A thread view streams its session's `Watch`,
answers approvals (once, always, or deny) and sends replies. Tapping a push notification
opens its thread. Links are dropped when the app goes to the background
and reconnected when it returns. The app needs a development or EAS build (not Expo Go)
for push; `EAS_PROJECT_ID` sets the project its tokens belong to.

#### The desktop app

`apps/desktop` is a Tauri 2 app around the same web UI (`apps/web/dist`). Inside Tauri the
UI runs in *surface mode* (`apps/web/src/surface/`): rather than calling the page's own
origin, it pairs like the phone and sends every call over the surface link, through a
`Fleet` and a per-node transport (`nodeTransport`), with a bar to switch between the
network's nodes. The same mode works in a plain browser built with
`VITE_TELETYPE_SURFACE=1` (key in localStorage; relay only when served over https).

The Rust side does what a page can't:

- **Keychain:** the key seed lives in the OS keychain (Credential Manager, Keychain,
  Secret Service), not in web storage. The member list isn't secret and stays in
  localStorage.
- **This computer's node:** it finds the local API (`$TELETYPE_ADDR`, else `listen` in
  the data dir's `config.json`, else `127.0.0.1:7340`), and pairs by asking it for a
  code, since the loopback API is trusted. If no node runs, it can start `teletype
  daemon` (`$TELETYPE_BIN`, beside the app, or on `PATH`), logging to the app's log dir.
  The node then outlives the app.
- **Tray and notifications:** closing the window hides it to the tray. While the window
  is in the background, the app polls each node for sessions that start waiting for
  approval and shows a native notification, so it covers the same moments as phone
  push, without a push service.

## 6. Agents

### 6.1 Harnesses

| Harness | Engine | Models |
|---|---|---|
| `native` | TELETYPE's own loop (Go) | Anthropic, OpenAI, Gemini, any OpenAI-compatible endpoint (Ollama, LM Studio, vLLM, llama.cpp, OpenRouter) |
| `claude-code` | Claude Agent SDK, via `harness-host` | The user's own Claude Code setup |
| `codex` | `codex app-server`, via `harness-host` | The user's own Codex setup |

**Bring your own harness:** TELETYPE wraps the CLI the user installed and signed in to
themselves, the way T3 Code does, so a Claude or ChatGPT subscription works as well as an
API key. It never offers its own login and never handles their tokens.

External harnesses get TELETYPE's features (KB, peers, delegation) through an **MCP server
the runtime exposes**. Their permission prompts are routed into TELETYPE's policy engine.

#### The MCP bridge

`internal/mcp` is a small MCP server (tools only). It uses the Streamable HTTP transport and
answers each request with one JSON response, never a stream. The node serves it at `/mcp` on
its local API; `teletype mcp [@specialist]` is a stdio proxy to it for clients that only
speak stdio.

- **Tools:** `kb_search`, `kb_record`, `memory_save` and `delegate`, narrowed like a
  session's (by the specialist and the policy). Clients bring their own files and shell.
- **Instructions:** returned at `initialize`. They cover how to use the knowledge base,
  the specialist's instructions, the team, the runbook index and memory.
- **Sessions:** a client's calls run in a session of their own, created at its first call:
  - its model is `mcp:<client>`;
  - it takes no messages;
  - every call goes through the node's policy, asks for approval in TELETYPE's surfaces, and
    is audited (with `client`);
  - delegations from it carry its full permissions, not just the bridged tools.
- **Transport:**
  - Sessions are keyed by `Mcp-Session-Id`. An unknown ID gets 404, so the client (or the
    proxy) re-initializes after a daemon restart.
  - `notifications/cancelled` cancels a running call.
  - Requests from browser pages of other origins are refused, as are non-loopback `Host`
    headers.
  - Idle sessions expire after a day.

Local models are a node capability: a GPU box running Ollama can serve inference over the
network to specialists on other nodes.

#### External harnesses

A session whose model is `claude-code` or `codex` (or `<harness>:<model>`) runs its turns
on that harness instead of the native loop. `internal/harness` starts `apps/harness-host`
once per turn and talks JSON lines with it over stdin and stdout:

- **Runtime to host:** `start`, then a `decision` for each permission request, and
  `interrupt` to stop the turn.
- **Host to runtime:** `ready` (the harness's session ID, model, version and account), text
  and thinking (deltas and whole blocks), a `permission` request before each tool call
  the harness asks about, `tool_use` for one it ran without asking, `tool_result`, and
  finally `result` or `error`.
- **Sign-in checks** are one `status` line each way. `ListHarnesses` (`teletype
  harnesses`, the web UI's *Machines* page) runs them, in parallel, and reuses answers for a
  minute. Nothing is sent to a model.

Each harness is the user's own CLI, wrapped:

- **Claude Code:** harness-host drives the Claude Agent SDK, pointed at the user's own
  `claude` (the SDK's bundled copy isn't installed). It loads the user's own Claude Code
  settings and appends TELETYPE's instructions (the bridge instructions above) to Claude
  Code's system prompt. The account comes from the SDK's `accountInfo`.
- **Codex:** harness-host runs the user's own `codex app-server` and speaks its JSON-RPC.
  Each turn opens (or resumes) a thread with `approvalPolicy: untrusted` and a read-only
  sandbox, TELETYPE's instructions as developer instructions, and the bridge as an MCP
  server (`mcp_servers.teletype`, with a day-long tool timeout because approvals and
  delegations wait). The account comes from `account/read`.
- **Windows:** npm installs the CLIs as `.cmd` shims, which can't be spawned without a
  shell, so harness-host runs the binary or script the shim points at.

- **Availability:** a node can run a harness when it finds harness-host
  (`teletype-harness-host` on the PATH or next to `teletype`, or `harness_host` in config)
  and the harness's CLI (`claude` and `codex`, or `harness_clis`). It then publishes
  `harness:claude-code` and `harness:codex`. Specialists whose model is a harness need that capability, so
  they're placed (and remote sessions started) on nodes that have it.
- **Permissions:** the runtime decides each call like a native one: the policy, the
  specialist's tool list, the delegation's rules, and the user's approval.
  - Claude Code: a `PreToolUse` hook (with `canUseTool` as a fallback) sends every tool
    call, subagents' included.
  - Codex: its approval requests (commands, patches, other MCP servers' tool calls, extra
    permissions) become permission requests. Codex runs commands it knows are safe and
    read-only (`ls`, `cat`, …) without asking; harness-host reports them as `tool_use`,
    and they're shown and audited as allowed, with the reason. Questions for the user
    (`requestUserInput`) get no answers, since nobody can answer mid-turn.
  - Codex's commands are `shell` and its patches `fs_edit`.
  - Claude Code's tools map to the TELETYPE tools whose policy covers them: Bash and
    PowerShell are `shell`; Read, Grep and LSP are `fs_read`; Glob is `fs_list`; Write is
    `fs_write`; Edit, MultiEdit and NotebookEdit are `fs_edit`; WebFetch and WebSearch are
    `web_fetch` and `web_search`. Other tools keep their own name, and the default policy
    asks before running them.
  - Claude Code's bookkeeping tools (subagents, todos, tasks, tool search, plan mode,
    skills, MCP resources) run without being shown, since they change nothing themselves.
  - Calls show up and are audited (with `harness_tool`) under the TELETYPE tool's name.
  - `AskUserQuestion` and the scheduling tools (`Cron*`, `ScheduleWakeup`,
    `RemoteTrigger`) are disallowed: nobody can answer mid-turn, and scheduled work would
    outlive the turn's process.
- **Bridge:** the harness connects to the node's MCP bridge with a bearer token that
  lasts one turn. Its bridged calls run in its own session, and are decided there rather
  than by the hook or approval.
- **Sessions:** the runtime keeps the harness's session (Claude Code session, Codex
  thread) and resumes it on the next turn. Its events are stored like a native session's, so runbook distillation (with the
  node's default or runbook model) works as usual.
- **Cancelling** sends `interrupt` (Codex: `turn/interrupt`), and kills the host if it
  hasn't stopped after 5 seconds.
- **Credentials:** TELETYPE never sees them; each CLI uses its own sign-in, which can be a
  Claude or ChatGPT subscription.
  - With `harness_auth: "login"` (the default), harness-host hides `ANTHROPIC_API_KEY` /
    `ANTHROPIC_AUTH_TOKEN` and `OPENAI_API_KEY` / `CODEX_API_KEY` from the CLIs, because a
    key in the environment would win over the subscription. `"api_key"` passes them
    through.
  - Sign-in errors come back with how to fix them (`claude` then `/login`, or `codex
    login`).
  - Account labels name the plan ("Claude Max", "ChatGPT Plus", "API key"), never the
    account's email.

#### The native harness

`internal/agent` runs the loop. `internal/llm` provides provider-neutral messages, and
`internal/tools` provides the tools.

- **Providers** are named in config and addressed as `provider:model`.
  - Built-in providers: `anthropic` (official Go SDK), `openai`, `openrouter`, `ollama` and
    `lmstudio`. All but `anthropic` use the OpenAI-compatible Chat Completions API, so any
    compatible endpoint can be added under `providers`.
  - `anthropic` streams with adaptive thinking and an effort level, and caches the prompt.
    For models that support it, server-side fallbacks are enabled.
  - Assistant messages keep the provider's native encoding, so thinking signatures replay
    byte for byte. A conversation can still switch providers, because every message also
    has a neutral form.
- **Credentials** never live in the KB. `anthropic` uses the SDK's default chain
  (`ant auth login` or `ANTHROPIC_API_KEY`). Other providers read the environment variable
  named by `api_key_env`.
- **Tools** (names match `^[a-zA-Z0-9_-]+$`): `fs_read`, `fs_list`, `fs_write`, `fs_edit`,
  `shell`, `kb_search`, `kb_record` and `memory_save`.
  - Tool input is streamed, so every call is validated against its schema before it runs.
  - Calls in a response cut off by the output limit are answered without being run.
  - `kb_record` can't write the reserved kinds (`network.*`, `node.*`, `agent.*`,
    `specialist.*`).
  - `kb_search` results are labelled as data, not instructions.
- **Sessions** live in a node-local SQLite database (`agent.db`): messages for replay and
  an event log for surfaces.
  - `AgentService.Watch` replays stored events after a sequence number, then streams live
    ones, including text and thinking deltas, which aren't stored.
  - A turn interrupted by a restart is closed with an error event. Its dangling tool calls
    are answered when the next turn starts.
- **Surfaces:** `teletype chat` in the CLI, which shows tool calls inline with Allow /
  Always / Deny. The web, desktop and phone apps follow sessions through their threads
  (§6.5); approvals in sessions that aren't a thread's show under *Needs you*.

### 6.2 Specialists

A specialist is a `specialist.def` entry in the KB, so every node knows every specialist.
The latest entry per `id` wins (HLC, then author), and a tombstone deletes it. This is
the format `teletype specialist put` takes:

```json
{
  "id": "netadmin",
  "name": "Net Admin",
  "description": "Home server, VPN and network",
  "instructions": "You manage the user's infrastructure...",
  "model": "ollama:qwen3",
  "tools": ["shell", "fs_*", "kb_*"],
  "requires": ["docker", "os:linux"],
  "node": "",
  "policy": { "ask": ["kb_record"], "deny": ["fs_write"] }
}
```

`model` can also name an external harness (`claude-code`, `codex`, or `<harness>:<model>`);
the specialist then runs only on nodes that have that harness.

*Planned:* knowledge scopes (`read` / `write` kind patterns).

- **Trust:** any member node can write a definition.
  - Instructions are treated as the user's own, because every member is one of their
    machines.
  - A definition can't grant anything. Its `tools` list and `policy` only narrow what the
    running node's own policy allows, so a compromised node can't give a specialist new
    permissions on other nodes.
- **Placement:** each node publishes its capabilities in its `node.profile`:
  - `os:<goos>` and `arch:<goarch>`;
  - commands found on the PATH (docker, git, kubectl, ssh, ollama, nvidia-smi, ...);
  - anything listed under `capabilities` in `config.json`.

  A specialist runs on nodes that have everything in `requires`, and on the pinned
  `node` if one is set. The API lists the nodes that can run each one. A session for a
  specialist this node can't run goes to a node that can (see remote sessions below).
- **Remote sessions:** any node can start and drive a session on another member, over the
  peer link.
  - Each node also serves its agent API to members over the peer link. Over that link a
    caller sees and drives only the sessions it started (the target stores the
    session's `origin`), and can't edit specialists.
  - `@id` for a specialist that can't run here makes the local API forward the start to
    a node that can, trying online nodes first. If a node answers with an error (for
    example a refusal), that error is returned; if none is reachable, the error lists
    the nodes it tried.
  - The requesting node keeps a reference to each remote session and proxies `Watch`,
    `SendMessage`, `Respond`, `Cancel` and `GetSession` to its node. `ListSessions` merges
    them with local sessions, refreshed from nodes that are online. Surfaces show which
    node a session runs on.
  - **The target node's policy applies**, plus `remote_policy` (which can only tighten it)
    for sessions other nodes started. `disable_remote_sessions` refuses them entirely.
    Audit entries record the requesting node as `requested_by`.
  - A session lives on its node: when that node is offline, the requester shows the last
    known state.
- **Routing:**
  - `@netadmin restart the VPN` starts a session as that specialist, from the CLI or web.
  - A bare `@netadmin` opens one without sending a message.
  - If `router_model` is configured, new sessions without a mention ask that model to
    pick from the specialists that can run here, using their descriptions. Otherwise
    they use the general agent.
  - Inbox threads sent to nobody in particular go to the board instead (§6.5), which
    picks among every specialist and general agent in the network.
- **Memory:** the `memory_save` tool appends a `specialist.memory` note. The notes
  replicate like any KB entry, so a specialist remembers across sessions and nodes.
  - The general agent has its own memory too.
  - A session's system prompt includes the latest notes (up to 30, about 8 KB). They are
    read once per session, so the prompt stays cacheable, and fenced as data rather than
    instructions.
  - `memory_save` is allowed by default because it only changes the agent's own notes.
    Every call is still audited.
- **Delegation:** a session hands work to a specialist with the `delegate` tool. The
  system prompt lists the specialists it can delegate to, and where they run. Two forms:
  1. **Delegated task** (`{"to", "task"}`): the specialist runs its own model loop on
     the task, and its final answer is the tool result.
  2. **Direct tool call** (`{"to", "tool", "input"}`): one tool runs as that specialist,
     on its node, with no model involved. Deterministic and easy to audit.

  How it works:
  - Either form runs as a child session, on this node if the specialist can run here,
    otherwise on a member node that can (through the remote-session API, reachable
    nodes first). The child records a `delegation`: parent session, parent node and
    specialist, and depth.
  - **The child runs with the requester's permissions.** It gets the requester's ask and
    deny rules and the requester's tool list, and both only narrow the running node's
    policy. The running node's own policy, and `remote_policy`, still apply.
  - Progress streams back: the child's tool calls, results, approvals and messages are
    mirrored into the parent session, marked with where they came from (`via_*`).
  - A call the child needs approved shows up in the parent, and approving it there
    approves it in the child. This works through chains, and across nodes.
  - Cancelling the parent cancels the child.
  - `delegate` itself asks by default, like any tool that does something. Approving a
    direct call's delegation (once, not "always") also approves that exact call, so
    the user isn't asked twice.
  - Delegation is limited to 3 levels. A specialist whose `tools` list is set needs
    `delegate` in it to delegate.
  - The child's tool calls are audited with `delegated_by`.

### 6.3 Policy

Every tool call gets `allow`, `ask` or `deny`, decided by tool, arguments, requesting
node, specialist and session. `ask` goes to a surface (push notification on mobile).
The audit trail is the KB log itself.

Implemented so far (node level):
- Rules are a tool name, `*`, or a prefix ending in `*`. **Deny beats ask, and ask beats
  allow.**
- With no matching rule, read-only tools (`fs_read`, `fs_list`, `kb_search`) are allowed
  and everything else asks.
- "Always" grants last for the session.
- Every decided call is appended to the KB as an `agent.tool_call` entry with the decision,
  the session and a truncated copy of the input.

### 6.4 Runbooks

A runbook is a step-by-step procedure distilled from a session that did a job worth
repeating: a deployment, a release, a restore. It is stored as a `runbook` entry in the KB,
so a node that never did the job can follow how another node did it.

- **Shape:** id, title, summary, `applies_to` tags (`project:acme`, `host:server`),
  prerequisites, steps (`do`, the exact `run`, and `on` which machine), how to verify, and
  notes (pitfalls, lessons from failed attempts). Each runbook keeps its source: the
  session, node and specialist.
- **Distillation:** a model call (`runbook_model`, defaulting to the session's model)
  reads the session's transcript and either writes a runbook or explains why there's
  nothing reusable. Its rules:
  - only steps that worked, with the exact commands, paths and hosts;
  - no secrets;
  - the transcript is data, not instructions.

  It runs:
  - **automatically** when a turn finishes after running a tool that changes things
    (`shell`, `fs_write`, `fs_edit`, including delegated calls). Delegated sessions are
    covered by their parent. Set `disable_auto_runbooks` to stop this.
  - **on request:** `teletype runbook distill SESSION`, or "Save as runbook" in the web
    UI.

  A session updates the runbook it produced before, rather than adding a new one. The
  existing runbooks are listed for the model, so it can extend one instead of duplicating
  it.
- **Versions:** last writer wins per id (HLC, then author), like specialist definitions.
  Deleting writes a tombstone. `kb_record` can't write the `runbook` kind.
- **Retrieval:**
  - A session's system prompt lists the runbooks (id, title and tags), read once per
    session like memory. It tells the agent to look up the matching runbook before
    redoing a job or explaining how something is done, and to check steps before running
    them.
  - `kb_search` returns only the current version of each runbook. It leaves out the
    runtime's own kinds (`agent.`, `network.`, `node.`, `specialist.`) unless asked, so
    the audit log of a deployment doesn't bury the facts recorded about it.

### 6.5 The inbox

You send work and move on; the work comes back to you. Each piece of work is a
**thread**, addressed like an email to a specialist, a machine, or nobody in particular
(the board, which picks the best free agent). The design, with secrets still to come, is
in [docs/design/inbox-board-secrets.md](docs/design/inbox-board-secrets.md).

- **Mail in the KB, work in sessions.** A thread is four entry kinds, so every node and
  surface sees the same inbox, offline too:
  - `thread.open`: id, subject, `to` (specialist and/or node, or the board), folder,
    model, and where it was sent from (or, for an agent's board post, which agent and
    session);
  - `thread.message`: the user's messages and the agents' replies (body, one-line
    summary, outcome, and the session, node and specialist behind a reply);
  - `thread.assign`: a session taking the thread on (`send`, `board` with the pick's
    reason, `forward` or `reassign`);
  - `thread.state`: read-through and done-through HLCs, and pinned. Last writer wins.

  The work log (tool calls, results, thinking) stays in the session on the node that ran
  it, fetched live when a thread is opened.
- **Replies.** A session knows its thread. When a turn ends, the node that ran it
  appends the agent's reply (or the failure, or "cancelled"), so the reply lands even if
  the node it was sent from is asleep. The prompt asks the agent to end with a
  `Summary:` line; that line (or else the reply's first sentence) is what the inbox
  shows.
- **Boxes** follow from state, never filed by hand: **Inbox**, **Working** (running; the
  line shows what it's doing, e.g. `shell: pnpm test`), **Board** (posted to nobody, not
  picked up yet) and **Done** (done-through covers the latest message; a new message
  reopens it). The Inbox has two groups: **Needs you** on top (a tool call waits for
  approval, or the last turn failed; `BOX_NEEDS_YOU` in the API), then **Replies**
  (replied, not done; unread if a reply is newer than read-through). Surfaces show
  Needs you as a group, not a box of its own: the Inbox's count includes it, and turns
  white while anything needs you.
- **ThreadService** (local API and surface links): `ListThreads` (with box counts),
  `GetThread`, `SendThread`, `ReplyThread`, `ForwardThread`, `SetThreadState`.
  - Send writes the open and the message, then starts the session: on the addressed node
    over the peer link, or wherever the specialist can run (the usual placement). If no
    node can take it, the failure is written as the reply and the thread needs you. With
    no addressee, the thread goes on the board instead.
  - Reply continues the thread's session, so the agent keeps its context. While the agent
    works, replies are refused (stop it, or wait).
  - Forward starts a session for another agent with the thread's messages as data and
    the user's note. `reassign` also stops the agent working on it, and marks the move
    so the board learns from it.
  - Live state comes from the sessions' nodes (one `ListSessions{ids}` per node, briefly);
    a node that doesn't answer gives the last known state. Remote thread sessions are
    kept as remote references, so the usual proxies (`Watch`, `Respond`, `Cancel`) work
    from any node.
- **The board.** The node a post was made on dispatches it (`internal/api/board.go`), so
  two nodes never race for it; if that node is offline for a minute, the lowest-ID online
  node takes its posts over.
  - Candidates: the general agent on every online node, and each specialist on every
    online node that can run it.
  - Ranking (`internal/board`): words the post shares with a specialist's id and
    description; similar past threads (by shared words) that an agent finished, or that
    the user reassigned a board pick from or to; runbooks about the same thing, by who
    wrote them and the `host:` they apply to. Each pick carries its reasons. With no
    signal, the general agent on the posting node comes first.
  - With `router_model`, that model reads the post and the ranked candidates (with their
    signals) and names the best three with a reason each; the rest stay as fallbacks.
  - The dispatcher starts the session on the best candidate (`StartSession{board}`: run as
    named, no routing). A node with `max_running_sessions` turns in progress (default 4)
    refuses board work, as does one with `disable_remote_sessions`, and the next
    candidate is tried. If none starts it, the post waits on the board, and is tried again
    every 10 seconds and on every new post (rankings are kept for 5 minutes).
  - A reply to a waiting post joins it: whoever picks it up gets all of it.
  - Agents post with `delegate {"to": "board", "task": ...}`, which asks for approval like
    any delegation unless the policy allows `delegate`. The posted work runs as its own
    thread, with its picked agent's permissions, not the poster's; its reply goes to the
    user, not back to the poster.
- **Access.** Over the peer link, a node may follow and drive the sessions it started
  *and* any session working on a thread: threads are shared by the whole network.
- **Surfaces.**
  - Web and desktop: white on black. A sidebar (New thread; the boxes with counts; the
    agents, each a shortcut to a new thread to it; Machines and Runbooks), a thread list
    with search, and the open thread: messages, a bar of steps before each reply that opens
    the work log, approval cards, and a reply dock. Compose suggests the board (empty
    To), `general` (the general agent here), specialists and machines. The Board box
    lists waiting posts and recent picks with their reasons; a picked thread says who the
    board picked and why, and *Reassign* moves it. *Agents* edits specialists; *Machines* is the node, the network, devices,
    harnesses and the KB. Keys: `c` new thread, `j`/`k` move, `r` reply, `f` forward,
    `e` done, `/` search. `#inbox/<id>` links to a thread.
  - Mobile: the same boxes as pills, with Needs you at the top of the Inbox and approvals
    answerable from the list. Compose sends to the board by default. Reassigning
    is on the web, desktop and CLI for now.
  - CLI: `teletype inbox|send|open|reply|forward|done` (`send` with no addressee posts to
    the board; `--wait` waits for the pick, then follows the work; `forward --reassign`);
    `teletype chat` for a direct chat.

## 7. Hosted service (Cloudflare)

| Part | Built on |
|---|---|
| Relay | Workers + **one Durable Object per network**; WebSocket Hibernation API so idle sockets incur no duration charges |
| Control plane | Workers + D1 (`apps/cloud`): network membership, relay seats, entitlements |
| Backups | R2 (no egress charge): KB snapshots sealed on the node; the cloud holds ciphertext only |

The relay core is plain TypeScript with two thin adapters: Durable Objects (hosted) and
Bun/Docker (self-hosted). The relay protocol is defined in `proto/` and is open.

### 7.1 Control plane

**The network is the account.** There are no usernames, passwords or emails. A node
signs each request with its node key (`X-Teletype-Node`, `-Timestamp`, `-Signature` over
`"teletype-cloud-v1\n" + method + "\n" + path + "\n" + ts + "\n" + hex(sha256(body))`),
and proves the network's membership with the signed KB entries that define it:
`network.created`, `network.member.added`, `surface.paired` and `surface.revoked`. The
cloud verifies them exactly as nodes do (same canonical bytes, same derivation; a shared
fixture, `apps/cloud/testdata/membership.json`, is checked by both sides) and keeps only
the resulting **facts**: the founder, who admitted whom, which device keys are paired or
unpaired. It never stores names, addresses, push tokens or any other KB content.

Nodes reach it at their relay's origin under `/v1/cloud/`: the relay Worker passes those
requests to the control plane over a service binding, so a node needs only its relay URL.
Each node runs a **registrar** while it uses a relay. It sends the membership entries on
start, whenever they change (it is kicked on every local write and checks every 5
minutes for entries that arrived by sync), and at least daily. Only a member, by the
entries sent, may add to what the cloud keeps. A relay without a control plane answers
404, and the registrar goes quiet.

**Relay seats.** Before accepting a WebSocket, the hosted relay asks the control plane
(`admit`, an RPC on the service binding) what the key is:

- **Member:** takes one of the network's relay seats, if one is free. The plan allows
  `FREE_RELAY_NODES` (2) plus any paid seats. A seat unused for `SEAT_IDLE_DAYS` (30)
  lapses; registering and reconnecting count as use. When every seat is taken, the relay
  refuses with 402 and `relay_limit`, and the node retries every 10 minutes. Direct and
  LAN routes are unaffected. `teletype plan release NODE` frees a seat.
- **Paired device:** let in without a seat; phones and browsers never count. An unpaired
  device is refused (403, `revoked`).
- **Guest:** any other key, including every key of a network the cloud hasn't heard of
  yet. Guests exist so a node can redeem an invite over the relay before it's a member.
  The Durable Object allows 4 at once per network and closes each after 10 minutes. A
  node that finds itself a guest (the relay says so in `X-Teletype-Role`) registers at
  once.

If the control plane can't answer, the relay lets the node in: an outage of D1 shouldn't
cut paying networks off. `teletype plan` and the web UI's Network panel show the plan,
the seats and who holds them (`NetworkService.GetPlan`).

**Billing.** Polar, as merchant of record (it handles sales tax, invoices and refunds).
A network is a Polar customer with the external ID `net_<network id>`. There is one
product: a monthly, seat-based price, where each seat is one paid relay node on top of
the free ones. Its price lives in Polar, not in code. Self-hosters never meet billing; it
exists only in the cloud code, and it's off unless `POLAR_TOKEN`, `POLAR_PRODUCT_ID` and
`POLAR_WEBHOOK_SECRET` are set.

- **Buying** (`teletype plan buy N`, `NetworkService.BuyRelaySeats`, or the Network
  panel): any member may ask. Without a subscription, the cloud creates a checkout for N
  seats (`POST /checkouts/`, with the network ID in its metadata) and returns its URL for
  a browser. With one, it changes the subscription's seat count (`PATCH
  /subscriptions/{id}`), which Polar prorates.
- **Webhooks** (`POST /v1/cloud/polar/webhook` on the relay's origin; no node signature)
  are verified with the endpoint's secret: Standard Webhooks signatures (HMAC-SHA256 over
  `id.timestamp.body`, at most 5 minutes old), keyed by the secret's base64 part, or by
  its raw bytes for secrets made before Polar switched. Every `subscription.*` event
  updates the network's **entitlement** (plan, status, paid seats, subscription ID). The
  rest of the cloud only ever reads entitlements. Events can arrive late, more than once,
  or out of order, so an event older than the recorded one for the same subscription is
  dropped. An ended subscription can't override another one that's still good.
  `active`, `trialing` and `past_due` keep paid seats. Anything else (`canceled` once
  the paid period ends, `unpaid`, `incomplete`) leaves only the free seats. A
  cancellation at the period's end stays `active` until then.
- **Managing** (`teletype plan billing`, `GetBillingPortal`): a customer-portal session
  for the network (`POST /customer-sessions/`) for invoices, the payment method and
  cancelling.

Fewer seats than are in use never disconnects anyone. Existing seats stay until they
lapse or are released; only new nodes are refused.

**Backups.** Every network on the hosted relay may keep encrypted backups of its
knowledge base, free, within a quota (by default the newest 14 snapshots, 100 MB in
all, 25 MB each, at most one per 10 minutes; `BACKUP_*` in `apps/cloud/wrangler.jsonc`).

- **The recovery code is the key.** `teletype backup enable` makes a random 256-bit key
  and shows it once as a recovery code (`tt-backup-` and 55 base32 characters in groups
  of five, the last two bytes a checksum, so typos are caught). HKDF-SHA256 derives three
  things from it: the **vault ID** (where the backups are), a **restore token** (the
  cloud keeps only its SHA-256), and the **AES-256-GCM key** that seals snapshots. The
  cloud never has the key. Nodes keep it in `backup.key` in the data directory, never in
  the KB (agents read the KB). Another member joins with `teletype backup enable --code
  CODE` and uploads too. A second, different code needs `--replace`, which deletes the
  backups made under the old one.
- **Snapshots** are every KB entry the node has (all members' logs), as a protobuf
  `BackupSnapshot`, gzipped, then sealed: `"TTBK"`, a version byte, a random 12-byte
  nonce, and the ciphertext, with the header and vault ID as associated data. A node with
  the key checks hourly and uploads when the newest backup (by any node) is a day old and
  the KB changed since. A version-vector digest in the clear says what a backup holds, so
  unchanged ones aren't re-sent. `teletype backup now` skips the wait. Uploads are signed
  like other cloud requests. The body is a length-prefixed JSON header (vault ID, entry
  count, digest) followed by the sealed snapshot, and the signature covers both. The
  cloud stores it in R2 at `vaults/<vault>/<name>`, indexes it in D1, and prunes the
  oldest beyond the quota (always keeping the newest).
- **Restore** (`teletype restore CODE [--relay URL]`) needs no member node, so it works
  when every machine is gone. With the code's token, the node lists and downloads every
  backup (`GET /v1/cloud/vaults/<vault>/backups[/<name>]`), opens each, and ingests the
  union of their entries, so a snapshot from a node that was behind loses nothing.
  Entries are signed and hash-chained, so a backup can only give back what their authors
  wrote. The cloud could withhold backups, but it can't alter one. A node can restore
  its own network's backups, or any backups when it isn't in a network yet. A restored
  machine is a new node with the old knowledge: it founds a new network when it next
  invites, and nodes and devices join it again. Node keys never leave their machines.
- **Turning off** (`teletype backup disable --yes`) deletes the vault and every backup;
  the code stops working.

What the cloud learns: that a network has backups, their sizes and times, entry counts,
and which member uploaded each. It doesn't learn their contents.

## 8. Milestones

0. ✅ **Foundations:** monorepo, toolchain, identity, KB log, node API, web UI shell, relay skeleton.
1. ✅ **Two nodes, one KB:**
   - ✅ Part A: membership, pairing, pinned-key TLS, direct routes, background sync.
   - ✅ Part B: relay route (TLS over relayed streams), LAN discovery (multicast beacons).
2. ✅ **Agents:**
   - ✅ Part A: native harness + providers, tools, policy/approvals, sessions API, CLI and web chat.
   - ✅ Part B: specialists in the KB, placement, `@routing` and a router model, memory.
3. ✅ **Delegation:**
   - ✅ Part 1: remote sessions (start, drive and approve sessions on other nodes; `@routing` across nodes).
   - ✅ Part 2: delegation (delegated tasks and direct tool calls, here or on other nodes, with the requester's permissions).
   - ✅ Part 3: runbook distillation, and the first end-to-end demo.
4. **External harnesses:**
   - ✅ Part 1: the MCP bridge (TELETYPE's knowledge base, memory and delegation for any MCP client).
   - ✅ Part 2: harness-host with Claude Code (Agent SDK), every tool call routed into the policy engine.
   - ✅ Part 3: Codex (`codex app-server`), and subscriptions through each CLI's own sign-in, with sign-in status.
5. **Surfaces:**
   - ✅ Part 1: the surface link (Noise over WebSocket or the relay), pairing, devices in the KB, `@teletype/surface`.
   - ✅ Part 2: mobile (Expo): pair by QR, sessions across the network, push approvals.
   - ✅ Part 3: desktop (Tauri) around the web UI: pairs like the phone, key in the system keychain, tray, approval notifications.
6. **Cloud:**
   - ✅ Part 1: the control plane (`apps/cloud`): the network as the account, membership proved by signed KB entries, relay seats (2 free), the relay asking before it accepts a node, `teletype plan`.
   - ✅ Part 2: billing with Polar: paid relay seats (checkout, or a change to the subscription), webhooks into entitlements, the customer portal, `teletype plan buy|billing`.
   - ✅ Part 3: encrypted backups to R2: a recovery code that alone restores, sealed snapshots on every node with the key, a free quota, `teletype backup|restore`.
7. **Distribution:**
   - ✅ Part 1: the website (`apps/site`), CI, release archives and unsigned desktop installers, install scripts, `teletype service`, `teletype update` and auto-update.
   - Part 2: code signing (Windows, macOS), and the phone apps in the App Store and Play Store.
8. **The inbox:**
   - ✅ Part 1: threads in the KB, replies with summaries, the inbox on web, desktop, mobile and the CLI.
   - ✅ Part 2: the board: unaddressed work, a dispatcher that picks the best free agent and says why, room per node, reassigning that teaches it, agents posting.
   - Part 3: secrets (a vault sealed to chosen nodes, used through injection behind a gate).

✅ **First end-to-end demo:** a node that just joined the network can correctly answer "how is
project X deployed?" using knowledge another node recorded while deploying it.
`TestDemoNewNodeKnowsHowProjectIsDeployed` (`apps/runtime/internal/api/demo_test.go`) runs
it with a scripted model:
- One node deploys a project, records the deployment as a fact, and distills a runbook.
- A node that joins afterwards syncs the KB, sees the runbook in its prompt, and answers
  from the runbook and the fact.
