import assert from 'node:assert/strict';
import test from 'node:test';
import { dashboardView } from './dashboardState.js';

test('dashboard distinguishes missing balances, known zero and partial WorkBuddy credit', () => {
  const card = accounts => dashboardView({ data: { accounts } }).statCards.find(([label]) => label.startsWith('WorkBuddy'));
  const pending = { credit_updated_at: 1000, unknown_charges: 1, credits: 300 };
  const known = { credit_updated_at: 1000, credits: 12, effective_credits: 10.25 };
  assert.equal(card(undefined)[1], null);
  assert.equal(card([pending])[1], null);
  assert.equal(card([pending, { ...known, effective_credits: 0 }])[1], 0);
  const [title, value] = card([known, pending, { provider: 'raccoon', credits: 1 }]);
  assert.match(title, /1 个账号未知/);
  assert.equal(value, 10.25);
});
