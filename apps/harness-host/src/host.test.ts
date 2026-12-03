import assert from 'node:assert/strict';
import { test } from 'node:test';
import type { HookCallback, Options, SDKMessage } from '@anthropic-ai/claude-agent-sdk';
import { claudeAccount, claudeCode, type QueryFn } from './claude.ts';
import { serve } from './host.ts';
import type { Start } from './protocol.ts';
import { Lines, runtime } from './testing.ts';

const start: Start = {
  type: 'start',
  harness: 'claude-code',
  prompt: 'restart nginx',
  model: 'opus',
  cwd: '/home/me',
  resume: 'cc-1',
  system: 'You are running inside TELETYPE.',
  executable: '/usr/local/bin/claude',
  mcp: { name: 'teletype', url: 'http://127.0.0.1:7340/mcp', token: 'secret' },
  disallowed_tools: ['AskUserQuestion'],
};

const hookInput = (id: string, tool: string, input: unknown) =>
  ({
    hook_event_name: 'PreToolUse',
    tool_name: tool,
    tool_input: input,
    tool_use_id: id,
    session_id: 'cc-1',
    transcript_path: '',
    cwd: '/home/me',
  }) as Parameters<HookCallback>[0];

const preToolUse = (o: Options): HookCallback => o.hooks!.PreToolUse![0]!.hooks[0]!;

// A turn as Claude Code plays it: init, streamed text, two tool calls (one allowed,
// one denied), their results, and the result.
const fakeTurn =
  (seen: { options?: Options; prompt?: string; hookResults: unknown[] }): QueryFn =>
  ({ prompt, options }) =>
    (async function* () {
      seen.prompt = prompt as string;
      seen.options = options;
      const hook = preToolUse(options!);
      yield {
        type: 'system',
        subtype: 'init',
        session_id: 'cc-2',
        model: 'claude-opus-5-5',
        claude_code_version: '2.1.335',
        apiKeySource: 'ANTHROPIC_API_KEY',
      } as unknown as SDKMessage;
      yield {
        type: 'stream_event',
        parent_tool_use_id: null,
        event: { type: 'content_block_delta', index: 0, delta: { type: 'text_delta', text: 'Checking' } },
      } as unknown as SDKMessage;
      yield {
        type: 'assistant',
        parent_tool_use_id: null,
        message: { content: [{ type: 'text', text: 'Checking.' }, { type: 'tool_use', id: 't1', name: 'Bash', input: {} }] },
      } as unknown as SDKMessage;
      const signal = new AbortController().signal;
      seen.hookResults.push(await hook(hookInput('t1', 'Bash', { command: 'systemctl status nginx' }), 't1', { signal }));
      seen.hookResults.push(await hook(hookInput('t2', 'Bash', { command: 'rm -rf /' }), 't2', { signal }));
      // A prompt the hook didn't settle reuses the hook's decision.
      seen.hookResults.push(await options!.canUseTool!('Bash', { command: 'rm -rf /' }, { signal, toolUseID: 't2' } as never));
      yield {
        type: 'user',
        parent_tool_use_id: null,
        message: {
          role: 'user',
          content: [
            { type: 'tool_result', tool_use_id: 't1', content: [{ type: 'text', text: 'active (running)' }] },
            { type: 'tool_result', tool_use_id: 't2', content: 'no', is_error: true },
          ],
        },
      } as unknown as SDKMessage;
      yield {
        type: 'result',
        subtype: 'success',
        result: 'nginx is running.',
        is_error: false,
        stop_reason: 'end_turn',
        total_cost_usd: 0.01,
        usage: { input_tokens: 100, output_tokens: 20, cache_read_input_tokens: 50, cache_creation_input_tokens: 5 },
      } as unknown as SDKMessage;
    })();

