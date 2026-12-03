// The line protocol between the TELETYPE runtime and harness-host: one JSON object
// per line, over the host's stdin (runtime to host) and stdout (host to runtime).
// The Go side is apps/runtime/internal/harness; keep the two in step.

/**
 * How a harness CLI signs in. "login" (the default) uses the CLI's own sign-in, such as
 * a Claude or ChatGPT subscription: API-key variables in the environment are hidden
 * from it, since they would win. "api_key" passes them through.
 */
export type Auth = 'login' | 'api_key';

/** Begins a turn. A process serves one turn, or one status check. */
export interface Start {
  type: 'start';
  harness: string;
  prompt: string;
  /** The harness's model; empty for its default. */
  model?: string;
  cwd: string;
  /** The harness's own session (Claude Code session, Codex thread) to continue. */
  resume?: string;
  /** Instructions added to the harness's own. */
  system?: string;
  /** The harness CLI to drive (the user's own install). */
  executable?: string;
  auth?: Auth;
  /** TELETYPE's MCP bridge: knowledge base, memory and delegation. */
  mcp?: { name: string; url: string; token: string };
  disallowed_tools?: string[];
}

/** Asks whether a harness is installed and signed in. Nothing is sent to a model. */
export interface StatusRequest {
  type: 'status';
  harness: string;
  executable?: string;
  auth?: Auth;
}

/** Answers a permission request. */
export interface Decision {
  type: 'decision';
  id: string;
  allow: boolean;
  /** Why a call was denied, for the harness's model. */
  message?: string;
}

export interface Interrupt {
  type: 'interrupt';
}

export type RuntimeMessage = Start | StatusRequest | Decision | Interrupt;

export interface Usage {
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
}

/** A harness's sign-in state. */
export interface Status {
  signed_in: boolean;
  /** What it's signed in with, e.g. "Claude Max" or "ChatGPT Plus". */
  account?: string;
  version?: string;
  /** Why it isn't usable, and what to do about it. */
  text?: string;
}

/**
 * What the host sends. Every tool call the harness would ask about waits for a decision
 * on a permission request; tool_use reports one it made without asking.
 */
export type HostMessage =
  | { type: 'ready'; session: string; model: string; version: string; auth?: string }
  | { type: 'text_delta' | 'thinking_delta' | 'assistant' | 'thinking'; text: string }
  | { type: 'permission'; id: string; tool: string; input: unknown }
  | { type: 'tool_use'; id: string; tool: string; input: unknown; text: string }
  | { type: 'tool_result'; id: string; text: string; is_error: boolean }
  | { type: 'result'; text: string; is_error: boolean; stop: string; usage?: Usage; cost_usd?: number; model?: string }
  | ({ type: 'status' } & Status)
  | { type: 'error'; text: string };

/** A tool call the harness wants to make. */
export interface PermissionRequest {
  id: string;
  tool: string;
  input: unknown;
}

/** One turn, as an adapter sees it. */
export interface Turn {
  start: Start;
  send(m: HostMessage): void;
  /** Asks the runtime whether a tool call may run. */
  permission(req: PermissionRequest): Promise<Decision>;
  /** Aborted when the runtime interrupts the turn. */
  signal: AbortSignal;
}

/** Drives one harness. */
export interface Harness {
  /** Runs a turn. It sends a result (or throws) when the turn ends. */
  turn(t: Turn): Promise<void>;
  status(req: StatusRequest): Promise<Status>;
}
