import assert from 'node:assert/strict';
import { test } from 'node:test';
import { codex, codexAccount, type Spawner, type Transport } from './codex.ts';
import { serve } from './host.ts';
import type { HostMessage, Start } from './protocol.ts';
import { Lines, runtime } from './testing.ts';

/** A stand-in for `codex app-server`, scripted per test. */
class AppServer {
  readonly out = new Lines();
  readonly received: any[] = [];
  spawned?: { executable: string; env: Record<string, string> };
  closed = false;
  private waiting = new Map<string, (result: any) => void>();
  private n = 0;

  private handle: (s: AppServer, m: any) => void;

  constructor(handle: (s: AppServer, m: any) => void) {
    this.handle = handle;
  }

  spawner: Spawner = (executable, env) => {
    this.spawned = { executable, env };
    const t: Transport = {
      write: (line) => {
        const m = JSON.parse(line);
        this.received.push(m);
        if (m.method === undefined && this.waiting.has(m.id)) {
          this.waiting.get(m.id)!(m.result ?? m.error);
          this.waiting.delete(m.id);
          return;
        }
        this.handle(this, m);
      },
      lines: this.out,
      close: () => {
        this.closed = true;
        this.out.end();
      },
      failure: () => undefined,
    };
    return t;
  };

  respond(m: any, result: unknown) {
    this.out.push({ id: m.id, result });
  }
  notify(method: string, params: unknown) {
    this.out.push({ method, params });
  }
  /** Sends a server request and waits for the answer. */
  ask(method: string, params: unknown): Promise<any> {
    const id = `srv-${++this.n}`;
    return new Promise((resolve) => {
      this.waiting.set(id, resolve);
      this.out.push({ id, method, params });
    });
  }
  requests(method: string) {
    return this.received.filter((m) => m.method === method);
  }
}

const userAgent = 'teletype/0.173.0 (Ubuntu 26.4.0; x86_64) xterm';
const plus = { account: { type: 'chatgpt', email: 'me@example.com', planType: 'plus' }, requiresOpenaiAuth: true };

/** Answers the setup requests; turn runs the turn after turn/start. */
function setup(account: unknown, turn?: (s: AppServer) => Promise<void>) {
  return (s: AppServer, m: any) => {
    switch (m.method) {
      case 'initialize':
        return s.respond(m, { userAgent, codexHome: '/home/me/.codex', platformFamily: 'unix', platformOs: 'linux' });
      case 'account/read':
        return s.respond(m, account);
      case 'thread/start':
      case 'thread/resume':
        return s.respond(m, { thread: { id: m.params.threadId ?? 'th-1' }, model: 'gpt-5.5-codex' });
      case 'turn/start':
        s.respond(m, { turn: { id: 'tu-1', status: 'inProgress' } });
        void turn?.(s);
        return;
      case 'turn/interrupt':
        s.respond(m, {});
        s.notify('turn/completed', { threadId: m.params.threadId, turn: { id: m.params.turnId, status: 'interrupted', error: null } });
        return;
    }
  };
}

const start: Start = {
  type: 'start',
  harness: 'codex',
  prompt: 'restart nginx',
  model: 'gpt-5.5-codex',
  cwd: '/home/me',
  system: 'You are running inside TELETYPE.',
  executable: '/usr/local/bin/codex',
  mcp: { name: 'teletype', url: 'http://127.0.0.1:7340/mcp', token: 'secret' },
};

const ids = { threadId: 'th-1', turnId: 'tu-1' };
const approvalForm = {
  mode: 'form',
  message: 'Allow the tool call?',
  _meta: { codex_approval_kind: 'mcp_tool_call' },
  requestedSchema: { type: 'object', properties: { decision: { type: 'string', enum: ['accept', 'decline', 'cancel'] } } },
};

async function run(server: AppServer, first: object, decide?: (tool: string, input: unknown) => boolean | undefined) {
  const lines = new Lines();
  const rt = runtime(lines, decide);
  lines.push(first);
  await serve(lines, rt.send, { codex: codex(server.spawner) });
  return rt.sent;
}

