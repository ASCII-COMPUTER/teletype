import { errorText } from './exec.ts';
import type { Decision, Harness, HostMessage, PermissionRequest, RuntimeMessage } from './protocol.ts';

function parse(line: string): RuntimeMessage | undefined {
  try {
    return JSON.parse(line) as RuntimeMessage;
  } catch {
    return undefined;
  }
}

/**
 * Serves one turn or one status check: reads the first line, runs the harness, and
 * routes permission requests and decisions between it and the runtime. It returns
 * when the work is done.
 */
export async function serve(
  lines: AsyncIterable<string>,
  send: (m: HostMessage) => void,
  harnesses: Record<string, Harness>,
): Promise<void> {
  const it = lines[Symbol.asyncIterator]();
  const first = await it.next();
  if (first.done) return;
  const start = parse(first.value);
  if (start?.type !== 'start' && start?.type !== 'status') {
    send({ type: 'error', text: 'harness-host: the first line must be a start or status message' });
    return;
  }
  const harness = harnesses[start.harness];
  if (!harness) {
    send({ type: 'error', text: `harness-host: unknown harness "${start.harness}"` });
    return;
  }
  if (start.type === 'status') {
    try {
      send({ type: 'status', ...(await harness.status(start)) });
    } catch (e) {
      send({ type: 'status', signed_in: false, text: errorText(e) });
    }
    return;
  }

  const abort = new AbortController();
  const waiting = new Map<string, (d: Decision) => void>();
  const refuse = (id: string): Decision => ({ type: 'decision', id, allow: false, message: 'The turn was interrupted.' });
  abort.signal.addEventListener('abort', () => {
    for (const [id, resolve] of waiting) resolve(refuse(id));
    waiting.clear();
  });

  // The rest of the input is decisions and interrupts.
  void (async () => {
    for (;;) {
      const r = await it.next();
      if (r.done) break;
      const m = parse(r.value);
      if (m?.type === 'decision') {
        const resolve = waiting.get(m.id);
        waiting.delete(m.id);
        resolve?.(m);
      } else if (m?.type === 'interrupt') {
        abort.abort();
      }
    }
    abort.abort(); // the runtime went away
  })();

  const permission = (req: PermissionRequest): Promise<Decision> =>
    new Promise((resolve) => {
      if (abort.signal.aborted) {
        resolve(refuse(req.id));
        return;
      }
      waiting.set(req.id, resolve);
      send({ type: 'permission', id: req.id, tool: req.tool, input: req.input ?? {} });
    });

  try {
    await harness.turn({ start, send, permission, signal: abort.signal });
  } catch (e) {
    if (!abort.signal.aborted) send({ type: 'error', text: errorText(e) });
  }
}
