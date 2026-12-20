import { buildRequestQuery, hasRequestSummary, statisticsFromSummary } from './requestStatistics.js';
import { loadDashboardData } from './dashboardLoad.js';
import { summarizeWorkBuddyCredits } from './workBuddyCredits.js';

export async function readDashboardSnapshot(api, windowKey, signal, { requestsOnly = true } = {}) {
  const { query, until } = buildRequestQuery({ windowKey }, { limit: 200 });
  const path = `/requests?${query}`;
  const [, , requests] = requestsOnly ? [null, null, await api(path, { signal })] : await loadDashboardData(api, path, signal);
  const summary = requests?.summary;
  const requestLogs = requests?.data || [];
  if (!hasRequestSummary(summary)) {
    if (requests?.summaryError) throw requests.summaryError;
    const error = new Error('当前服务未提供该窗口的汇总，统计暂不可用。');
    error.requestLogs = requestLogs;
    throw error;
  }
  const { cacheRate, avgTtfb } = statisticsFromSummary(summary);
  return {
    dashboardSummary: summary, requestLogs, dashboardUntil: until,
    sample: { at: Date.now(), cacheRate, cacheScope: windowKey, avgTTFB: avgTtfb > 0 ? avgTtfb : null },
  };
}

export function dashboardView({ dashboardScope, dashboardWindow, dashboardSummary, metricSamples = [], requestLogs = [], data = {} }) {
  const summaryForWindow = dashboardScope === dashboardWindow ? dashboardSummary : null;
  const windowStats = statisticsFromSummary(summaryForWindow);
  const windowLabel = { '1h': '（近 1 小时）', '6h': '（近 6 小时）', '24h': '（近 24 小时）', '7d': '（近 7 天）', '30d': '（近 30 天）' }[dashboardWindow] || '';
  const source = summaryForWindow || {};
  const balance = summarizeWorkBuddyCredits(data.accounts);
  const balanceTitle = balance.unknown
    ? `WorkBuddy 已知剩余积分（${balance.unknown} 个账号未知）`
    : 'WorkBuddy 剩余积分';
  const statCards = [
    ['请求总数' + windowLabel, source.requests, '#7aa2ff'], ['成功请求', source.successes, '#52c41a'], ['失败请求', source.failures, '#ff7875'],
    ['输入 token', source.input_tokens, '#69c0ff'], ['输出 token', source.output_tokens, '#b37feb'], ['总 token', source.total_tokens, '#9254de'],
    ['缓存读取', source.cache_read_tokens, '#36cfc9'], ['未命中 / 创建输入', source.cache_write_tokens, '#13c2c2'], ['工具调用', source.tool_calls, '#ffc53d'],
    ['已知积分消耗', windowStats?.credits, '#fa8c16', value => Number(value || 0).toFixed(4)],
    [balanceTitle, balance.points, '#1677ff', value => Number(value).toFixed(4)],
  ];
  return { summaryForWindow, windowStats, windowLabel, windowSamples: metricSamples.filter(sample => sample.cacheScope === dashboardWindow),
    dashboardLogs: dashboardScope === dashboardWindow ? requestLogs : [], statCards };
}
