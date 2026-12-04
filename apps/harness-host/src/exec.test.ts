import assert from 'node:assert/strict';
import { win32 } from 'node:path';
import { test } from 'node:test';
import { cliEnv, resolveCommand, withSignInHint } from './exec.ts';

test('npm .cmd shims resolve to what they run', () => {
  const dir = win32.join('C:', 'Users', 'me', 'AppData', 'Roaming', 'npm');
  const shim = (body: string) => () => body;
  // npm's shim for a JavaScript CLI.
  const js = resolveCommand(
    win32.join(dir, 'codex.cmd'),
    shim('@ECHO off\r\nGOTO start\r\n:find_dp0\r\nSET dp0=%~dp0\r\nEXIT /b\r\n:start\r\nSETLOCAL\r\nCALL :find_dp0\r\n"%_prog%"  "%dp0%\\node_modules\\@openai\\codex\\bin\\codex.js" %*\r\n'),
  );
  assert.equal(js.command, process.execPath);
  assert.deepEqual(js.args, [win32.join(dir, 'node_modules', '@openai', 'codex', 'bin', 'codex.js')]);
  assert.equal(js.script, js.args[0]);
  // One for a native binary.
  const exe = resolveCommand(win32.join(dir, 'claude.cmd'), shim('"%dp0%\\node_modules\\@anthropic-ai\\claude-code\\bin\\claude.exe"   %*\r\n'));
  assert.deepEqual(exe, { command: win32.join(dir, 'node_modules', '@anthropic-ai', 'claude-code', 'bin', 'claude.exe'), args: [] });
  // Anything else runs as it is.
  assert.deepEqual(resolveCommand('/usr/local/bin/codex'), { command: '/usr/local/bin/codex', args: [] });
  assert.throws(() => resolveCommand(win32.join(dir, 'odd.cmd'), shim('@echo hi')), /set harness_clis/);
});

test('CLI environments', () => {
  const base = {
    PATH: '/usr/bin',
    ANTHROPIC_API_KEY: 'a',
    ANTHROPIC_AUTH_TOKEN: 'b',
    OPENAI_API_KEY: 'c',
    CODEX_API_KEY: 'd',
    CLAUDECODE: '1',
    CLAUDE_CODE_SESSION_ID: 'parent',
  };
  assert.deepEqual(cliEnv('claude-code', undefined, base), { PATH: '/usr/bin', OPENAI_API_KEY: 'c', CODEX_API_KEY: 'd' });
  assert.deepEqual(cliEnv('codex', 'login', base), { PATH: '/usr/bin', ANTHROPIC_API_KEY: 'a', ANTHROPIC_AUTH_TOKEN: 'b' });
  assert.deepEqual(cliEnv('codex', 'api_key', base), {
    PATH: '/usr/bin',
    ANTHROPIC_API_KEY: 'a',
    ANTHROPIC_AUTH_TOKEN: 'b',
    OPENAI_API_KEY: 'c',
    CODEX_API_KEY: 'd',
  });
});

test('sign-in hints', () => {
  assert.equal(withSignInHint('Not logged in.', 'run x'), 'Not logged in. To sign in, run x.');
  assert.equal(withSignInHint('disk full', 'run x'), 'disk full');
  assert.equal(withSignInHint('Not logged in. To sign in, run x.', 'run x'), 'Not logged in. To sign in, run x.');
});