test('a Codex turn', async () => {
  const answers: Record<string, unknown> = {};
  const server = new AppServer(
    setup(plus, async (s) => {
      s.notify('item/started', { ...ids, item: { type: 'agentMessage', id: 'm1', text: '' } });
      s.notify('item/agentMessage/delta', { ...ids, itemId: 'm1', delta: 'Checking' });
      s.notify('item/reasoning/summaryTextDelta', { ...ids, itemId: 'r1', delta: 'Plan' });
      s.notify('item/completed', { ...ids, item: { type: 'reasoning', id: 'r1', summary: ['Plan'], content: [] } });

      // A command that needs approval, and one the sandbox allows without asking.
      const c1 = { type: 'commandExecution', id: 'c1', command: 'systemctl restart nginx', cwd: '/home/me', status: 'inProgress' };
      s.notify('item/started', { ...ids, item: c1 });
      answers.c1 = await s.ask('item/commandExecution/requestApproval', { ...ids, kind: 'command', itemId: 'c1', command: c1.command, cwd: '/home/me' });
      s.notify('item/completed', { ...ids, item: { ...c1, status: 'completed', aggregatedOutput: '', exitCode: 0 } });
      s.notify('item/completed', {
        ...ids,
        item: { type: 'commandExecution', id: 'c2', command: 'cat /etc/hosts', cwd: '/home/me', status: 'completed', aggregatedOutput: '127.0.0.1 localhost', exitCode: 0 },
      });

      // An edit, which TELETYPE denies.
      const f1 = { type: 'fileChange', id: 'f1', status: 'inProgress', changes: [{ path: '/etc/nginx/nginx.conf', kind: { type: 'update' }, diff: '-a\n+b' }] };
      s.notify('item/started', { ...ids, item: f1 });
      answers.f1 = await s.ask('item/fileChange/requestApproval', { ...ids, itemId: 'f1', reason: null });
      s.notify('item/completed', { ...ids, item: { ...f1, status: 'declined' } });

      // TELETYPE's own tools need no approval; another server's do.
      answers.bridge = await s.ask('mcpServer/elicitation/request', { ...ids, serverName: 'teletype', environmentId: null, ...approvalForm });
      s.notify('item/completed', { ...ids, item: { type: 'mcpToolCall', id: 'k1', server: 'teletype', tool: 'kb_search', arguments: {}, status: 'completed', result: { content: [] } } });
      answers.github = await s.ask('mcpServer/elicitation/request', { ...ids, serverName: 'github', environmentId: null, ...approvalForm });
      s.notify('item/completed', {
        ...ids,
        item: { type: 'mcpToolCall', id: 'g1', server: 'github', tool: 'create_issue', arguments: { title: 'x' }, status: 'completed', result: { content: [{ type: 'text', text: 'opened #7' }] } },
      });
      answers.input = await s.ask('item/tool/requestUserInput', { ...ids, itemId: 'q1', questions: [], isBlocking: true, autoResolutionMs: null });

      const last = { totalTokens: 0, inputTokens: 100, cachedInputTokens: 40, cacheWriteInputTokens: 5, outputTokens: 20, reasoningOutputTokens: 4 };
      s.notify('thread/tokenUsage/updated', { ...ids, tokenUsage: { total: last, last } });
      s.notify('thread/tokenUsage/updated', { ...ids, tokenUsage: { total: last, last } });
      // Another turn's notifications are not this turn's.
      s.notify('item/agentMessage/delta', { threadId: 'th-1', turnId: 'tu-0', itemId: 'm0', delta: 'stale' });
      s.notify('item/completed', { ...ids, item: { type: 'agentMessage', id: 'm1', text: 'nginx restarted; the config edit was denied.' } });
      s.notify('turn/completed', { threadId: 'th-1', turn: { id: 'tu-1', status: 'completed', error: null } });
    }),
  );
  const sent = await run(server, start, (tool) => tool !== 'apply_patch');

  // Codex is driven the way TELETYPE needs.
  assert.equal(server.spawned!.executable, '/usr/local/bin/codex');
  assert.equal(server.requests('initialize')[0].params.capabilities.experimentalApi, true);
  assert.ok(server.received.some((m) => m.method === 'initialized'));
  assert.deepEqual(server.requests('thread/start')[0].params, {
    cwd: '/home/me',
    approvalPolicy: 'untrusted',
    sandbox: 'read-only',
    model: 'gpt-5.5-codex',
    developerInstructions: 'You are running inside TELETYPE.',
    config: {
      'mcp_servers.teletype': { url: 'http://127.0.0.1:7340/mcp', http_headers: { Authorization: 'Bearer secret' }, tool_timeout_sec: 86400 },
    },
  });
  assert.deepEqual(server.requests('turn/start')[0].params, {
    threadId: 'th-1',
    input: [{ type: 'text', text: 'restart nginx', text_elements: [] }],
  });
  assert.deepEqual(answers, {
    c1: { decision: 'accept' },
    f1: { decision: 'decline' },
    bridge: { action: 'accept', content: { decision: 'accept' }, _meta: null },
    github: { action: 'accept', content: { decision: 'accept' }, _meta: null },
    input: { answers: {} },
  });
  assert.ok(server.closed);

  const expected: HostMessage[] = [
    { type: 'ready', session: 'th-1', model: 'gpt-5.5-codex', version: '0.173.0', auth: 'ChatGPT Plus' },
    { type: 'text_delta', text: 'Checking' },
    { type: 'thinking_delta', text: 'Plan' },
    { type: 'thinking', text: 'Plan' },
    { type: 'permission', id: 'c1', tool: 'exec', input: { command: 'systemctl restart nginx', cwd: '/home/me' } },
    { type: 'tool_result', id: 'c1', text: '', is_error: false },
    {
      type: 'tool_use',
      id: 'c2',
      tool: 'exec',
      input: { command: 'cat /etc/hosts', cwd: '/home/me' },
      text: 'Codex ran this without asking: its read-only sandbox allows it.',
    },
    { type: 'tool_result', id: 'c2', text: '127.0.0.1 localhost', is_error: false },
    {
      type: 'permission',
      id: 'f1',
      tool: 'apply_patch',
      input: { changes: [{ path: '/etc/nginx/nginx.conf', kind: 'update', diff: '-a\n+b' }] },
    },
    { type: 'tool_result', id: 'f1', text: 'Declined.', is_error: true },
    { type: 'permission', id: 'elicitation-1', tool: 'mcp__github', input: { message: 'Allow the tool call?' } },
    { type: 'tool_result', id: 'elicitation-1', text: 'opened #7', is_error: false },
    { type: 'assistant', text: 'nginx restarted; the config edit was denied.' },
    {
      type: 'result',
      text: 'nginx restarted; the config edit was denied.',
      is_error: false,
      stop: 'end_turn',
      usage: { input_tokens: 120, output_tokens: 40, cache_read_tokens: 80, cache_write_tokens: 10 },
      model: 'gpt-5.5-codex',
    },
  ];
  // JSON drops the undefined reasons, as the wire would.
  assert.deepEqual(JSON.parse(JSON.stringify(sent)), expected);
});

