import test from 'node:test';
import assert from 'node:assert/strict';
import { cycleEndLabel, modelCyclesPath } from './modelCycles.js';

test('cycle history passes exact account and model filters and server pagination', () => {
  const url = new URL(modelCyclesPath({ view: 'history', accountUID: 'uid&plus+', model: 'scope/model-1', page: 3, pageSize: 100 }), 'https://console.example');
  assert.equal(url.pathname, '/admin/model-cycles');
  assert.deepEqual(Object.fromEntries(url.searchParams), {
    view: 'history', page: '3', page_size: '100', account_uid: 'uid&plus+', model: 'scope/model-1',
  });
});

test('model-wide 6004 comparisons leave the account unrestricted', () => {
  const url = new URL(modelCyclesPath({ view: 'limits', model: 'model-1', page: 1, pageSize: 50 }), 'https://console.example');
  assert.equal(url.searchParams.get('view'), 'limits');
  assert.equal(url.searchParams.get('model'), 'model-1');
  assert.equal(url.searchParams.has('account_uid'), false);
});

test('cycle end labels distinguish unknown, estimated and reported boundaries', () => {
  assert.equal(cycleEndLabel({ ends_at: 0, reset_at: 0 }), '');
  assert.equal(cycleEndLabel({ ends_at: 100, reset_at: 0 }), '预计结束');
  assert.equal(cycleEndLabel({ ends_at: 100, reset_at: 100 }), '上游重置');
});

test('only comparisons can restrict samples to first hit per cycle', () => {
  for (const view of ['current', 'history', 'limits']) {
    const path = modelCyclesPath({ view, firstOnly: true, page: 1, pageSize: 25 });
    assert.equal(path.includes('first_only=1'), view === 'limits');
  }
});
