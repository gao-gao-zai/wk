const providerLabels = Object.freeze({ __proto__: null, workbuddy: 'WorkBuddy', codearts: 'CodeArts', raccoon: 'Raccoon' });
const providerOrder = ['workbuddy', 'codearts', 'raccoon'];
const isRecord = value => value !== null && typeof value === 'object' && !Array.isArray(value);
const validCount = value => Number.isSafeInteger(value) && value >= 0;
const providerLabel = provider => Object.hasOwn(providerLabels, provider) ? providerLabels[provider] : provider;
const sortedProviders = value => Object.keys(value).sort((a, b) => {
  const rank = provider => providerOrder.includes(provider) ? providerOrder.indexOf(provider) : providerOrder.length;
  return rank(a) - rank(b) || a.localeCompare(b);
});

// Missing fields are old responses, so do not invent a provider breakdown.
export function proxyAccountSummary(counts) {
  if (!isRecord(counts)) return '';
  const entries = sortedProviders(counts).filter(provider => validCount(counts[provider]) && counts[provider] > 0);
  return entries.map(provider => providerLabel(provider) + ' ' + counts[provider]).join(' · ') || '无';
}

// PUT replaces Rules in the backend. Preserve fields without form controls,
// including slot_budget_rpm and future additions, when editing this page.
export function proxyRulesDraft(values, current = {}) {
  const split = value => (value || '').split(',').map(item => item.trim()).filter(Boolean);
  return {
    ...current,
    include_keywords: split(values.include_keywords),
    exclude_keywords: split(values.exclude_keywords),
    max_latency_ms: Number(values.max_latency_ms || 0),
    latency_source: values.latency_source === 'ttfb' ? 'ttfb' : 'connect',
    accounts_per_node: Number(values.accounts_per_node || 0),
    separate_provider_counts: values.separate_provider_counts === true,
    region_rules: {
      ...current?.region_rules,
      cn: split(values.region_cn),
      global: split(values.region_global),
    },
    ttfb_group: values.ttfb_group || '',
    ttfb_interval_seconds: Number(values.ttfb_interval_seconds ?? 60),
    ttfb_concurrency: Number(values.ttfb_concurrency ?? 1),
    ttfb_timeout_seconds: Number(values.ttfb_timeout_seconds ?? 60),
    ttfb_model: (values.ttfb_model || '').trim(),
  };
}

export function proxySharingPreview(preview) {
  const byProvider = preview?.shared_per_node_by_provider;
  if (isRecord(byProvider)) {
    const entries = sortedProviders(byProvider).flatMap(provider => {
      const regions = byProvider[provider];
      if (!isRecord(regions)) return [];
      return Object.entries(regions).filter(([, count]) => validCount(count))
        .map(([region, count]) => providerLabel(provider) + ' ' + region + ' 区约 ' + count + ' 账号/节点');
    });
    if (entries.length) return entries.join('；');
  }
  if (!isRecord(preview?.shared_per_node)) return '暂无绑定';
  return Object.entries(preview.shared_per_node).filter(([, count]) => validCount(count))
    .map(([region, count]) => region + ' 区约 ' + count + ' 账号/节点').join('；') || '暂无绑定';
}