test('a resumed thread, interrupted', async () => {
  let interrupted = false;
  const lines = new Lines();
  const rt = runtime(lines, () => undefined);
  const server = new AppServer((s, m) => {
    if (m.method === 'turn/interrupt') interrupted = true;
    setup(plus, async (srv) => {
      srv.notify('item/started', { threadId: 'th-9', turnId: 'tu-1', item: { type: 'commandExecution', id: 'c1', command: 'make deploy', status: 'inProgress' } });
      // The runtime never answers; it interrupts instead.
      void srv.ask('item/commandExecution/requestApproval', { threadId: 'th-9', turnId: 'tu-1', itemId: 'c1', command: 'make deploy' });
    })(s, m);
  });
  const watch = (m: HostMessage) => {
    rt.send(m);
    if (m.type === 'permission') setImmediate(() => lines.push({ type: 'interrupt' }));
  };
  lines.push({ ...start, resume: 'th-9' });
  await serve(lines, watch, { codex: codex(server.spawner) });

  assert.equal(server.requests('thread/resume')[0].params.threadId, 'th-9');
  assert.equal(server.requests('thread/start').length, 0);
  assert.ok(interrupted);
  assert.deepEqual(server.requests('turn/interrupt')[0].params, { threadId: 'th-9', turnId: 'tu-1' });
  // Nothing more to report: the runtime knows it interrupted.
  assert.deepEqual(rt.sent.map((m) => m.type), ['ready', 'permission']);
  assert.ok(server.closed);
});

