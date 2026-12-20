// Manual refresh joins the current request. Only schedule a new poll after it settles.
export function createStatisticsPoller(read, receive, { delay, schedule = setTimeout, unschedule = clearTimeout }) {
  const controller = new AbortController();
  const { signal } = controller;
  let timer, pending;

  function refresh() {
    if (signal.aborted || pending) return pending;
    unschedule(timer);
    pending = Promise.resolve()
      .then(() => {
        if (signal.aborted) return;
        receive({ loading: true });
        return read(signal);
      })
      .then(data => {
        if (!signal.aborted) receive({ data, loading: false, error: null, updatedAt: Date.now() });
      }, error => {
        if (!signal.aborted) receive({ loading: false, error });
      })
      .finally(() => {
        pending = null;
        if (!signal.aborted) timer = schedule(refresh, delay);
      });
    return pending;
  }

  return {
    refresh,
    stop() {
      controller.abort();
      unschedule(timer);
    },
  };
}

export function updateStatisticsSnapshot(current, scope, patch) {
  const windows = current && current.api === scope.api && current.sessionSignal === scope.sessionSignal ? current.windows : {};
  const { windowKey } = scope;
  return { api: scope.api, sessionSignal: scope.sessionSignal, windows: {
    ...windows, [windowKey]: { ...windows[windowKey], ...patch },
  } };
}

export function readStatisticsSnapshot(current, scope) {
  if (!current || scope.sessionSignal?.aborted || current.api !== scope.api || current.sessionSignal !== scope.sessionSignal) return null;
  return current.windows[scope.windowKey] ?? null;
}
