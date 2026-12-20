import assert from 'node:assert/strict';
import { test } from 'node:test';
import { buildLiveSeries, findLivePoint, liveScale, liveValue, liveWindow } from './liveCharts.js';

test('bounds the chart by the latest sample, even if the clock has advanced past it', () => {
  const points = [{ at: 1 }, { at: 39 }, { at: 40 }, { at: 83 }, { at: 100 }];
  assert.deepEqual(liveWindow(points, 60), { startAt: 40, endAt: 100, samples: points.slice(2) });
  assert.deepEqual(liveWindow([], 60), { startAt: null, endAt: null, samples: [] });
  assert.equal(findLivePoint(points, 83), points[3]);
  assert.equal(findLivePoint(points, 82), null);
});

test('retains extrema in order and splits the line at absent seconds and null values', () => {
  const samples = [4, 1, 9, 6, null, 2, 3].map((value, at) => ({ at, rpm: value }));
  samples.push({ at: 10, rpm: 0 });
  const result = buildLiveSeries(samples, 'rpm', 0, 100, 1);
  assert.equal(result.max, 9);
  assert.deepEqual(result.segments.map(segment => segment.map(point => point.at)), [[0, 1, 2, 3], [5, 6], [10]]);
});

test('distinguishes zero, all-unknown credit costs, and missing rate samples', () => {
  assert.equal(liveValue({ cache_rate: null }, 'cache_rate'), null);
  assert.equal(liveValue({ cache_rate: 0 }, 'cache_rate'), 0);
  assert.equal(liveValue({ success_rate: 0 }, 'failure_rate'), 100);
  assert.equal(liveValue({ success_rate: 75.5 }, 'failure_rate'), 24.5);
  assert.equal(liveValue({ success_rate: null }, 'failure_rate'), null);
  assert.equal(liveValue({ credits_consumed: 0, completed: 2, credit_unknown_requests: 2 }, 'credits_consumed'), null);
  assert.equal(liveValue({ credits_consumed: 0, completed: 2, credit_unknown_requests: 1 }, 'credits_consumed'), 0);
  assert.equal(liveValue({ credits_consumed: 0, completed: 0, credit_unknown_requests: 0 }, 'credits_consumed'), 0);
});

test('keeps percentage and count ticks legible and accommodates small credit totals', () => {
  assert.deepEqual(liveScale(72.4, 'percent'), [100, 75, 50, 25, 0]);
  assert.deepEqual(liveScale(1, 'integer'), [4, 3, 2, 1, 0]);
  assert.deepEqual(liveScale(9, 'integer'), [12, 9, 6, 3, 0]);
  assert.deepEqual(liveScale(null, 'integer'), []);
  const ticks = liveScale(0.00014, 'credits');
  assert.ok(ticks[0] >= 0.00014);
  assert.ok(ticks[1] > ticks[2]);
});

