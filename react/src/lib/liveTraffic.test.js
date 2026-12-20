import test from 'node:test';
import assert from 'node:assert/strict';
import { createApiClient } from './apiClient.js';
import { createAdminSession } from './adminSession.js';
import { readLiveTraffic, updateLiveTraffic } from './liveTraffic.js';
import { createLiveTrafficConnection } from './liveTrafficStream.js';

const point = (at, rpm = 1) => ({ at, rpm });
const tick = () => new Promise(resolve => setImmediate(resolve));
const settleStream = chunks => new Response(new ReadableStream({
  start(controller) {
    for (const chunk of chunks) controller.enqueue(chunk);
    controller.close();
  },
}), { headers: { 'Content-Type': 'text/event-stream; charset=utf-8' } });

function testClock() {
  const pending = new Map();
  return {
    random: () => 0.5,
    schedule(callback, delay) {
      const id = Symbol();
      pending.set(id, { callback, delay });
      return id;
    },
    unschedule(id) { pending.delete(id); },
    run(delay) {
      const match = [...pending].find(([, timer]) => timer.delay === delay);
      assert.ok(match, `missing timer at ${delay}ms`);
      const [id, timer] = match;
      pending.delete(id);
      timer.callback();
    },
    delays() { return [...pending.values()].map(timer => timer.delay); },
  };
}

test('point history merges by second and drops samples outside a 3600-second interval', () => {
  const scope = { api: {}, windowKey: '1h' };
  const old = updateLiveTraffic(null, scope, {
    payload: { point: point(4000), history: [point(400), point(401), point(4000, 4), point(3999)] },
  });
  assert.deepEqual(old.points, [point(401), point(3999), point(4000)]);
  const next = updateLiveTraffic(old, scope, {
    payload: { point: point(4001), history: [point(4000, 6), point(4003), point(4000.5), null, point(4001, 2)] },
  });
  assert.deepEqual(next.points, [point(3999), point(4000, 6), point(4001)]);
  const backfilled = updateLiveTraffic(next, scope, { payload: { point: point(3998) } });
  assert.deepEqual(backfilled.points.map(value => value.at), [3998, 3999, 4000, 4001]);
  assert.equal(backfilled.updatedAt, 4001);
  const continuous = Array.from({ length: 3600 }, (_, i) => point(5000 + i));
  const filled = updateLiveTraffic(backfilled, scope, { payload: { point: continuous.at(-1), history: continuous } });
  const appended = updateLiveTraffic(filled, scope, { payload: { point: point(8600) } });
  assert.equal(appended.points.length, 3600);
  assert.equal(appended.points[0].at, 5001);
  assert.equal(appended.updatedAt, 8600);
});

test('snapshot deltas replace or add rows, refresh all averages, and retain absent history', () => {
  const scope = { api: {}, windowKey: '5m' };
  const row = (dimension, id, requests, concurrency_seconds) => ({ dimension, id, requests, concurrency_seconds });
  const snapshot = { effective_since: 100, until: 160, partial: true,
    rows: [row('account', 'alpha', 2, 6), row('account', 'beta', 1, 3), row('total', 'all', 4, 10)] };
  const initial = updateLiveTraffic(null, scope, { payload: { point: point(160), snapshot } });
  const unavailable = updateLiveTraffic(initial, scope, { payload: { point: point(161), error: '历史汇总暂不可用' } });
  const unchanged = updateLiveTraffic(unavailable, scope, { payload: { point: point(162) } });
  assert.equal(unchanged.snapshot, snapshot);
  assert.equal(readLiveTraffic(unchanged, scope, true).error, '历史汇总暂不可用');
  const hidden = updateLiveTraffic(unchanged, scope, { status: 'offline', connectionError: null });
  assert.equal(readLiveTraffic(hidden, scope, true).error, null);
  const resumed = updateLiveTraffic(hidden, scope, { status: 'connecting', connectionError: null });
  assert.equal(readLiveTraffic(resumed, scope, true).error, '历史汇总暂不可用');

  const delta = { effective_since: 100, until: 220, partial: false,
    rows: [row('account', 'beta', 4, 12), row('proxy', 'foo', 3, 9)] };
  const recovered = updateLiveTraffic(unchanged, scope, { payload: { point: point(220), delta } });
  assert.equal(readLiveTraffic(recovered, scope, true).error, null);
  assert.equal(recovered.snapshot.partial, false);
  assert.equal(recovered.snapshot.until, 220);
  assert.deepEqual(recovered.snapshot.rows.map(row => [row.id, row.avg_rpm, row.avg_concurrency]), [
    ['beta', 2, 0.1], ['alpha', 1, 0.05], ['foo', 1.5, 0.075], ['all', 2, 10 / 120],
  ]);
  const emptyDelta = updateLiveTraffic(recovered, scope, {
    payload: { point: point(221), delta: { until: 221, effective_since: 221, rows: [] } },
  });
  assert.equal(emptyDelta.snapshot.rows[0].avg_rpm, 240);
  const replacement = { ...snapshot, rows: [row('total', 'all', 1, 3)] };
  assert.equal(updateLiveTraffic(emptyDelta, scope, { payload: { point: point(222), snapshot: replacement } }).snapshot, replacement);
  assert.equal(updateLiveTraffic(null, scope, { payload: { point: point(220), delta } }).snapshot, null);
});

