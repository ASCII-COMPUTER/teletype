import { query as sdkQuery } from '@anthropic-ai/claude-agent-sdk';
import type { AccountInfo, HookCallback, Options, SDKMessage, SDKUserMessage } from '@anthropic-ai/claude-agent-sdk';
import { capitalize, cliEnv, errorText, resolveCommand, withSignInHint, withTimeout } from './exec.ts';
import type { Auth, Decision, Harness, HostMessage, Status, StatusRequest, Turn, Usage } from './protocol.ts';

/** The part of the Agent SDK's Query that TELETYPE uses. */
export type QueryLike = AsyncIterable<SDKMessage> & {
  accountInfo?(): Promise<AccountInfo>;
  initializationResult?(): Promise<{ account: AccountInfo }>;
  close?(): void;
};

/** The Agent SDK's query(), or a stand-in for tests. */
export type QueryFn = (params: { prompt: string | AsyncIterable<SDKUserMessage>; options?: Options }) => QueryLike;

const STATUS_MS = 60 * 1000;

const providers: Record<string, string> = {
  bedrock: 'Amazon Bedrock',
  vertex: 'Google Vertex AI',
  foundry: 'Microsoft Foundry',
  anthropicAws: 'Claude Platform on AWS',
  anthropicGoogleCloud: 'Claude on Google Cloud',
  gateway: 'Gateway',
};

/** What Claude Code is signed in with, without the account's email; undefined if nothing. */
export function claudeAccount(a: AccountInfo | undefined): string | undefined {
  if (!a) return undefined;
  if (a.apiProvider && a.apiProvider !== 'firstParty') return providers[a.apiProvider] ?? a.apiProvider;
  const has = (v?: string) => !!v && v !== 'none';
  if (a.subscriptionType) return `Claude ${capitalize(a.subscriptionType)}`;
  if (has(a.apiKeySource)) return 'API key';
  if (has(a.tokenSource)) return 'Claude account';
  return undefined;
}

function signInHint(auth: Auth | undefined): string {
  return auth === 'api_key'
    ? 'set ANTHROPIC_API_KEY for the TELETYPE daemon'
    : 'run `claude` on this node and use /login; a Claude subscription works';
}

export function loginHint(text: string, auth?: Auth): string {
  return withSignInHint(text, signInHint(auth));
}

/** The CLI to give the SDK: npm's Windows .cmd shims resolved to what they run. */
function executable(path: string | undefined): string | undefined {
  if (!path) return undefined;
  const cmd = resolveCommand(path);
  return cmd.script ?? cmd.command;
}

/** Waits forever without yielding: keeps a query open for its initialize exchange. */
async function* idle(signal: AbortSignal): AsyncGenerator<SDKUserMessage> {
  await new Promise<void>((resolve) => signal.addEventListener('abort', () => resolve(), { once: true }));
}

// Approvals and delegations can take as long as the user does.
const DAY_SECONDS = 24 * 60 * 60;

/**
 * Runs turns on Claude Code through the Agent SDK, driving the user's own `claude`
 * (start.executable) with their own settings and sign-in, a Claude subscription
 * included. Every tool call, including those of subagents, waits for TELETYPE's
 * decision: a PreToolUse hook asks for it, and canUseTool covers any prompt the hook
 * leaves to Claude Code.
 */
export function claudeCode(query: QueryFn = sdkQuery as QueryFn): Harness {
  return { turn: (t) => runTurn(query, t), status: (req) => status(query, req) };
}

/** Starts Claude Code without a prompt and reads its account. Nothing reaches a model. */
async function status(query: QueryFn, req: StatusRequest): Promise<Status> {
  const abortController = new AbortController();
  const q = query({
    prompt: idle(abortController.signal),
    options: {
      abortController,
      env: cliEnv('claude-code', req.auth),
      pathToClaudeCodeExecutable: executable(req.executable),
      permissionMode: 'default',
      stderr: (data) => process.stderr.write(data),
    },
  });
  try {
    if (!q.initializationResult) throw new Error('this Agent SDK cannot report the account');
    const init = await withTimeout(q.initializationResult(), STATUS_MS, 'starting Claude Code');
    const account = claudeAccount(init.account);
    return account
      ? { signed_in: true, account }
      : { signed_in: false, text: `Claude Code isn't signed in. To sign in, ${signInHint(req.auth)}.` };
  } catch (e) {
    return { signed_in: false, text: loginHint(errorText(e), req.auth) };
  } finally {
    q.close?.();
    abortController.abort();
  }
}

