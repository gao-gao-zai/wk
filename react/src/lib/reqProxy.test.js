import test from 'node:test';
import assert from 'node:assert/strict';
import { proxyAccountSummary, proxyRulesDraft, proxySharingPreview } from './reqProxy.js';

test('provider counts keep independent values and stable labels without guessing old responses', () => {
  assert.equal(proxyAccountSummary({ raccoon: 2, workbuddy: 3, codearts: 3 }), 'WorkBuddy 3 · CodeArts 3 · Raccoon 2');
  assert.equal(proxyAccountSummary({ codearts: 0, workbuddy: 1, future: 2 }), 'WorkBuddy 1 · future 2');
  assert.equal(proxyAccountSummary({}), '无');
  assert.equal(proxyAccountSummary({ workbuddy: 0 }), '无');
  assert.equal(proxyAccountSummary(undefined), '');
  assert.equal(proxyAccountSummary(null), '');
  assert.equal(proxyAccountSummary([]), '');
});

test('rule edits retain hidden runtime budgets and normalize the quota switch', () => {
  const current = { slot_budget_rpm: 83, separate_provider_counts: true, future_rule: { enabled: true }, region_rules: { extra: ['US'], cn: ['HK'] } };
  const enabled = proxyRulesDraft({ accounts_per_node: 3, separate_provider_counts: true, region_cn: ' HK, JP, ', ttfb_interval_seconds: 0 }, current);
  assert.equal(enabled.slot_budget_rpm, 83);
  assert.deepEqual(enabled.future_rule, { enabled: true });
  assert.equal(enabled.separate_provider_counts, true);
  assert.equal(enabled.accounts_per_node, 3);
  assert.equal(enabled.ttfb_interval_seconds, 0);
  assert.deepEqual(enabled.region_rules, { extra: ['US'], cn: ['HK', 'JP'], global: [] });
  const disabled = proxyRulesDraft({ accounts_per_node: 0, separate_provider_counts: false }, current);
  assert.equal(disabled.separate_provider_counts, false);
  assert.equal(disabled.accounts_per_node, 0);
  assert.equal(proxyRulesDraft({}).separate_provider_counts, false);
  assert.deepEqual(current.region_rules, { extra: ['US'], cn: ['HK'] });
  assert.equal(current.separate_provider_counts, true);
});

test('preview shows average provider density per physical node and supports legacy totals', () => {
  assert.equal(proxySharingPreview({ shared_per_node: { cn: 6 }, shared_per_node_by_provider: { codearts: { cn: 3 }, workbuddy: { cn: 3, global: 0 } } }),
    'WorkBuddy cn 区约 3 账号/节点；WorkBuddy global 区约 0 账号/节点；CodeArts cn 区约 3 账号/节点');
  assert.equal(proxySharingPreview({ shared_per_node: { cn: 6 } }), 'cn 区约 6 账号/节点');
  assert.equal(proxySharingPreview({ shared_per_node_by_provider: {}, shared_per_node: { cn: 2 } }), 'cn 区约 2 账号/节点');
  assert.equal(proxySharingPreview({}), '暂无绑定');
  assert.equal(proxySharingPreview({ shared_per_node_by_provider: null, shared_per_node: null }), '暂无绑定');
});
