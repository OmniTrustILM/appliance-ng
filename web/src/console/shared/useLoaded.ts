import { useCallback, useEffect, useState } from 'react';
import { attempt, unreachable } from '../../setup/failure';

type Loaded<T> = { data?: T; error?: { message: string } };

/**
 * Loads one resource when the page opens and again on `reload`; `load` must be a stable function.
 * `settled` counts the reads that ended, failed ones included; `readAt` is when the data was last read.
 */
export function useLoaded<T>(load: () => Promise<Loaded<T>>) {
  const [reads, setReads] = useState(0);
  const [data, setData] = useState<T>();
  const [readAt, setReadAt] = useState(0);
  const [error, setError] = useState<string>();
  const [settled, setSettled] = useState(0);

  useEffect(() => {
    let active = true;
    void attempt(load).then((result) => {
      if (!active) return;
      if (result?.data) {
        setData(result.data);
        setReadAt(Date.now());
        setError(undefined);
      } else {
        setError(result?.error?.message ?? unreachable);
      }
      setSettled((count) => count + 1);
    });
    return () => {
      active = false;
    };
  }, [load, reads]);

  const reload = useCallback(() => setReads((count) => count + 1), []);
  return { data, error, reload, settled, readAt };
}
