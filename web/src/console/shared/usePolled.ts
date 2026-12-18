import { useEffect, useState } from 'react';
import { attempt, unreachable } from '../../setup/failure';

/** How long a read may take before it counts as failed, so that a connection that hangs does not stop the polling. */
const readTimeoutMs = 10000;

/**
 * Reads a resource now and again after each interval; the last good data stays while a read fails.
 * `read` must be a stable function. readAt is when the last read ended.
 */
export function usePolled<T>(read: (signal: AbortSignal) => Promise<{ data?: T }>, intervalMs: number) {
  const [data, setData] = useState<T>();
  const [error, setError] = useState<string>();
  const [readAt, setReadAt] = useState(Date.now);

  useEffect(() => {
    let active = true;
    let timer: ReturnType<typeof setTimeout> | undefined;
    async function poll() {
      const controller = new AbortController();
      const timeout = setTimeout(() => controller.abort(), readTimeoutMs);
      const result = await attempt(() => read(controller.signal));
      clearTimeout(timeout);
      if (!active) return;
      setData((last) => result?.data ?? last);
      setError(result?.data ? undefined : unreachable);
      setReadAt(Date.now());
      timer = setTimeout(poll, intervalMs);
    }
    void poll();
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [read, intervalMs]);

  return { data, error, readAt };
}
