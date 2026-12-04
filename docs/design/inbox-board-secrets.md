# Design: the inbox, the board and secrets

Status: **phases 1 and 2 (threads and the inbox, the board) are built**; see
ARCHITECTURE.md §6.5. Secrets are agreed, not built yet. Once a part is built, it moves into
ARCHITECTURE.md.

## Why

The point of TELETYPE is easier context switching while working with agents. Today the
web UI is organized around *sessions*: you open one, chat, watch it, and the session is
the thing you manage. That makes you the scheduler. You remember which session on which
machine was doing what, and you go back to check.

This design flips it around. You **send work and move on**, and the work **comes back to
you**:

1. **Inbox.** Every piece of work is a thread you address, like an email, to a specialist,
   a machine, or nobody in particular. Sent work sits in **Working** (the outbox) while an agent
   works on it. When the agent replies, the thread lands back in your **inbox**: unread,
   with a one-line summary of the outcome. Open it and it's a live thread, as in T3 Code:
   the whole work log, approvals inline, and you can steer it mid-turn.
2. **Board.** A message with no addressee is posted to the board. A dispatcher picks the
   best free agent for it, and says why. It's the "god thread" made better: one place to
   throw work, without one agent's context getting bloated.
3. **Secrets.** A vault that you and agents can put secrets into. Agents *use* secrets
   without seeing them: values are injected when a command runs, and redacted from what
   comes back. Every use passes a permission gate.

## 1. Threads, inbox and outbox

### What you see

| Box | What's in it |
|---|---|
| **Inbox** | Threads with an agent reply you haven't read, sorted newest first. |
| **Needs you** | Threads blocked on you: an approval, a question the agent asked, a secret request. Always on top, and on your phone. |
| **Working** | Threads an agent is working on (the outbox), each with a live line: `running pnpm test · 2m`. |
| **Board** | Unaddressed posts not yet picked up, and recent picks with the reason. |
| **Done** | Threads you marked done (`e`, as in mail). Replying reopens one. |

A thread's place is computed from its state, never filed by hand: working → Working;
waiting on you → Needs you; replied and unread → Inbox; marked done → Done. Read, done and
snoozed sync across every device, so reading a reply on the phone clears it on the
desktop.

### Actions on a thread

- **Compose:** `To:` autocompletes `@specialists` (showing where each can run),
  machines (`server`: the general agent there), or nothing (the board). Optionally pick a
  project or folder, and a model. Send, and it moves to Working.
- **Reply:** continues the same agent session, so the agent keeps its context. Reply
  while it's working to steer it (as today's mid-turn messages do).
- **Forward:** hand the thread to someone else (`@reviewer`). The new agent gets the
  thread's messages and a summary of the work log, not the raw transcript. The old
  session stays linked in the thread.
- **Done / snooze / pin**, and **cancel** while it's working.
- Keyboard: `c` compose, `j`/`k` move, `enter` open, `r` reply, `f` forward, `e` done.

### Reading a thread

The thread shows **messages**: yours, and each agent reply. Between them, a collapsed
**work log** (`14 steps · 3m 12s · on server`) expands into what the Chat tab shows today:
tool calls, results and thinking. Approval cards appear inline, *and* the thread jumps to
Needs you.

Each agent reply carries a **summary**: one line written by the agent at the end of its
turn ("Deployed api v2.3 to staging; 2 migrations ran"). That line is what the inbox
list shows, so scanning the inbox tells you where everything stands. That's the context
switch, made cheap.

### Data model

The mail layer is small and lives in the **knowledge base**. It replicates to every node,
shows offline, and survives any one machine going away. The work log stays in the
**session** on the node that ran it, as now, and is fetched live when you open a thread.

New KB entry kinds:

