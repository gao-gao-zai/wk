import { test } from 'node:test';
import assert from 'node:assert/strict';
import { summarizeWorkBuddyCredits } from './workBuddyCredits.js';

const snapshot = { credit_updated_at: 1780000000, credits: 12, effective_credits: 9.5 };

test('partial balances sum only known WorkBuddy accounts and exclude unresolved charges', () => {
  const accounts = [
    { ...snapshot, provider: 'workbuddy', balance_known: true },
    { ...snapshot, provider: 'workbuddy', balance_known: false },
    { ...snapshot, provider: 'workbuddy', unknown_charges: 2 },
    { provider: 'workbuddy', credits: 0, effective_credits: 0 },
    { ...snapshot, provider: 'raccoon' },
    { ...snapshot, provider: 'codearts' },
  ];
  assert.deepEqual(summarizeWorkBuddyCredits(accounts), { points: 9.5, known: 1, unknown: 3, total: 4 });
});

test('the status payload can have pending charges without a balance_known flag', () => {
  assert.deepEqual(summarizeWorkBuddyCredits([
    { ...snapshot, unknown_charges: 1 },
    { ...snapshot, effective_credits: 0 },
  ]), { points: 0, known: 1, unknown: 1, total: 2 });
});

test('an empty pool, an unavailable pool and an entirely unknown pool stay distinct', () => {
  assert.deepEqual(summarizeWorkBuddyCredits([]), { points: 0, known: 0, unknown: 0, total: 0 });
  assert.deepEqual(summarizeWorkBuddyCredits(undefined), { points: null, known: 0, unknown: null, total: null });
  assert.deepEqual(summarizeWorkBuddyCredits([
    { ...snapshot, credit_updated_at: 0 },
    { ...snapshot, effective_credits: null },
    { ...snapshot, effective_credits: '9.5' },
    { credit_updated_at: snapshot.credit_updated_at },
  ]), { points: null, known: 0, unknown: 4, total: 4 });
});

test('an older known snapshot can supply credits when the effective balance field is absent', () => {
  assert.deepEqual(summarizeWorkBuddyCredits([
    { credit_updated_at: snapshot.credit_updated_at, credits: 5 },
    { ...snapshot, disabled: true },
  ]), { points: 14.5, known: 2, unknown: 0, total: 2 });
});
