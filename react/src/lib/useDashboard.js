import { useCallback, useEffect, useState } from 'react';
import { readDashboardSnapshot } from './dashboardState.js';
import { useStatisticsRefresh } from './useStatisticsRefresh.js';

export function useDashboard(api, windowKey, enabled, sessionSignal) {
  const [samples, setSamples] = useState([]);
  useEffect(() => {
    const clear = () => setSamples([]);
    sessionSignal?.addEventListener('abort', clear, { once: true });
    return () => sessionSignal?.removeEventListener('abort', clear);
  }, [sessionSignal]);
  const appendSample = useCallback(({ sample }) => {
    setSamples(current => [...current, { ...sample, api, sessionSignal }].slice(-24));
  }, [api, sessionSignal]);
  const { data, error, loading, refresh } = useStatisticsRefresh(api, windowKey, enabled, sessionSignal, readDashboardSnapshot, 30000, appendSample);
  return {
    requestLogs: data?.requestLogs ?? error?.requestLogs ?? [],
    dashboardSummary: data?.dashboardSummary ?? null,
    dashboardError: error ? error.message || '统计加载失败，请刷新重试。' : null,
    dashboardScope: windowKey,
    dashboardUntil: data?.dashboardUntil ?? null,
    dashboardLoading: loading,
    metricSamples: enabled && !sessionSignal?.aborted
      ? samples.filter(sample => sample.api === api && sample.sessionSignal === sessionSignal) : [],
    refresh,
  };
}