| Kind | Written by | Content |
|---|---|---|
| `thread.open` | the node your device is connected to | id, subject, `to` (specialist / node / board), body, project or folder, who sent it (a device, or an agent's session) |
| `thread.message` | your node (your replies), or the node that ran the turn (agent replies) | thread, role, body, summary, session, node, specialist |
| `thread.assign` | the dispatcher, you, or a forwarding node | thread → session on node as specialist, plus `reason` |
| `thread.state` | your node | read-up-to, done, snoozed-until, pinned. Last writer wins (HLC), like specialist definitions |

The node running a session appends the agent's `thread.message` when a turn ends, so a
reply lands even if the node you sent from is asleep. Live status ("running `pnpm test`")
isn't stored. Surfaces get it from the session's `Watch`, as today.

Sessions from before the inbox aren't carried over as threads: nothing has shipped yet, so
there's nothing to stay compatible with.

## 2. The board

### Posting

A message with no addressee becomes a `thread.open` with `to: board`. Agents can post too:
`delegate` gets a `to: "board"` form for "someone should do this, I don't know who".

### Who picks it up: the dispatcher

Specialists aren't processes sitting idle; they're definitions that run wherever they fit.
So "a free agent picks it up" means: **find the best specialist on a machine with room
for it.**

1. **Candidates:** every (specialist, node) pair where the specialist can run on that node
   (`requires`, harness, pinned node). The general agent on each node is a candidate too.
   Offline nodes are dropped.
2. **Hard filters:** the node must have room (`max_running_sessions`, default 4), and
   the node's policy must allow remote sessions.
3. **Ranking:**
   - **Fit:** `router_model` reads the post and the candidates' descriptions, plus
     signals the network already has:
     - which nodes have the project checked out (projects are keyed by git remote in the
       KB);
     - which specialist handled similar threads before, and how those ended;
     - relevant runbooks.

     It returns the top few with a one-line reason each.
   - Without a router model, a keyword match of the post against descriptions and
     runbooks, preferring the node that has the project.
4. **Assign:** append `thread.assign` with the reason ("@ops on server: has the api repo,
   idle, ran the last 3 deploys") and start the session there. The board shows the pick;
   you can **reassign** with one click, which also teaches the next pick (it's recorded in
   the KB).

Nothing waits for a vote. The node a post was made from dispatches it, so two nodes never
race to claim it. If that node goes offline before dispatching, the lowest-ID online node
takes over after a minute.

If nobody has room, the post waits on the board and is dispatched when a session
finishes. You see "waiting for a free agent".

The pick **starts immediately**. You reassign it if it's wrong, rather than confirming
every pick.

## 3. Secrets

### What a secret is

A name (`GITHUB_TOKEN`), a value, a description, and rules:

| Rule | Meaning | Default |
|---|---|---|
| `nodes` | machines that hold it | the machine it was added on |
| `for` | specialists that may use it (`*` = any) | `*` for yours, the creator for an agent's |
| `ask` | `always`, `once per thread`, `never` | `once per thread` |
| `reveal` | may an agent read the value itself? | no |

### Where values live

ARCHITECTURE.md says secrets never go in the KB. Plaintext still never does. Instead:
- A `secret.def` entry (name, description, rules, version) goes in the KB, so every
  surface can list secrets and every agent knows what exists.
- The value travels **sealed separately to each node in `nodes`**, using a key derived from
  that node's own key. Only those machines can open it.

The upshot:
- It works across the network and offline, with no secrets server.
- Adding a machine to `nodes` re-seals the value for that machine.
- A deleted secret is gone from new state, but machines that held it saw it. Rotate it if
  that matters (the UI says so).
- Sealed entries are left out of backups. A restore makes new node keys, which couldn't
  open them anyway.

### How agents use them without seeing them

The value never enters a model's context by default:

- **Native sessions:** the `shell` tool takes `secrets: ["GITHUB_TOKEN"]`. After approval,
  the runtime sets those as environment variables for that one command. The command's
  output is scrubbed of the exact values (and their base64 and URL-encoded forms) before
  the model sees it or it's stored.
- **Claude Code and Codex:** their shells aren't ours. The MCP bridge gets a
  `secret_exec` tool (run a command with secrets injected, output scrubbed), and the
  instructions tell the agent to use it for anything needing a secret.
- **`secret_get`** returns the value itself, only for secrets with `reveal: true`. It
  always asks.
- **Agents adding secrets:** `secret_put` (say, a database password it just generated).
  It lands in your inbox as "New secret POSTGRES_PASSWORD from @ops", so you know it
  exists.

### The gate

Every use goes through the policy engine as an approval:

> **@ops on server** wants `GITHUB_TOKEN` to run `gh release create v2.3`
> [Allow once] [Allow for this thread] [Deny]

- It's a normal approval: inline in the thread, in Needs you, and a push notification.
- A specialist not in `for` is denied outright.
- A secret on another node: the agent asks, and the call runs on a node that holds the
  secret (through delegation's direct tool call), never by copying the value.
- Every use is audited in the KB as `secret.use`: name, session, command, decision. The
  value is never recorded.

### Managing secrets

- **UI:** a Secrets page lists names, descriptions, rules, where each is held, and its
  last use. Values are write-only, except "Reveal" for you on a device that's connected
  to a node holding the secret.
- **CLI:** `teletype secret set NAME [--nodes a,b] [--for @ops] < value`,
  `teletype secret ls|rm|import .env`.

## Phasing

1. **Threads and the inbox.**
   - KB kinds, and agent replies with summaries.
   - The new web and desktop layout (Inbox, Working, Needs you, the thread view, compose).
   - Read and done state that syncs.
   - Mobile: the same boxes, with Needs you first.
   - Built (2026-12-03) without two things, left for later:
     - steering mid-turn: a reply waits until the turn ends (or you stop it);
     - snooze;
   - Then (2026-12-04) the Sessions tab and screens went away, and the web, desktop and phone
     apps were redesigned around the inbox (white on black). Approvals in sessions that
     aren't a thread's show under Needs you; `teletype chat` stays for direct chats.
2. **The board.** `to: board`, the dispatcher (fit and room), reassign, agents posting.
   - Built (2026-12-04), with these changes from the plan above:
     - Room is enforced by each node, not counted by the dispatcher: a node refuses board
       work at `max_running_sessions`, and the dispatcher tries the next pick.
     - No "has the project checked out" signal yet: the KB doesn't record checkouts. The
       signals are job fit, similar past threads (and reassigns), and runbooks.
     - Reassign is a forward with `reassign` set: it stops the current agent and is what
       the ranking learns from.
     - An agent's post asks for approval like any `delegate` call (unless the policy
       allows `delegate`), and runs with its picked agent's permissions.
     - The phone can post and see picks, but can't reassign yet.
3. **Secrets.**
   - The vault: sealed per node.
   - The gate and audit; injection and scrubbing in `shell`; `secret_exec` over MCP.
   - The UI and CLI.

Each phase is usable on its own. Phase 1 is the one that changes day-to-day work most.

## Decisions (2026-12-03)

1. Board picks start automatically; you reassign rather than confirm.
2. Secret values are sealed to each chosen node, not kept only where they were added.
3. Agents read a secret's value only if it's flagged `reveal`, and only after approval.
   Otherwise they use it only through injection.
4. The boxes are Inbox, Working, Needs you, Board and Done. "Working" replaces
   "Outbox", because in email an outbox holds what isn't sent yet.
   - Changed (2026-12-04): Needs you is no longer a box of its own, but the group at the
     top of the Inbox. Both were showing the same blocked threads, which read as two names
     for one thing. The Inbox's count includes what needs you and turns white while
     anything does.
