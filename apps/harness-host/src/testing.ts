// Helpers shared by the tests.
import type { HostMessage } from './protocol.ts';

/** A stream of lines fed in as a test goes. */
export class Lines implements AsyncIterable<string> {
  private queue: string[] = [];
  private wake?: () => void;
  private ended = false;
  push(m: object) {
    this.queue.push(JSON.stringify(m));
    this.wake?.();
  }
  end() {
    this.ended = true;
    this.wake?.();
  }
  async *[Symbol.asyncIterator]() {
    for (;;) {
      const next = this.queue.shift();
      if (next !== undefined) {
        yield next;
        continue;
      }
      if (this.ended) return;
      await new Promise<void>((r) => (this.wake = r));
    }
  }
}

/** Collects what the host sends; answers permission requests with decide. */
export function runtime(lines: Lines, decide: (tool: string, input: unknown) => boolean | undefined = () => true) {
  const sent: HostMessage[] = [];
  const send = (m: HostMessage) => {
    sent.push(m);
    if (m.type === 'permission') {
      const allow = decide(m.tool, m.input);
      if (allow !== undefined) {
        setImmediate(() => lines.push({ type: 'decision', id: m.id, allow, message: allow ? undefined : 'no' }));
      }
    }
  };
  return { sent, send };
}
