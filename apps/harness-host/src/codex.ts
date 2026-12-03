import { spawn } from 'node:child_process';
import { createInterface } from 'node:readline';
import { capitalize, cliEnv, errorText, resolveCommand, withSignInHint, withTimeout } from './exec.ts';
import type { Harness, HostMessage, Status, StatusRequest, Turn, Usage } from './protocol.ts';

/** A running `codex app-server`: JSON lines in and out. */
export interface Transport {
  write(line: string): void;
  lines: AsyncIterable<string>;
  close(): void;
  /** Why the process ended early, if it did (e.g. the CLI isn't installed). */
  failure(): string | undefined;
}

export type Spawner = (executable: string, env: Record<string, string>) => Transport;

/** Starts the user's own `codex app-server`. */
export const spawnAppServer: Spawner = (executable, env) => {
  const cmd = resolveCommand(executable);
  const child = spawn(cmd.command, [...cmd.args, 'app-server'], { env, stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true });
  let failure: string | undefined;
  child.on('error', (e) => {
    failure = (e as NodeJS.ErrnoException).code === 'ENOENT' ? `${executable}: not found` : `${executable}: ${e.message}`;
  });
  child.stdin.on('error', () => {}); // a write after it exited; failure() says why
  child.stderr.on('data', (d) => process.stderr.write(d));
  return {
    write: (line) => {
      if (child.stdin.writable) child.stdin.write(line + '\n');
    },
    lines: createInterface({ input: child.stdout, crlfDelay: Infinity }),
    close: () => {
      child.stdin.end();
      setTimeout(() => child.kill(), 2000).unref();
    },
    failure: () => failure ?? (child.exitCode ? `codex app-server exited with status ${child.exitCode}` : undefined),
  };
};

interface RpcMessage {
  id?: number | string;
  method?: string;
  params?: any;
  result?: any;
  error?: { code?: number; message?: string };
}

class RpcError extends Error {
  code?: number;
}

/**
 * JSON-RPC over app-server's stdio: one object per line, without a "jsonrpc" field.
 * Server requests go to onRequest, notifications to onNotification.
 */
export class Rpc {
  private nextId = 1;
  private pending = new Map<number | string, { resolve: (v: any) => void; reject: (e: Error) => void }>();
  private ended?: Error;
  onNotification: (method: string, params: any) => void = () => {};
  onRequest: (method: string, params: any) => Promise<unknown> = async (method) => {
    throw new Error(`unsupported request ${method}`);
  };
  /** Settles when the server's output ends. */
  readonly done: Promise<void>;

  private t: Transport;

  constructor(t: Transport) {
    this.t = t;
    this.done = this.read();
  }

  private async read() {
    try {
      for await (const line of this.t.lines) {
        let m: RpcMessage;
        try {
          m = JSON.parse(line);
        } catch {
          continue;
        }
        this.dispatch(m);
      }
    } catch {
      // the stream broke; treated as the end
    }
    this.ended = new Error(this.t.failure() ?? 'codex app-server exited');
    for (const p of this.pending.values()) p.reject(this.ended);
    this.pending.clear();
  }

  private dispatch(m: RpcMessage) {
    if (m.method && m.id !== undefined) {
      const id = m.id;
      this.onRequest(m.method, m.params).then(
        (result) => this.send({ id, result }),
        (e) => this.send({ id, error: { code: -32603, message: errorText(e) } }),
      );
    } else if (m.method) {
      this.onNotification(m.method, m.params);
    } else if (m.id !== undefined) {
      const p = this.pending.get(m.id);
      this.pending.delete(m.id);
      if (!p) return;
      if (m.error) {
        const e = new RpcError(m.error.message ?? 'request failed');
        e.code = m.error.code;
        p.reject(e);
      } else {
        p.resolve(m.result);
      }
    }
  }

  private send(m: RpcMessage) {
    this.t.write(JSON.stringify(m));
  }

  request<T = any>(method: string, params: unknown): Promise<T> {
    if (this.ended) return Promise.reject(this.ended);
    const id = this.nextId++;
    return new Promise<T>((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.send({ id, method, params });
    });
  }

  notify(method: string, params?: unknown) {
    this.send(params === undefined ? { method } : { method, params });
  }

  /** Why the server's output ended. */
  failureText(): string {
    return this.ended?.message ?? 'codex app-server exited';
  }

  close() {
    this.t.close();
  }
}

// Setup requests answer quickly; a turn takes as long as it takes.
const SETUP_MS = 2 * 60 * 1000;
// Approvals and delegations can take as long as the user does.
const DAY_SECONDS = 24 * 60 * 60;