test('a Claude Code turn', async () => {
  const lines = new Lines();
  const rt = runtime(lines, (_tool, input) => !JSON.stringify(input).includes('rm'));
  const seen: { options?: Options; prompt?: string; hookResults: unknown[] } = { hookResults: [] };
  lines.push(start);
  await serve(lines, rt.send, { 'claude-code': claudeCode(fakeTurn(seen)) });

  // The SDK is driven the way TELETYPE needs.
  const o = seen.options!;
  assert.equal(seen.prompt, 'restart nginx');
  assert.equal(o.cwd, '/home/me');
  assert.equal(o.model, 'opus');
  assert.equal(o.resume, 'cc-1');
  assert.equal(o.permissionMode, 'default');
  assert.equal(o.pathToClaudeCodeExecutable, '/usr/local/bin/claude');
  assert.deepEqual(o.disallowedTools, ['AskUserQuestion']);
  assert.deepEqual(o.systemPrompt, { type: 'preset', preset: 'claude_code', append: 'You are running inside TELETYPE.' });
  assert.deepEqual(o.mcpServers, {
    teletype: { type: 'http', url: 'http://127.0.0.1:7340/mcp', headers: { Authorization: 'Bearer secret' }, timeout: 86400000 },
  });

  // Each call was decided once, by the runtime.
  assert.deepEqual(
    rt.sent.filter((m) => m.type === 'permission'),
    [
      { type: 'permission', id: 't1', tool: 'Bash', input: { command: 'systemctl status nginx' } },
      { type: 'permission', id: 't2', tool: 'Bash', input: { command: 'rm -rf /' } },
    ],
  );
  assert.deepEqual(seen.hookResults, [
    { hookSpecificOutput: { hookEventName: 'PreToolUse', permissionDecision: 'allow', permissionDecisionReason: 'Allowed by TELETYPE.' } },
    { hookSpecificOutput: { hookEventName: 'PreToolUse', permissionDecision: 'deny', permissionDecisionReason: 'no' } },
    { behavior: 'deny', message: 'no' },
  ]);

  assert.deepEqual(
    rt.sent.filter((m) => m.type !== 'permission'),
    [
      { type: 'ready', session: 'cc-2', model: 'claude-opus-5-5', version: '2.1.335', auth: 'API key' },
      { type: 'text_delta', text: 'Checking' },
      { type: 'assistant', text: 'Checking.' },
      { type: 'tool_result', id: 't1', text: 'active (running)', is_error: false },
      { type: 'tool_result', id: 't2', text: 'no', is_error: true },
      {
        type: 'result',
        text: 'nginx is running.',
        is_error: false,
        stop: 'end_turn',
        usage: { input_tokens: 100, output_tokens: 20, cache_read_tokens: 50, cache_write_tokens: 5 },
        cost_usd: 0.01,
      },
    ],
  );
});

test('an interrupted turn', async () => {
  const lines = new Lines();
  // The runtime never answers; it interrupts instead.
  const rt = runtime(lines, () => undefined);
  let hookResult: unknown;
  const query: QueryFn = ({ options }) =>
    (async function* () {
      const signal = options!.abortController!.signal;
      const decided = preToolUse(options!)(hookInput('t1', 'Bash', { command: 'make deploy' }), 't1', { signal });
      setImmediate(() => lines.push({ type: 'interrupt' }));
      hookResult = await decided;
      if (!signal.aborted) await new Promise((r) => signal.addEventListener('abort', r));
      throw new Error('aborted');
    })();
  lines.push(start);
  await serve(lines, rt.send, { 'claude-code': claudeCode(query) });
  assert.equal((hookResult as { hookSpecificOutput: { permissionDecision: string } }).hookSpecificOutput.permissionDecision, 'deny');
  // Nothing more to report: the runtime knows it interrupted.
  assert.deepEqual(rt.sent.map((m) => m.type), ['permission']);
});

test('failures are reported', async () => {
  const errors = async (adapters: Parameters<typeof serve>[2], first: object = start) => {
    const lines = new Lines();
    const rt = runtime(lines);
    lines.push(first);
    await serve(lines, rt.send, adapters);
    return rt.sent;
  };
  assert.deepEqual(await errors({}), [{ type: 'error', text: 'harness-host: unknown harness "claude-code"' }]);
  assert.deepEqual(await errors({}, { type: 'decision' }), [{ type: 'error', text: 'harness-host: the first line must be a start or status message' }]);
  const failing: QueryFn = () =>
    (async function* () {
      throw new Error('Claude Code is not signed in');
    })();
  assert.deepEqual(await errors({ 'claude-code': claudeCode(failing) }), [
    { type: 'error', text: 'Claude Code is not signed in. To sign in, run `claude` on this node and use /login; a Claude subscription works.' },
  ]);
  assert.deepEqual(await errors({ 'claude-code': claudeCode(failing) }, { ...start, auth: 'api_key' }), [
    { type: 'error', text: 'Claude Code is not signed in. To sign in, set ANTHROPIC_API_KEY for the TELETYPE daemon.' },
  ]);
  const silent: QueryFn = () => (async function* () {})();
  assert.deepEqual(await errors({ 'claude-code': claudeCode(silent) }), [
    { type: 'error', text: 'Claude Code stopped without finishing the turn' },
  ]);
});