test('switching windows keeps only the same-session site trend and locking hides all data', () => {
  const session = new AbortController();
  const scope = { api: {}, windowKey: '24h', sessionSignal: session.signal };
  const state = updateLiveTraffic(null, scope, {
    payload: { point: point(4000), snapshot: { rows: [] } }, status: 'live',
  });
  const anotherWindow = { ...scope, windowKey: '1m' };
  const next = readLiveTraffic(state, anotherWindow, true);
  assert.deepEqual(next.points, [point(4000)]);
  assert.equal(next.status, 'connecting');
  assert.equal(next.snapshot, null);
  assert.deepEqual(readLiveTraffic(state, { ...scope, api: {} }, true).points, []);
  assert.deepEqual(readLiveTraffic(state, { ...scope, sessionSignal: new AbortController().signal }, true).points, []);
  assert.deepEqual(readLiveTraffic(state, scope, false).points, []);
  session.abort();
  assert.deepEqual(readLiveTraffic(state, scope, true), {
    points: [], status: 'offline', updatedAt: null, snapshot: null, error: null,
  });
});

test('stream uses a fixed authenticated GET and inherits abort and 401 locking', async () => {
  let call, locked = 0;
  const session = createAdminSession('fixture', {
    fetchRequest: async (path, options) => {
      call = { path, ...options };
      return new Response('unauthorized', { status: 401 });
    },
    onUnauthorized() { locked++; session.dispose(); },
  });
  const controller = new AbortController();
  await assert.rejects(session.api.openTrafficStream('24h&key=other', { signal: controller.signal }),
    error => error.status === 401);
  assert.equal(call.path, '/admin/traffic/live?window=24h%26key%3Dother');
  assert.equal(call.method, 'GET');
  assert.equal(call.headers.Authorization, 'Bearer fixture');
  assert.equal(call.headers.Accept, 'text/event-stream');
  assert.equal(call.redirect, 'error');
  assert.equal(call.cache, 'no-store');
  assert.equal(call.signal.aborted, true);
  assert.equal(locked, 1);
  await assert.rejects(session.api.openTrafficStream('24h'), { name: 'AbortError' });
});

test('SSE parses split UTF-8, comment heartbeats, multiple data lines and mixed newlines', async () => {
  const text = '\uFEFF: connected\r\n\r\ndata: broken\n\n'
    + 'id: 1\rdata: {"point": {"at": 101},\r\ndata: "error":"历史汇总失败"}\r\n\r\n'
    + ': heartbeat\r\ndata: {"point":{"at":102}}\n\n'
    + 'data: {"point":{"at":103}}\n';
  const chunks = Array.from(new TextEncoder().encode(text), byte => Uint8Array.of(byte));
  const updates = [], clock = testClock();
  const connection = createLiveTrafficConnection(async () => settleStream(chunks), patch => updates.push(patch), clock);
  connection.setVisible(true);
  await tick();
  assert.deepEqual(updates.map(patch => patch.status || patch.payload.point.at), ['connecting', 'live', 102, 'reconnecting']);
  assert.equal(updates[1].payload.error, '历史汇总失败');
  assert.deepEqual(clock.delays(), [1000]);
  connection.stop();
  assert.deepEqual(clock.delays(), []);
});