const signInHint = 'run `codex login` on this node; a ChatGPT subscription works';
const notSignedIn = `Codex isn't signed in. To sign in, ${signInHint}.`;

interface Account {
  type: 'apiKey' | 'chatgpt' | 'amazonBedrock' | 'gcp' | string;
  planType?: string;
}

/** What Codex is signed in with, without the account's email. */
export function codexAccount(account: Account | null | undefined): string | undefined {
  if (!account) return undefined;
  switch (account.type) {
    case 'chatgpt':
      return account.planType && account.planType !== 'unknown' ? `ChatGPT ${capitalize(account.planType)}` : 'ChatGPT';
    case 'apiKey':
      return 'API key';
    case 'amazonBedrock':
      return 'Amazon Bedrock';
    case 'gcp':
      return 'Google Cloud';
    default:
      return account.type;
  }
}

/** Opens app-server and checks its sign-in. */
async function connect(rpc: Rpc): Promise<{ version: string; account: string; signedIn: boolean }> {
  const init = await withTimeout(
    rpc.request('initialize', {
      clientInfo: { name: 'teletype', title: 'TELETYPE', version: '0.1.0' },
      capabilities: { experimentalApi: true },
    }),
    SETUP_MS,
    'starting Codex',
  );
  rpc.notify('initialized');
  const read = await withTimeout(rpc.request('account/read', {}), SETUP_MS, 'reading the Codex account');
  const version = /(\d+\.\d+\.\d+[\w.-]*)/.exec(init?.userAgent ?? '')?.[1] ?? '';
  const label = codexAccount(read?.account);
  // No account and no need for one: a provider configured in Codex (e.g. a local model).
  const signedIn = label !== undefined || read?.requiresOpenaiAuth === false;
  return { version, account: label ?? (signedIn ? 'Codex provider' : ''), signedIn };
}

/** A form elicitation answered "accept, this once". */
function acceptContent(params: any): Record<string, unknown> {
  const content: Record<string, unknown> = {};
  const props = params?.requestedSchema?.properties ?? {};
  for (const [key, field] of Object.entries<any>(props)) {
    const options: string[] = [
      ...(Array.isArray(field?.enum) ? field.enum : []),
      ...(Array.isArray(field?.oneOf) ? field.oneOf.map((o: any) => o?.const) : []),
      ...(Array.isArray(field?.anyOf) ? field.anyOf.map((o: any) => o?.const) : []),
    ].filter((o): o is string => typeof o === 'string');
    const once = options.find((o) => /^(?:once|accept|approve|allow|yes)(?:[_\s-]*(?:once|this[_\s-]*time))?$/i.test(o.trim()));
    if (once !== undefined) content[key] = once;
    else if (field?.default !== undefined && field?.default !== null) content[key] = field.default;
    else if (field?.type === 'boolean') content[key] = false;
  }
  return content;
}

function commandText(item: any): string {
  const out = typeof item.aggregatedOutput === 'string' ? item.aggregatedOutput : '';
  if (item.status === 'declined') return 'Declined.';
  if (typeof item.exitCode === 'number' && item.exitCode !== 0) return `${out}\n(exit status ${item.exitCode})`.trim();
  return out;
}

function mcpText(item: any): string {
  if (item.error?.message) return item.error.message;
  const content = item.result?.content;
  if (!Array.isArray(content)) return '';
  return content.map((b: any) => (b?.type === 'text' ? (b.text ?? '') : `[${b?.type ?? 'content'}]`)).join('\n');
}

function changesInput(item: any) {
  return (item?.changes ?? []).map((c: any) => ({ path: c.path, kind: c.kind?.type ?? c.kind, diff: c.diff }));
}

/**
 * Runs turns on Codex through `codex app-server`, driving the user's own `codex`
 * (start.executable) with their own config and sign-in. The thread runs read-only and
 * asks before anything that isn't known to be safe, so every command, edit and
 * outside MCP call waits for TELETYPE's decision.
 */
export function codex(spawner: Spawner = spawnAppServer): Harness {
  return {
    async status(req: StatusRequest): Promise<Status> {
      const rpc = new Rpc(spawner(req.executable || 'codex', cliEnv('codex', req.auth)));
      try {
        const c = await connect(rpc);
        return c.signedIn
          ? { signed_in: true, account: c.account, version: c.version }
          : { signed_in: false, version: c.version, text: notSignedIn };
      } finally {
        rpc.close();
      }
    },
    turn: (t) => runTurn(spawner, t),
  };
}

