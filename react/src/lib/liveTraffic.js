const HISTORY_SECONDS = 3600;
const FIRST_STATE = {
  points: [], status: 'connecting', updatedAt: null, snapshot: null,
  connectionError: null, historyError: null,
};
const OFFLINE = { points: FIRST_STATE.points, status: 'offline', updatedAt: null, snapshot: null, error: null };

export const validTrafficPoint = point => Number.isSafeInteger(point?.at) && point.at > 0;

function mergePoints(points, point, history) {
  if (!history?.length && (!points.length || point.at > points.at(-1).at)) {
    const cutoff = point.at - HISTORY_SECONDS + 1;
    let start = 0;
    while (start < points.length && points[start].at < cutoff) start++;
    const next = points.slice(start);
    next.push(point);
    return next;
  }

  const cutoff = Math.max(point.at, points.at(-1)?.at ?? point.at) - HISTORY_SECONDS + 1;
  const byTime = new Map();
  for (const value of points) if (value.at >= cutoff) byTime.set(value.at, value);
  for (const value of history || []) {
    if (validTrafficPoint(value) && value.at >= cutoff && value.at <= point.at) byTime.set(value.at, value);
  }
  if (point.at >= cutoff) byTime.set(point.at, point);
  return [...byTime.values()].sort((a, b) => a.at - b.at);
}

const rowKey = row => `${row.dimension}\u0000${row.id}`;
const compareText = (a, b) => a === b ? 0 : a < b ? -1 : 1;
const compareRows = (a, b) => compareText(a.dimension, b.dimension)
  || b.requests - a.requests || compareText(a.id, b.id);

function applyDelta(snapshot, delta) {
  if (!snapshot || !Array.isArray(delta?.rows)
      || !Number.isSafeInteger(delta.until) || !Number.isSafeInteger(delta.effective_since)) return null;

  let rows = snapshot.rows;
  if (delta.rows.length) {
    const byKey = new Map(rows.map(row => [rowKey(row), row]));
    for (const row of delta.rows) byKey.set(rowKey(row), row);
    rows = [...byKey.values()].sort(compareRows);
  }
  const seconds = Math.max(delta.until - delta.effective_since, 1);
  return {
    ...snapshot,
    ...delta,
    rows: rows.map(row => ({
      ...row,
      avg_rpm: row.requests * 60 / seconds,
      avg_concurrency: row.concurrency_seconds / seconds,
    })),
  };
}

function liveStateForScope(current, scope) {
  if (current?.scope === scope) return current;
  if (current && current.scope.api === scope.api && current.scope.sessionSignal === scope.sessionSignal) {
    return { ...FIRST_STATE, points: current.points, updatedAt: current.updatedAt };
  }
  return FIRST_STATE;
}

export function updateLiveTraffic(current, scope, { payload, ...patch }) {
  const previous = liveStateForScope(current, scope);
  if (!validTrafficPoint(payload?.point)) return { ...previous, ...patch, scope };

  const { point, history, snapshot, delta, error } = payload;
  const points = mergePoints(previous.points, point, Array.isArray(history) ? history : null);
  const historyUpdate = Array.isArray(snapshot?.rows) ? snapshot : applyDelta(previous.snapshot, delta);
  return {
    ...previous,
    ...patch,
    scope,
    points,
    updatedAt: points.at(-1).at,
    snapshot: historyUpdate || previous.snapshot,
    historyError: typeof error === 'string' && error.trim() ? error : historyUpdate ? null : previous.historyError,
  };
}

export function readLiveTraffic(current, scope, enabled) {
  if (!enabled || scope.sessionSignal?.aborted) return OFFLINE;
  const { points, status, updatedAt, snapshot, connectionError, historyError } = liveStateForScope(current, scope);
  const error = status === 'offline' ? connectionError : connectionError || historyError;
  return { points, status, updatedAt, snapshot, error };
}
