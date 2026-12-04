import { readFileSync } from 'node:fs';
import { win32 } from 'node:path';
import type { Auth } from './protocol.ts';

/** How to start a CLI without a shell: a program, and arguments before the CLI's own. */
export interface Command {
  command: string;
  args: string[];
  /** The JavaScript file the CLI is, if it's one (run with node). */
  script?: string;
}

/**
 * Resolves a CLI path for spawning. npm installs on Windows are .cmd shims, which Node
 * won't spawn without a shell (and the Agent SDK won't at all), so find the binary or
 * script the shim runs instead.
 */
export function resolveCommand(path: string, read: (p: string) => string = (p) => readFileSync(p, 'utf8')): Command {
  if (!/\.(cmd|bat)$/i.test(path)) return { command: path, args: [] };
  // npm's shims run e.g. "%dp0%\node_modules\@openai\codex\bin\codex.js" %*
  const targets = [...read(path).matchAll(/"%~?dp0%?\\([^"]+?\.(?:js|cjs|mjs|exe))"/gi)];
  const target = targets.at(-1)?.[1];
  if (!target) throw new Error(`can't tell what ${path} runs; set harness_clis to the CLI's binary or script`);
  // Shims only exist on Windows, so resolve with Windows paths wherever this runs (tests).
  const full = win32.resolve(win32.dirname(path), target);
  if (full.toLowerCase().endsWith('.exe')) return { command: full, args: [] };
  return { command: process.execPath, args: [full], script: full };
}

// Variables that make each CLI use an API key instead of its own sign-in.
const apiKeyVars: Record<string, string[]> = {
  'claude-code': ['ANTHROPIC_API_KEY', 'ANTHROPIC_AUTH_TOKEN'],
  codex: ['OPENAI_API_KEY', 'CODEX_API_KEY'],
};

// Set when TELETYPE itself runs inside a Claude Code session; they'd confuse the child.
const parentSession = ['CLAUDECODE', 'CLAUDE_CODE_SESSION_ID', 'CLAUDE_CODE_ENTRYPOINT', 'CLAUDE_CODE_SSE_PORT'];

/** The environment for a harness's CLI. */
export function cliEnv(harness: string, auth: Auth | undefined, base: NodeJS.ProcessEnv = process.env): Record<string, string> {
  const env: Record<string, string> = {};
  for (const [k, v] of Object.entries(base)) if (v !== undefined) env[k] = v;
  for (const k of parentSession) delete env[k];
  if (auth !== 'api_key') for (const k of apiKeyVars[harness] ?? []) delete env[k];
  return env;
}

export function errorText(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}

// Words in an error that suggest the CLI isn't signed in.
const signInTrouble = /\b(401|unauthori[sz]ed|not (?:logged|signed) in|log ?in|auth(?:entication)?|credentials?|api key|oauth|token expired)\b/i;

/** Adds how to sign in to an error that looks like a sign-in problem. */
export function withSignInHint(text: string, hint: string): string {
  if (!signInTrouble.test(text) || text.includes(hint)) return text;
  return `${text.replace(/[.\s]+$/, '')}. To sign in, ${hint}.`;
}

export function capitalize(s: string): string {
  return s ? s[0]!.toUpperCase() + s.slice(1) : s;
}

/** Rejects if p takes longer than ms. */
export function withTimeout<T>(p: Promise<T>, ms: number, what: string): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  const timeout = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error(`${what} took longer than ${Math.round(ms / 1000)}s`)), ms);
  });
  return Promise.race([p, timeout]).finally(() => clearTimeout(timer));
}
