<img src="assets/icon.svg" width="64" height="64" alt="">

# TELETYPE

An AI agent that runs on all your machines at once. Every machine runs the same headless
runtime; they link over an end-to-end encrypted overlay and share one knowledge base. Any
app (web, desktop, mobile, CLI) can drive any of them.

See [ARCHITECTURE.md](ARCHITECTURE.md) for the design.

> **Status:** early development. Nodes share a knowledge base, run agent sessions (native,
> Claude Code, Codex) and delegate across the network; phones and the desktop app pair and
> approve tool calls. A hosted relay with paid seats and encrypted backups is in development
> and not yet available; run your own relay in the meantime.

## Install

macOS and Linux:

```sh
curl -fsSL https://github.com/ascii-computer/teletype/releases/latest/download/install.sh | sh
```

Windows (PowerShell):

```powershell
irm https://github.com/ascii-computer/teletype/releases/latest/download/install.ps1 | iex
```

The scripts check each download against the release's `checksums.txt`. They install
`teletype` and `teletype-harness-host.mjs` into `~/.local/bin`, or
`%LOCALAPPDATA%\Programs\teletype` on Windows, which they add to your PATH. Then:

```sh
teletype service install   # run the node in the background, started at login
teletype harnesses         # Claude Code / Codex installed and signed in?
teletype invite            # on this machine; `teletype join CODE` on the next one
```

A node runs in the background as the current user, with no admin rights needed:
- Linux: a systemd user unit.
- macOS: a launchd agent.
- Windows: the windowless `teletypew.exe`, started at login from the `Run` registry key.

`teletype service status|logs|restart|uninstall` manage it.

Updates: a node installed as a service checks GitHub once a day and installs new releases
by itself. Turn that off with `"disable_auto_update": true` in `config.json`.
Elsewhere, `teletype update` installs the latest release, and `teletype status` says when
one is out.

Claude Code and Codex sessions need Node.js 22 or newer for the harness-host. The
desktop app's installers are on the [releases page](https://github.com/ascii-computer/teletype/releases).
Nothing is code-signed yet:
- Windows SmartScreen will ask before running the installer.
- On macOS, clear the quarantine flag with `xattr -dr com.apple.quarantine /Applications/TELETYPE.app`.

Releases are built by `.github/workflows/release.yml` when a `v*` tag is pushed. Locally,
`mise run release -- --version v0.1.0` builds the same archives into `dist/release`.

## Repository

| Path | What |
|---|---|
| `apps/runtime` | Go: the `teletype` binary (daemon + CLI) |
| `apps/web` | React web UI, embedded into the runtime |
| `apps/relay` | Cloudflare Worker + Durable Object WebSocket relay |
| `apps/cloud` | The hosted control plane (Worker + D1 + R2): network membership, relay seats, billing, encrypted backups |
| `apps/mobile` | The phone app (Expo): pair by QR, follow sessions, approve tool calls, push notifications |
| `apps/desktop` | The desktop app (Tauri) around the web UI: pairs with the network, key in the system keychain, tray, approval notifications |
| `apps/harness-host` | Runs sessions on Claude Code (Agent SDK) and Codex (`codex app-server`) for the runtime |
| `apps/site` | The website (static, on Cloudflare): `mise run dev:site`, `mise run deploy:site` |
| `scripts` | `release.mjs` (release archives), `install.sh` and `install.ps1` |
| `proto/` | Protobuf API definitions (source of truth) |
| `packages/proto` | Generated TypeScript (`@teletype/proto`) |
| `packages/surface` | Client side of the surface link (`@teletype/surface`), for the mobile, desktop and web apps |

## Development

