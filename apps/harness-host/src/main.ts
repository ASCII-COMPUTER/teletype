#!/usr/bin/env node
// harness-host: the TELETYPE runtime starts this once per turn of a session on an
// external harness (or once per sign-in check), and talks to it in JSON lines (see
// protocol.ts).
import { createInterface } from 'node:readline';
import { claudeCode } from './claude.ts';
import { codex } from './codex.ts';
import { serve } from './host.ts';
import type { HostMessage } from './protocol.ts';

const send = (m: HostMessage) => {
  process.stdout.write(JSON.stringify(m) + '\n');
};
const lines = createInterface({ input: process.stdin, crlfDelay: Infinity });
await serve(lines, send, { 'claude-code': claudeCode(), codex: codex() });
// Exit once everything is written, even if the harness left handles open.
process.stdout.write('', () => process.exit(0));
