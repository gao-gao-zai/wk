import test from 'node:test';
import assert from 'node:assert/strict';
import { createStatisticsPoller, readStatisticsSnapshot, updateStatisticsSnapshot } from './statisticsPolling.js';

function deferred() {
  let resolve;
  const promise = new Promise(accept => { resolve = accept; });
  return { promise, resolve };
}

function fakeTimers() {
  const timers = new Map();
  let id = 0;
  const options = {
    delay: 10000,
    schedule: (fn, delay) => { timers.set(++id, { fn, delay }); return id; },
    unschedule: timer => timers.delete(timer),
  };
  return { options, timers, runNext() {
    const [timer, { fn }] = timers.entries().next().value;
    timers.delete(timer);
    return fn();
  } };
}

test('a slow refresh shares its single request and starts the poll interval only after it settles', async () => {
  const { options, timers, runNext } = fakeTimers();
  const response = deferred();
  const patches = [], signals = [];
  const poller = createStatisticsPoller(signal => { signals.push(signal); return response.promise; }, patch => patches.push(patch), options);

  const pending = poller.refresh();
  await Promise.resolve();
  assert.equal(poller.refresh(), pending);
  assert.equal(signals.length, 1);
  assert.equal(signals[0].aborted, false);
  assert.equal(timers.size, 0);

  response.resolve({ rows: [] });
  await pending;
  assert.equal(timers.size, 1);
  assert.equal([...timers.values()][0].delay, 10000);
  await runNext();
  assert.equal(signals.length, 2);
  assert.equal(timers.size, 1);
  poller.stop();
  assert.equal(timers.size, 0);
  assert.deepEqual(patches.map(patch => patch.loading), [true, false, true, false]);
});

test('loading and failure preserve successful rows, error, and timestamps for the selected window', async () => {
  const { options, timers, runNext } = fakeTimers();
  const last = { rows: [{ id: 'old' }] }, next = { rows: [{ id: 'new' }] };
  const fail = new Error('503');
  const scope = { api: () => {}, windowKey: '24h' };
  let current, reads = 0;
  const read = async () => {
    reads++;
    if (reads === 2) throw fail;
    return reads === 1 ? last : next;
  };
  const poller = createStatisticsPoller(read, patch => { current = updateStatisticsSnapshot(current, scope, patch); }, options);
  const snapshot = () => readStatisticsSnapshot(current, scope);

  await poller.refresh();
  const successfulAt = snapshot().updatedAt;
  const pending = runNext();
  await Promise.resolve();
  assert.equal(snapshot().data, last);
  assert.equal(snapshot().loading, true);
  await pending;
  assert.equal(snapshot().data, last);
  assert.equal(snapshot().updatedAt, successfulAt);
  assert.equal(snapshot().error, fail);
  assert.equal(snapshot().loading, false);
  assert.equal([...timers.values()][0].delay, 10000);

  const retry = runNext();
  await Promise.resolve();
  assert.equal(snapshot().error, fail);
  await retry;
  assert.equal(snapshot().data, next);
  assert.equal(snapshot().error, null);
  poller.stop();
});

test('a window change aborts its old query and ignores a response delivered after cancellation', async () => {
  const { options, timers } = fakeTimers();
  const response = deferred();
  const session = new AbortController();
  const oldScope = { api: () => {}, windowKey: '24h', sessionSignal: session.signal };
  const newScope = { ...oldScope, windowKey: '1h' };
  let signal, current;
  const old = { rows: [{ id: 'old' }] }, fresh = { rows: [{ id: 'fresh' }] };
  const receive = scope => patch => { current = updateStatisticsSnapshot(current, scope, patch); };
  const oldPoller = createStatisticsPoller(active => { signal = active; return response.promise; }, receive(oldScope), options);
  const newPoller = createStatisticsPoller(async () => fresh, receive(newScope), options);

  const pending = oldPoller.refresh();
  await Promise.resolve();
  oldPoller.stop();
  assert.equal(signal.aborted, true);
  assert.equal(readStatisticsSnapshot(current, newScope), null);
  await newPoller.refresh();
  response.resolve(old);
  await pending;
  assert.equal(readStatisticsSnapshot(current, newScope).data, fresh);
  assert.equal(readStatisticsSnapshot(current, oldScope).data, undefined);
  assert.equal(readStatisticsSnapshot(current, { ...newScope, api: () => {} }), null);
  session.abort();
  assert.equal(readStatisticsSnapshot(current, newScope), null);
  newPoller.stop();
  assert.equal(timers.size, 0);
});