test('Codex failures', async () => {
  const notSignedIn = "Codex isn't signed in. To sign in, run `codex login` on this node; a ChatGPT subscription works.";
  assert.deepEqual(await run(new AppServer(setup({ account: null, requiresOpenaiAuth: true })), start), [{ type: 'error', text: notSignedIn }]);

  // The turn fails with an auth error from upstream.
  const failed = new AppServer(
    setup(plus, async (s) => {
      s.notify('turn/completed', { threadId: 'th-1', turn: { id: 'tu-1', status: 'failed', error: { message: '401 Unauthorized' } } });
    }),
  );
  const sent = await run(failed, start);
  assert.deepEqual(sent.at(-1), {
    type: 'result',
    text: '401 Unauthorized. To sign in, run `codex login` on this node; a ChatGPT subscription works.',
    is_error: true,
    stop: 'error',
    usage: { input_tokens: 0, output_tokens: 0, cache_read_tokens: 0, cache_write_tokens: 0 },
    model: 'gpt-5.5-codex',
  });

  // app-server exits mid-turn.
  const exits = new AppServer(setup(plus, async (s) => s.out.end()));
  assert.deepEqual((await run(exits, start)).at(-1), { type: 'error', text: 'codex app-server exited before the turn finished' });

  // A JSON-RPC error.
  const refuses = new AppServer((s, m) => {
    if (m.method === 'thread/start') s.out.push({ id: m.id, error: { code: -32600, message: 'unknown model gpt-0' } });
    else setup(plus)(s, m);
  });
  assert.deepEqual((await run(refuses, start)).at(-1), { type: 'error', text: 'unknown model gpt-0' });
});

test('Codex sign-in status and auth', async () => {
  const saved = { ...process.env };
  process.env.OPENAI_API_KEY = 'sk-test';
  try {
    const status = async (account: unknown, auth?: string) => {
      const server = new AppServer(setup(account));
      const sent = await run(server, { type: 'status', harness: 'codex', auth });
      assert.ok(server.closed);
      assert.equal(server.spawned!.executable, 'codex');
      return { sent, env: server.spawned!.env };
    };
    const signedIn = await status(plus);
    assert.deepEqual(signedIn.sent, [{ type: 'status', signed_in: true, account: 'ChatGPT Plus', version: '0.173.0' }]);
    // The CLI's own sign-in, unless TELETYPE is told to use API keys.
    assert.equal(signedIn.env.OPENAI_API_KEY, undefined);
    assert.equal((await status(plus, 'api_key')).env.OPENAI_API_KEY, 'sk-test');

    assert.deepEqual((await status({ account: null, requiresOpenaiAuth: true })).sent, [
      {
        type: 'status',
        signed_in: false,
        version: '0.173.0',
        text: "Codex isn't signed in. To sign in, run `codex login` on this node; a ChatGPT subscription works.",
      },
    ]);
    // A provider that needs no OpenAI account (e.g. a local model).
    assert.deepEqual((await status({ account: null, requiresOpenaiAuth: false })).sent, [
      { type: 'status', signed_in: true, account: 'Codex provider', version: '0.173.0' },
    ]);
  } finally {
    process.env = saved;
  }
});

test('Codex account labels', () => {
  assert.equal(codexAccount(null), undefined);
  assert.equal(codexAccount({ type: 'chatgpt', planType: 'pro' }), 'ChatGPT Pro');
  assert.equal(codexAccount({ type: 'chatgpt', planType: 'unknown' }), 'ChatGPT');
  assert.equal(codexAccount({ type: 'apiKey' }), 'API key');
  assert.equal(codexAccount({ type: 'amazonBedrock' }), 'Amazon Bedrock');
});