test('the CLI signs itself in', async () => {
  const saved = { ...process.env };
  process.env.ANTHROPIC_API_KEY = 'sk-ant-test';
  process.env.CLAUDECODE = '1';
  try {
    const envs: Record<string, string | undefined>[] = [];
    let ready: unknown;
    const query: QueryFn = ({ options }) => {
      envs.push(options!.env as Record<string, string | undefined>);
      const gen = (async function* () {
        yield {
          type: 'system',
          subtype: 'init',
          session_id: 'cc-3',
          model: 'claude-opus-5-5',
          claude_code_version: '2.1.335',
          apiKeySource: 'none',
        } as unknown as SDKMessage;
        yield {
          type: 'result',
          subtype: 'success',
          result: 'Invalid API key · Please run /login',
          is_error: true,
          stop_reason: null,
          total_cost_usd: 0,
          usage: { input_tokens: 0, output_tokens: 0, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 },
        } as unknown as SDKMessage;
      })();
      return Object.assign(gen, { accountInfo: async () => ({ subscriptionType: 'max', email: 'me@example.com', tokenSource: 'claude.ai' }) });
    };
    for (const auth of ['login', 'api_key'] as const) {
      const lines = new Lines();
      const rt = runtime(lines);
      lines.push({ ...start, auth });
      await serve(lines, rt.send, { 'claude-code': claudeCode(query) });
      ready ??= rt.sent[0];
      const result = rt.sent.at(-1) as { type: string; text: string; is_error: boolean };
      assert.equal(result.type, 'result');
      assert.equal(result.is_error, true);
      assert.match(result.text, /^Invalid API key · Please run \/login\. To sign in, /);
    }
    // A subscription is used unless TELETYPE is told to use API keys; never the parent session.
    assert.equal(envs[0]!.ANTHROPIC_API_KEY, undefined);
    assert.equal(envs[1]!.ANTHROPIC_API_KEY, 'sk-ant-test');
    assert.equal(envs[0]!.CLAUDECODE, undefined);
    assert.equal(envs[0]!.PATH, process.env.PATH);
    // The account shows by its plan, never its email.
    assert.deepEqual(ready, { type: 'ready', session: 'cc-3', model: 'claude-opus-5-5', version: '2.1.335', auth: 'Claude Max' });
  } finally {
    process.env = saved;
  }
});

test('sign-in status', async () => {
  const check = async (account: object | Error) => {
    let closed = false;
    let options: Options | undefined;
    const query: QueryFn = (p) => {
      options = p.options;
      const gen = (async function* () {})();
      return Object.assign(gen, {
        initializationResult: async () => {
          if (account instanceof Error) throw account;
          return { account };
        },
        close: () => {
          closed = true;
        },
      });
    };
    const lines = new Lines();
    const rt = runtime(lines);
    lines.push({ type: 'status', harness: 'claude-code', executable: '/usr/local/bin/claude' });
    await serve(lines, rt.send, { 'claude-code': claudeCode(query) });
    assert.ok(closed, 'the query is closed');
    assert.equal(options!.pathToClaudeCodeExecutable, '/usr/local/bin/claude');
    return rt.sent;
  };
  assert.deepEqual(await check({ subscriptionType: 'pro', tokenSource: 'claude.ai', email: 'me@example.com' }), [
    { type: 'status', signed_in: true, account: 'Claude Pro' },
  ]);
  assert.deepEqual(await check({ apiKeySource: 'ANTHROPIC_API_KEY' }), [{ type: 'status', signed_in: true, account: 'API key' }]);
  assert.deepEqual(await check({ tokenSource: 'none', apiKeySource: 'none' }), [
    {
      type: 'status',
      signed_in: false,
      text: "Claude Code isn't signed in. To sign in, run `claude` on this node and use /login; a Claude subscription works.",
    },
  ]);
  assert.deepEqual(await check(new Error('spawn claude ENOENT')), [{ type: 'status', signed_in: false, text: 'spawn claude ENOENT' }]);
});

test('account labels', () => {
  assert.equal(claudeAccount(undefined), undefined);
  assert.equal(claudeAccount({ subscriptionType: 'team', email: 'me@example.com' }), 'Claude Team');
  assert.equal(claudeAccount({ apiProvider: 'bedrock' }), 'Amazon Bedrock');
  assert.equal(claudeAccount({ apiProvider: 'firstParty', tokenSource: 'CLAUDE_CODE_OAUTH_TOKEN' }), 'Claude account');
});
