import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { createStatisticsPoller, readStatisticsSnapshot, updateStatisticsSnapshot } from './statisticsPolling.js';

export function useStatisticsRefresh(api, windowKey, enabled, sessionSignal, read, delay, onSuccess) {
  const [snapshot, setSnapshot] = useState(null);
  const active = useRef(null);
  const scope = useMemo(() => ({ api, windowKey, sessionSignal }), [api, windowKey, sessionSignal]);

  useEffect(() => {
    if (!sessionSignal) return;
    const clear = () => setSnapshot(null);
    sessionSignal.addEventListener('abort', clear, { once: true });
    return () => sessionSignal.removeEventListener('abort', clear);
  }, [sessionSignal]);

  useEffect(() => {
    if (!enabled || sessionSignal?.aborted) return;
    const poller = createStatisticsPoller(signal => read(api, windowKey, signal), patch => {
      setSnapshot(current => updateStatisticsSnapshot(current, scope, patch));
      if (Object.hasOwn(patch, 'data')) onSuccess?.(patch.data);
    }, { delay });
    active.current = { scope, poller };
    const stop = () => {
      poller.stop();
      if (active.current?.poller === poller) active.current = null;
    };
    sessionSignal?.addEventListener('abort', stop, { once: true });
    void poller.refresh();
    return () => {
      sessionSignal?.removeEventListener('abort', stop);
      stop();
    };
  }, [api, windowKey, enabled, sessionSignal, read, delay, onSuccess, scope]);

  const refresh = useCallback(() => {
    if (enabled && active.current?.scope === scope) return active.current.poller.refresh();
  }, [enabled, scope]);
  const visible = enabled && !sessionSignal?.aborted;
  const cached = readStatisticsSnapshot(snapshot, scope);
  return { data: null, loading: visible, error: null, updatedAt: null, ...(visible ? cached : null), cachedData: cached?.data, refresh };
}