async function runTurn(spawner: Spawner, { start, send, permission, signal }: Turn): Promise<void> {
  const rpc = new Rpc(spawner(start.executable || 'codex', cliEnv('codex', start.auth)));
  const bridge = start.mcp?.name;
  let threadId = '';
  let turnId = '';
  let model = start.model ?? '';
  const items = new Map<string, any>(); // started items, for approvals that refer to them
  const asked = new Set<string>(); // items TELETYPE decided on
  const approvedMcp = new Map<string, string[]>(); // server -> permission ids granted, not yet used
  const usage: Usage = { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0 };
  let lastText = '';
  let n = 0;

  let finish!: (turn: any) => void;
  const completed = new Promise<any>((resolve) => (finish = resolve));
  const early: any[] = []; // notifications for a turn whose id isn't known yet

  const reportDone = (item: any) => {
    const id = item.id as string;
    const ran = !asked.has(id);
    const toolUse = (tool: string, input: unknown, text: string) => {
      if (ran) send({ type: 'tool_use', id, tool, input, text });
    };
    switch (item.type) {
      case 'agentMessage':
        if (item.text) {
          lastText = item.text;
          send({ type: 'assistant', text: item.text });
        }
        return;
      case 'reasoning': {
        const text = [...(item.summary ?? []), ...(item.content ?? [])].join('\n\n');
        if (text) send({ type: 'thinking', text });
        return;
      }
      case 'commandExecution':
        toolUse('exec', { command: item.command, cwd: item.cwd }, "Codex ran this without asking: its read-only sandbox allows it.");
        send({ type: 'tool_result', id, text: commandText(item), is_error: item.status !== 'completed' });
        return;
      case 'fileChange':
        toolUse('apply_patch', { changes: changesInput(item) }, 'Codex made this change without asking.');
        send({
          type: 'tool_result',
          id,
          text: item.status === 'completed' ? 'Applied.' : item.status === 'declined' ? 'Declined.' : 'The change failed.',
          is_error: item.status !== 'completed',
        });
        return;
      case 'mcpToolCall': {
        if (item.server === bridge) return; // the bridge records its own calls
        const granted = approvedMcp.get(item.server)?.shift();
        const resultId = granted ?? id;
        if (!granted) {
          send({
            type: 'tool_use',
            id,
            tool: `mcp__${item.server}__${item.tool}`,
            input: item.arguments ?? {},
            text: 'Codex called this MCP tool without asking.',
          });
        }
        send({ type: 'tool_result', id: resultId, text: mcpText(item), is_error: item.status === 'failed' || !!item.error });
        return;
      }
      case 'webSearch':
        toolUse('web_search', { query: item.query }, 'Codex searched the web without asking.');
        send({ type: 'tool_result', id, text: '', is_error: false });
        return;
    }
  };

  const onTurnNotification = (method: string, p: any) => {
    switch (method) {
      case 'item/started':
        items.set(p.item.id, p.item);
        return;
      case 'item/completed':
        items.set(p.item.id, p.item);
        reportDone(p.item);
        return;
      case 'item/agentMessage/delta':
        send({ type: 'text_delta', text: p.delta });
        return;
      case 'item/reasoning/summaryTextDelta':
      case 'item/reasoning/textDelta':
        send({ type: 'thinking_delta', text: p.delta });
        return;
      case 'thread/tokenUsage/updated': {
        const l = p.tokenUsage?.last;
        if (!l) return;
        usage.input_tokens += Math.max(0, (l.inputTokens ?? 0) - (l.cachedInputTokens ?? 0));
        usage.cache_read_tokens += l.cachedInputTokens ?? 0;
        usage.cache_write_tokens += l.cacheWriteInputTokens ?? 0;
        usage.output_tokens += l.outputTokens ?? 0;
        return;
      }
      case 'turn/completed':
        finish(p.turn);
        return;
    }
  };

  rpc.onNotification = (method, p) => {
    if (p?.threadId && threadId && p.threadId !== threadId) return; // another thread's (a subagent's)
    if (!turnId) {
      early.push([method, p]);
      return;
    }
    if (p?.turnId && p.turnId !== turnId) return;
    if (method === 'turn/completed' && p.turn?.id !== turnId) return;
    onTurnNotification(method, p);
  };

  const decide = async (id: string, tool: string, input: unknown) => {
    asked.add(id);
    return permission({ id, tool, input });
  };

  rpc.onRequest = async (method, p) => {
    switch (method) {
      case 'item/commandExecution/requestApproval': {
        // An item can ask more than once (e.g. a shell pipeline's parts).
        const id = asked.has(p.itemId) && p.approvalId ? p.approvalId : p.itemId;
        const d = await decide(id, 'exec', { command: p.command ?? items.get(p.itemId)?.command, cwd: p.cwd, reason: p.reason ?? undefined });
        asked.add(p.itemId);
        return { decision: d.allow ? 'accept' : 'decline' };
      }
      case 'item/fileChange/requestApproval': {
        const d = await decide(p.itemId, 'apply_patch', { changes: changesInput(items.get(p.itemId)), reason: p.reason ?? undefined });
        return { decision: d.allow ? 'accept' : 'decline' };
      }
      case 'mcpServer/elicitation/request': {
        if (p.mode === 'url') return { action: 'cancel', content: null, _meta: null };
        if (p.serverName === bridge) return { action: 'accept', content: acceptContent(p), _meta: null };
        const id = `elicitation-${++n}`;
        const d = await decide(id, `mcp__${p.serverName}`, { message: p.message });
        if (!d.allow) return { action: 'decline', content: null, _meta: null };
        approvedMcp.set(p.serverName, [...(approvedMcp.get(p.serverName) ?? []), id]);
        return { action: 'accept', content: acceptContent(p), _meta: null };
      }
      case 'item/permissions/requestApproval': {
        const d = await decide(`permissions-${++n}`, 'permissions', { permissions: p.permissions, reason: p.reason ?? undefined });
        return d.allow ? { permissions: p.permissions, scope: 'turn' } : { permissions: {}, scope: 'turn' };
      }
      case 'item/tool/requestUserInput':
        // TELETYPE has no one to ask mid-turn; the model carries on without answers.
        return { answers: {} };
      default:
        throw new Error(`TELETYPE doesn't handle ${method}`);
    }
  };

  const interrupt = () => {
    if (threadId && turnId) rpc.request('turn/interrupt', { threadId, turnId }).catch(() => {});
    else rpc.close();
  };
  signal.addEventListener('abort', interrupt, { once: true });

  try {
    const conn = await connect(rpc);
    if (!conn.signedIn) throw new Error(notSignedIn);
    if (signal.aborted) return;

    const params: Record<string, unknown> = {
      cwd: start.cwd,
      // Read-only, and ask about anything not known to be safe: TELETYPE decides.
      approvalPolicy: 'untrusted',
      sandbox: 'read-only',
    };
    if (start.model) params.model = start.model;
    if (start.system) params.developerInstructions = start.system;
    if (start.mcp) {
      params.config = {
        [`mcp_servers.${start.mcp.name}`]: {
          url: start.mcp.url,
          http_headers: { Authorization: `Bearer ${start.mcp.token}` },
          tool_timeout_sec: DAY_SECONDS,
        },
      };
    }
    const opened = start.resume
      ? await withTimeout(rpc.request('thread/resume', { threadId: start.resume, ...params }), SETUP_MS, 'resuming the Codex thread')
      : await withTimeout(rpc.request('thread/start', params), SETUP_MS, 'starting a Codex thread');
    threadId = opened.thread.id;
    model = opened.model || model;
    send({ type: 'ready', session: threadId, model, version: conn.version, auth: conn.account });
    if (signal.aborted) return;

    const started = await withTimeout(
      rpc.request('turn/start', { threadId, input: [{ type: 'text', text: start.prompt, text_elements: [] }] }),
      SETUP_MS,
      'starting the Codex turn',
    );
    turnId = started.turn.id;
    for (const [method, p] of early.splice(0)) rpc.onNotification(method, p);

    const turn = await Promise.race([
      completed,
      rpc.done.then(() => {
        throw new Error(`${rpc.failureText()} before the turn finished`);
      }),
    ]);
    if (signal.aborted) return;
    const result = (text: string, isError: boolean, stop: string): HostMessage => ({
      type: 'result',
      text,
      is_error: isError,
      stop,
      usage,
      model,
    });
    switch (turn.status) {
      case 'completed':
        send(result(lastText, false, 'end_turn'));
        return;
      case 'interrupted':
        send(result('Codex interrupted the turn.', true, 'interrupted'));
        return;
      default:
        send(result(loginHint(turn.error?.message ?? 'the turn failed'), true, 'error'));
    }
  } catch (e) {
    if (signal.aborted) return;
    throw new Error(loginHint(errorText(e)));
  } finally {
    signal.removeEventListener('abort', interrupt);
    rpc.close();
  }
}

export function loginHint(text: string): string {
  return withSignInHint(text, signInHint);
}

