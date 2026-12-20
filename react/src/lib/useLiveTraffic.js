import { useEffect, useMemo, useState } from 'react';
import { readLiveTraffic, updateLiveTraffic } from './liveTraffic.js';
import { createLiveTrafficConnection } from './liveTrafficStream.js';

export function useLiveTraffic(api, windowKey, enabled, sessionSignal) {
  const [state, setState] = useState(null);
  const scope = useMemo(() => ({ api, windowKey, sessionSignal }), [api, windowKey, sessionSignal]);

  useEffect(() => {
    if (!enabled || sessionSignal?.aborted) return;
    const connection = createLiveTrafficConnection(
      signal => api.openTrafficStream(windowKey, { signal }),
      patch => setState(current => updateLiveTraffic(current, scope, patch)),
    );
    const onVisibility = () => connection.setVisible(!document.hidden);
    const onAbort = () => {
      connection.stop();
      setState(current => current?.scope.sessionSignal === sessionSignal ? null : current);
    };
    document.addEventListener('visibilitychange', onVisibility);
    sessionSignal?.addEventListener('abort', onAbort, { once: true });
    onVisibility();
    return () => {
      document.removeEventListener('visibilitychange', onVisibility);
      sessionSignal?.removeEventListener('abort', onAbort);
      connection.stop();
    };
  }, [scope, api, windowKey, enabled, sessionSignal]);

  return readLiveTraffic(state, scope, enabled);
}