Install [mise](https://mise.jdx.dev), then:

```sh
mise install        # Go, Node, pnpm, buf at pinned versions
mise run setup      # JS dependencies
mise run check      # vet + typecheck everything
mise run test       # all tests
mise run build      # bin/teletype with the web UI embedded, plus the relay bundle
```

Run a dev node and the web UI:

```sh
mise run dev:runtime   # node API on http://127.0.0.1:7340, data in .teletype-dev/
mise run dev:web       # web UI on http://localhost:5173
```

Try the CLI against the running node:

```sh
teletype status
teletype kb add service.deployed '{"service":"api","host":"server","via":"docker compose"}'
teletype kb ls
```

Send work to an agent and move on; its reply lands in your inbox (the web UI, the desktop
and phone apps, or the CLI):

```sh
teletype send "@ops why is staging slow?"     # or --to server for the general agent there
teletype send "rotate the certs on the proxy"  # nobody in particular: the board picks who
teletype send --wait --to laptop "what's using port 8080?"  # follow the work and print the reply
teletype inbox                                # your threads: what needs you, working, on the board, replies
teletype open 3f9a                            # read a thread (any unique prefix of its ID)
teletype reply --wait 3f9a "prune the old images"
teletype done 3f9a
```

Or chat with the agent on a node directly, in the terminal:

```sh
ant auth login                        # or set ANTHROPIC_API_KEY
teletype chat                         # REPL; Ctrl-C stops a turn
teletype chat --model ollama:qwen3    # any provider:model
teletype chat --session ID            # resume a chat (it prints its ID when it starts)
```

The agent can read, list, write and edit files, run shell commands, and search or record
entries in the knowledge base. Reads run without asking; everything else asks first,
unless you allow it (approvals are recorded in the KB). Agent settings go in
`config.json` in the data directory:

```json
{
  "default_model": "anthropic:claude-opus-5-5",
  "effort": "high",
  "workdir": "/home/me/src",
  "policy": { "allow": ["fs_*"], "ask": ["shell"], "deny": [] },
  "providers": {
    "vllm": { "type": "openai", "base_url": "http://gpu-box:8000/v1", "api_key_env": "VLLM_KEY" }
  }
}
```

Built-in providers are `anthropic`, `openai` (`OPENAI_API_KEY`), `openrouter`
(`OPENROUTER_API_KEY`), `ollama` and `lmstudio`.

**Specialists** are permanent agents with their own instructions, model, tools,
permissions and memory. They live in the shared knowledge base, so every node knows them.
Create them in the web UI or from JSON:

```sh
echo '{"id":"netadmin","name":"Net Admin","description":"Home server, VPN and network",
       "instructions":"Prefer docker compose.","requires":["docker"]}' | teletype specialist put -
teletype specialist ls                  # and where each one can run
teletype send --wait "@netadmin is the VPN up?"
teletype chat @netadmin                 # or switch mid-chat with "@netadmin ..."
teletype specialist memory netadmin     # what it has remembered
```

A specialist runs on nodes that have the capabilities it `requires`. Nodes detect their
OS, architecture and tools on the PATH, and you can add more with `"capabilities": [...]`
in `config.json`. Set `"router_model"` (a small, fast model) to have new chats without an
`@mention` routed to the best specialist automatically.

Work sent to nobody in particular goes on the **board**. The node you sent it from picks
the best agent for it (a specialist, or the general agent on some machine) and says why:
how well the work fits each specialist's job, who handled similar threads before, and which
runbooks match. With a `router_model`, that model makes the final pick from the same
signals. The pick starts right away. If it's wrong, reassign the thread
(`teletype forward --reassign`, or *Reassign* in the thread), and the board learns from it.
A machine stops taking board work while `"max_running_sessions"` of its sessions are
working (default 4); the post waits until an agent is free. Agents can post to the board
too, with `delegate {"to": "board"}`.

In a network of nodes, `@netadmin ...` on a laptop that can't run netadmin starts the
session on a node that can. You follow and approve it from the laptop as usual, and the
inbox shows where each one runs. The node running a session applies its own
policy. Add `"remote_policy": {"deny": ["shell"]}` to tighten it for sessions other
nodes start, or `"disable_remote_sessions": true` to refuse them.

Agents can hand work to each other with the `delegate` tool: either a task for another
specialist, or one direct tool call run as it, wherever it can run. Delegated work runs with
the requester's permissions, streams back into the requesting session, and asks for
approval there. `delegate` asks before each use; add `"delegate"` to `policy.allow` to let
agents delegate freely (the delegated tool calls are still checked).

When a session does something worth repeating (it ran a command or changed files), the node
distills a **runbook** from it: the steps that worked, with the exact commands, saved to the
shared knowledge base. Agents on every node see the list of runbooks and look one up before
doing the same job, or when asked how something is done.

```sh
teletype runbook ls                     # runbooks from every node
teletype runbook show deploy-acme
teletype runbook distill SESSION        # distill one now (or update it)
```

Set `"runbook_model"` to distill with a cheaper model, or `"disable_auto_runbooks": true`
to only distill on request.

Other agents can use the network too. Each node serves an **MCP bridge** that gives any MCP
client the shared knowledge base, memory and delegation to your specialists:

```sh
claude mcp add --transport http teletype http://127.0.0.1:7340/mcp   # Claude Code
claude mcp add teletype -- teletype mcp @netadmin                     # stdio, as a specialist
```

A client's calls run in a session of their own (model `mcp:<client>`). The node's policy
applies to them, and calls that need approval wait for it under *Needs you*, at the top of the inbox
(web, desktop and phone).

Sessions and specialists can also run on **Claude Code** or **Codex**: use `claude-code`
or `codex` (or `claude-code:<model>`, `codex:<model>`) as the model. TELETYPE wraps the
CLI you installed, with your own settings and your own sign-in, so your **Claude
subscription or ChatGPT subscription** works. It connects the CLI to the bridge for the
knowledge base, memory and delegation. Tool calls go through the node's policy: Claude
Code's Bash and Codex's commands count as `shell`, Read as `fs_read`, Write as
`fs_write`, Edit and Codex's patches as `fs_edit`, and calls that need approval wait for
it in TELETYPE.

```sh
claude          # then /login, once per node (a Claude subscription works)
codex login     # once per node (a ChatGPT subscription works)
teletype harnesses
teletype chat --model codex
echo '{"id":"coder","description":"Writes and ships code","model":"claude-code:opus"}' | teletype specialist put -
```

`teletype harnesses` (and the web UI's *Machines* page) shows whether each CLI is installed and
what it's signed in with. Nothing is sent to a model to check. By default the CLIs use
their own sign-in, and TELETYPE hides `ANTHROPIC_API_KEY` and `OPENAI_API_KEY` from them,
because a key in the environment would win over the subscription. Set
`"harness_auth": "api_key"` to pass the keys through instead. TELETYPE never sees or
stores the CLIs' credentials.

Codex runs in a read-only sandbox and asks about anything it doesn't know to be safe.
TELETYPE answers those asks. Codex runs known-safe, read-only commands (such as `ls` or
`cat`) without asking; TELETYPE shows and audits those calls as they happen.

A node can run a harness when it has the CLI on the PATH (`claude`, `codex`; or set
`"harness_clis"`) and harness-host. Put `teletype-harness-host` next to `teletype` or on
the PATH, or set `"harness_host"`; `mise run dev:runtime` uses this checkout's copy.
Specialists on a harness are placed on such nodes.

Link two nodes so they share one knowledge base:

```sh
# on the first machine
teletype invite              # prints: teletype join tt-invite-…
# on the second machine
teletype join tt-invite-…
teletype peers               # members and their status
```

Each node listens for other nodes on port 7341 (`--peer-listen`). Connections are mutually
authenticated TLS pinned to node keys, and only members of the network are served. Nodes
on the same LAN find each other automatically (multicast on UDP 7342).

Nodes that can't reach each other directly (different networks, NAT) connect through a
relay. Start the inviting node with one and joiners pick it up from the invite:

```sh
mise run dev:relay                                     # local relay on http://127.0.0.1:8787
teletype daemon --relay http://127.0.0.1:8787          # or "relay_url" in config.json
teletype plan                                          # relay seats in use, and who holds them
teletype plan release NODE                             # free a seat (name or node ID)
teletype plan buy 3                                    # 3 paid seats: a checkout link, or a change to the subscription
teletype plan billing                                  # invoices, payment method, cancelling
```

`dev:relay` runs the relay with its control plane (`apps/cloud`, on a local D1 and R2), as
hosted: two nodes per network may use it for free, paired phones and browsers don't
count, and a third node is refused until a seat is freed or paid for. To run a relay of
your own with no limits, remove the `CLOUD` service binding from
`apps/relay/wrangler.jsonc` (or use `pnpm run dev:alone` there).

Paid seats are sold through [Polar](https://polar.sh) and are off until it's configured.
To set it up (use Polar's sandbox first):

1. In Polar, create a product with a monthly, **seat-based** price (one seat = one relay
   node beyond the free two) and an organization access token with the
   `checkouts:write`, `customer_sessions:write` and `subscriptions:write` scopes.
2. Add a webhook endpoint at `https://<relay>/v1/cloud/polar/webhook` for the
   `subscription.*` events.
3. In `apps/cloud`: `wrangler secret put POLAR_TOKEN` and `wrangler secret put
   POLAR_WEBHOOK_SECRET`, and set `POLAR_PRODUCT_ID` in `wrangler.jsonc` (with
   `POLAR_API=https://sandbox-api.polar.sh/v1` for the sandbox; `POLAR_SUCCESS_URL` is
   optional). Locally, put them in `apps/cloud/.dev.vars`.

The hosted relay also keeps **encrypted backups** of the knowledge base, free within a
quota. They're sealed on the node with a key that only you hold, as a recovery code:

```sh
teletype backup enable                 # prints the recovery code once: save it somewhere safe
teletype backup                        # status and recent backups (daily, when the KB changed)
teletype backup now
teletype backup enable --code CODE     # on another node: it uploads too
teletype restore CODE                  # on any machine, even if every node is gone
teletype backup disable --yes          # deletes the network's backups
```

A restore needs only the code, and the relay (`--relay URL` on a node that has none
set). It brings back the knowledge, specialists, memory and runbooks onto that machine as
a new node. Invite your other machines and pair your phones again from there. Lose the
code and the backups can't be opened; nobody can recover it. The web UI's Network panel
shows backups too.

TLS runs end to end inside relayed streams, so the relay only sees ciphertext. To check
the Go client against a running relay: `TELETYPE_RELAY_URL=http://127.0.0.1:8787 go test
-run Interop ./apps/runtime/internal/relay/`. Set `TELETYPE_LOG=debug` for verbose daemon logs.

Pair a phone or other device with a node (it can then use the whole network):

```sh
teletype pair                # prints a QR code and a tt-pair-… code, single use
teletype devices             # paired devices
teletype devices rm ID       # unpair one, everywhere
```

The web UI's *Machines* page does the same under *Devices*. Devices reach the node on its peer
port, or through its relay, over an end-to-end encrypted link (Noise); see
[ARCHITECTURE.md](ARCHITECTURE.md#51-surfaces).

The phone app is `apps/mobile` (Expo). Push notifications need a development build
rather than Expo Go:

```sh
cd apps/mobile
pnpm dlx eas-cli init                    # once: creates the EAS project, prints its ID
EAS_PROJECT_ID=… pnpm run android        # or ios: builds and installs a development build
pnpm start                               # the dev server the build loads the app from
```

Nodes notify paired phones when a tool call waits for approval (through Expo's push
service; set `"disable_push": true` in config.json to stop). The notification names the
tool, never its input. `pnpm run bundle` checks the app bundles for both platforms
without a device.

The desktop app is `apps/desktop` (Tauri 2) around the web UI. It needs
[Rust](https://rustup.rs) and Tauri's
[system prerequisites](https://v2.tauri.app/start/prerequisites/) (WebView2 on Windows,
WebKitGTK on Linux):

```sh
mise run dev:desktop                     # the app against Vite's dev server
cd apps/desktop && pnpm run build        # installers for this platform
cd apps/desktop/src-tauri && cargo test  # the Rust side's tests
```

It pairs like the phone: with the node on the same computer in one click (it asks the
local API for a code, and can start `teletype daemon` if none runs), or with a pasted code.
The device key stays in the system keychain. Closing the window keeps it in the tray,
where it notifies when a tool call waits for approval.

After changing anything in `proto/`, run `mise run gen`. Generated code is committed.

> **Windows note:** Smart App Control blocks unsigned, locally built executables, which
> includes everything `go run`/`go test` produce. Install Go inside WSL2 and use
> `mise run test:wsl`, or turn Smart App Control off. With it off, `go test` works natively,
> except `TestDiscoveryOverMulticast`, which needs the firewall to let multicast through.

## Contributing

Work lands on `next` (the default branch) and is promoted to `main` for releases. See
[CONTRIBUTING.md](CONTRIBUTING.md) for the branch flow and [SECURITY.md](SECURITY.md) to
report a vulnerability.

## License

[MIT](LICENSE)