test('reconnects after a stalled request with backoff and stops retrying against a legacy endpoint', async () => {
  let calls = 0;
  const clock = testClock(), updates = [];
  const api = createApiClient({}, async (_path, { signal }) => {
    calls++;
    if (calls === 1) return new Promise((_, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true }));
    if (calls === 2) return new Response('unavailable', { status: 503 });
    return new Response('not found', { status: 404 });
  });
  const connection = createLiveTrafficConnection(signal => api.openTrafficStream('24h', { signal }), patch => updates.push(patch), clock);
  connection.setVisible(true);
  assert.equal(calls, 1);
  clock.run(40000);
  await tick();
  assert.equal(updates.at(-1).status, 'reconnecting');
  assert.match(updates.at(-1).connectionError, /超时/);

  clock.run(1000);
  await tick();
  assert.equal(calls, 2);
  clock.run(2000);
  await tick();
  assert.equal(calls, 3);
  assert.equal(updates.at(-1).status, 'offline');
  assert.deepEqual(clock.delays(), []);
  connection.setVisible(false);
  assert.equal(updates.at(-1).connectionError, null);
  connection.setVisible(true);
  assert.equal(updates.at(-1).status, 'offline');
  assert.equal(calls, 3);
  connection.stop();
});

test('visibility changes abort the old stream before starting a new call and discard its late response', async () => {
  const clock = testClock(), updates = [], requests = [];
  const connection = createLiveTrafficConnection(signal => new Promise(resolve => requests.push({ resolve, signal })),
    patch => updates.push(patch), clock);
  connection.setVisible(false);
  assert.deepEqual(requests, []);
  connection.setVisible(true);
  assert.equal(requests.length, 1);
  connection.setVisible(false);
  assert.equal(requests[0].signal.aborted, true);
  assert.deepEqual(clock.delays(), []);
  connection.setVisible(true);
  assert.equal(requests.length, 1);
  requests[0].resolve(settleStream([new TextEncoder().encode('data: {"point":{"at":999}}\n\n')]));
  await tick();
  assert.equal(requests.length, 2);
  assert.ok(updates.every(patch => !patch.payload));
  connection.stop();
  assert.equal(requests[1].signal.aborted, true);
  assert.deepEqual(clock.delays(), []);
  requests[1].resolve(settleStream([]));
  await tick();
  assert.equal(requests.length, 2);
  assert.deepEqual(clock.delays(), []);
});

test('only a valid point starts live status and refreshes the idle deadline', async () => {
  const clock = testClock(), updates = [];
  const encoder = new TextEncoder();
  let writer;
  const connection = createLiveTrafficConnection(async () => new Response(new ReadableStream({
    start(controller) { writer = controller; },
  }), { headers: { 'Content-Type': 'text/event-stream' } }), patch => updates.push(patch), clock);
  connection.setVisible(true);
  await tick();
  writer.enqueue(encoder.encode(': heartbeat\n\ndata: {"point":null}\n\n'));
  await tick();
  assert.deepEqual(clock.delays(), [40000]);
  writer.enqueue(encoder.encode('data: {"point":{"at":1},"delta":{"rows":[]}}\n\n'));
  await tick();
  assert.equal(updates.at(-1).status, 'live');
  assert.equal(updates.at(-1).payload.delta, null);
  assert.deepEqual(clock.delays(), [15000]);
  clock.run(15000);
  await tick();
  assert.equal(updates.at(-1).status, 'reconnecting');
  assert.deepEqual(clock.delays(), [1000]);
  connection.stop();
});