async function runTurn(query: QueryFn, { start, send, permission, signal }: Turn): Promise<void> {
  const decided = new Map<string, Promise<Decision>>();
  const decide = (id: string, tool: string, input: unknown): Promise<Decision> => {
    let d = decided.get(id);
    if (!d) {
      d = permission({ id, tool, input });
      decided.set(id, d);
    }
    return d;
  };
  const denial = (d: Decision) => d.message || 'TELETYPE denied this call.';

  const preToolUse: HookCallback = async (input, toolUseID) => {
    if (input.hook_event_name !== 'PreToolUse') return {};
    const d = await decide(input.tool_use_id || toolUseID || '', input.tool_name, input.tool_input);
    return {
      hookSpecificOutput: {
        hookEventName: 'PreToolUse',
        permissionDecision: d.allow ? 'allow' : 'deny',
        permissionDecisionReason: d.allow ? 'Allowed by TELETYPE.' : denial(d),
      },
    };
  };

  const abortController = new AbortController();
  if (signal.aborted) abortController.abort();
  signal.addEventListener('abort', () => abortController.abort(), { once: true });

  const options: Options = {
    cwd: start.cwd,
    abortController,
    // Manual approvals: never the auto-mode classifier or a settings default.
    permissionMode: 'default',
    includePartialMessages: true,
    systemPrompt: start.system
      ? { type: 'preset', preset: 'claude_code', append: start.system }
      : { type: 'preset', preset: 'claude_code' },
    hooks: { PreToolUse: [{ hooks: [preToolUse], timeout: DAY_SECONDS, onFailure: 'block' }] },
    canUseTool: async (tool, input, opts) => {
      const d = await decide(opts.toolUseID, tool, input);
      return d.allow ? { behavior: 'allow', updatedInput: input } : { behavior: 'deny', message: denial(d) };
    },
    stderr: (data) => process.stderr.write(data),
    // The CLI's own sign-in, unless TELETYPE is set to use API keys.
    env: cliEnv('claude-code', start.auth),
  };
  if (start.model) options.model = start.model;
  if (start.resume) options.resume = start.resume;
  const cli = executable(start.executable);
  if (cli) options.pathToClaudeCodeExecutable = cli;
  if (start.disallowed_tools?.length) options.disallowedTools = start.disallowed_tools;
  if (start.mcp) {
    options.mcpServers = {
      [start.mcp.name]: {
        type: 'http',
        url: start.mcp.url,
        headers: { Authorization: `Bearer ${start.mcp.token}` },
        timeout: DAY_SECONDS * 1000,
      },
    };
  }

  let finished = false;
  const q = query({ prompt: start.prompt, options });
  try {
    for await (const m of q) {
      if (m.type === 'system' && m.subtype === 'init') {
        send({
          type: 'ready',
          session: m.session_id,
          model: m.model,
          version: m.claude_code_version,
          auth: (await account(q)) ?? (m.apiKeySource && m.apiKeySource !== 'none' ? 'API key' : undefined),
        });
        continue;
      }
      if (m.type === 'result' && (m.subtype !== 'success' || m.is_error)) {
        const text = m.subtype === 'success' ? m.result : m.errors.join('; ') || m.subtype;
        send(resultMessage(m, loginHint(text, start.auth)));
        finished = true;
        continue;
      }
      finished = translate(m, send) || finished;
    }
  } catch (e) {
    if (signal.aborted) throw e;
    throw new Error(loginHint(errorText(e), start.auth));
  }
  if (!finished && !signal.aborted) throw new Error('Claude Code stopped without finishing the turn');
}

/** The account label, if the SDK can tell; it never holds up a turn for long. */
async function account(q: QueryLike): Promise<string | undefined> {
  if (!q.accountInfo) return undefined;
  try {
    return claudeAccount(await withTimeout(q.accountInfo(), 10_000, 'reading the account'));
  } catch {
    return undefined;
  }
}

function resultMessage(m: Extract<SDKMessage, { type: 'result' }>, text: string): HostMessage {
  const u = m.usage;
  return {
    type: 'result',
    text,
    is_error: m.subtype !== 'success' || m.is_error,
    stop: m.stop_reason ?? 'end_turn',
    usage: {
      input_tokens: u.input_tokens,
      output_tokens: u.output_tokens,
      cache_read_tokens: u.cache_read_input_tokens,
      cache_write_tokens: u.cache_creation_input_tokens,
    },
    cost_usd: m.total_cost_usd,
  };
}

function toolResultText(content: unknown): string {
  if (typeof content === 'string') return content;
  if (!Array.isArray(content)) return '';
  return content
    .map((b: { type?: string; text?: string }) => (b.type === 'text' ? (b.text ?? '') : `[${b.type ?? 'content'}]`))
    .join('\n');
}

/** Sends what the runtime needs from one SDK message; true for the turn's result. */
export function translate(m: SDKMessage, send: (m: HostMessage) => void): boolean {
  switch (m.type) {
    case 'system':
      if (m.subtype === 'init') {
        send({ type: 'ready', session: m.session_id, model: m.model, version: m.claude_code_version, auth: m.apiKeySource });
      }
      return false;
    case 'stream_event': {
      if (m.parent_tool_use_id) return false; // a subagent's
      const e = m.event;
      if (e.type === 'content_block_delta') {
        if (e.delta.type === 'text_delta') send({ type: 'text_delta', text: e.delta.text });
        else if (e.delta.type === 'thinking_delta') send({ type: 'thinking_delta', text: e.delta.thinking });
      }
      return false;
    }
    case 'assistant':
      if (m.parent_tool_use_id) return false;
      for (const b of m.message.content) {
        if (b.type === 'text') send({ type: 'assistant', text: b.text });
        else if (b.type === 'thinking') send({ type: 'thinking', text: b.thinking });
      }
      return false;
    case 'user': {
      const content = m.message.content;
      if (typeof content === 'string') return false;
      for (const b of content) {
        if (b.type === 'tool_result') {
          send({ type: 'tool_result', id: b.tool_use_id, text: toolResultText(b.content), is_error: b.is_error === true });
        }
      }
      return false;
    }
    case 'result':
      send(resultMessage(m, m.subtype === 'success' ? m.result : m.errors.join('; ') || m.subtype));
      return true;
  }
  return false;
}
