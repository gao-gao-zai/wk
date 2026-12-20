import React from 'react';
import { Alert, Button, Card, Empty, Select, Space, Statistic, Table, Tag, Typography } from 'antd';
import TrafficStatistics from './TrafficStatistics';
import RequestSummaryNotice from '../components/RequestSummaryNotice';
import { dashboardView } from '../lib/dashboardState.js';
const { Text, Paragraph } = Typography;
const fmt = value => Number(value || 0).toLocaleString();
const fmtCredits = value => Number(value || 0).toFixed(4);
function Sparkline({ values, color = '#356ae6', ariaLabel = '趋势图' }) {
  if (!values.length) return <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="等待采样" />;
  const width = 220;
  const height = 52;
  const min = Math.min(...values);
  const max = Math.max(...values);
  const span = max - min || 1;
  const points = values.map((value, index) => {
    const x = values.length === 1 ? width / 2 : (index / (values.length - 1)) * width;
    const y = height - ((value - min) / span) * (height - 8) - 4;
    return `${x.toFixed(1)},${y.toFixed(1)}`;
  }).join(' ');
  return <svg className="sparkline" viewBox={`0 0 ${width} ${height}`} role="img" aria-label={ariaLabel}><polyline fill="none" stroke={color} strokeWidth="3" strokeLinecap="round" strokeLinejoin="round" points={points} /></svg>;
}

export default function DashboardPage({ api, data, dashboard, dashboardWindow, setDashboardWindow, onOpenRequests, sessionSignal }) {
  const { requestLogs, dashboardSummary, dashboardScope, dashboardError, dashboardLoading, dashboardUntil, metricSamples } = dashboard;
  const { summaryForWindow, windowStats, windowLabel, windowSamples, dashboardLogs, statCards } = dashboardView({ dashboardScope, dashboardWindow, dashboardSummary, metricSamples, requestLogs, data });
  const requestColumns = [
    { title: '时间', dataIndex: 'created_at', render: value => value ? new Date(value * 1000).toLocaleString() : '-' },
    { title: '端点', dataIndex: 'route', render: value => <Text code>{value || '-'}</Text> },
    { title: '模型', dataIndex: 'model', render: value => <Text strong>{value || '-'}</Text> },
    { title: '模式', render: (_, record) => <Tag color={record.passthrough ? 'purple' : 'blue'}>{record.passthrough ? '透传' : record.mode === 'stream' ? '流式' : record.mode === 'sync' ? '同步' : record.mode || '-'}</Tag> },
    { title: '状态', dataIndex: 'status', render: value => <Tag color={value >= 200 && value < 300 ? 'green' : 'red'}>{value || '-'}</Tag> },
    { title: '输入', dataIndex: 'input_tokens', render: fmt },
    { title: '输出', dataIndex: 'output_tokens', render: fmt },
    { title: '总量', dataIndex: 'total_tokens', render: fmt },
    { title: '请求上限', dataIndex: 'requested_output_tokens', render: value => value ? fmt(value) : '-' },
    {
      title: '积分消耗',
      render: (_, record) => (
        <Space direction="vertical" size={0}>
          <Text>{record.credit_source && record.credit_source !== 'unknown' ? fmtCredits(record.credits_consumed) : '-'}</Text>
          <Text type="secondary">{{ upstream: '上游', estimated: '估算', unknown: '未知' }[record.credit_source] || '未知'}</Text>
        </Space>
      ),
    },
    { title: '首 token', dataIndex: 'ttfb_millis', render: value => value ? `${value}ms` : '-' },
    { title: '耗时', dataIndex: 'latency_millis', render: value => value ? `${(value / 1000).toFixed(2)}s` : '-' },
    { title: '账号', dataIndex: 'account_uid', render: value => value ? <Text code>{value.slice(0, 12)}</Text> : '-' },
    { title: '版本', dataIndex: 'account_region', render: value => <Tag color={value === 'global' ? 'gold' : value === 'cn' ? 'blue' : 'default'}>{value === 'global' ? '海外版' : value === 'cn' ? '国内版' : '未知'}</Tag> },
    {
      title: '错误',
      render: (_, record) => record.error_code || record.error_message
        ? <Text type="danger" title={record.error_message || record.error_code}>{record.error_code || 'error'}</Text>
        : '-',
    },
  ];


  return (
              <>
                {/* 时间窗选择：指标卡与最近请求都按这个窗口统计，默认 24 小时。 */}
                <div style={{ display: 'flex', justifyContent: 'flex-end', marginBottom: 12 }}>
                  <Space>
                    <Text type="secondary">统计时间窗</Text>
                    <Select
                      value={dashboardWindow}
                      onChange={setDashboardWindow}
                      style={{ width: 130 }}
                      options={[
                        { value: '1h', label: '近 1 小时' },
                        { value: '6h', label: '近 6 小时' },
                        { value: '24h', label: '近 24 小时' },
                        { value: '7d', label: '近 7 天' },
                        { value: '30d', label: '近 30 天' },
                      ]}
                    />
                  </Space>
                </div>
                {dashboardScope === dashboardWindow && dashboardError && (
                  <Alert type={summaryForWindow ? 'warning' : 'error'} showIcon
                    message={summaryForWindow ? '该窗口统计更新失败，已保留上次成功结果' : '该窗口统计暂不可用'}
                    description={dashboardError} style={{ marginBottom: 12 }} />
                )}
                {(dashboardLoading || (dashboardScope === dashboardWindow && dashboardUntil)) && (
                  <Paragraph type="secondary">{dashboardLoading ? '正在更新统计… ' : ''}{dashboardScope === dashboardWindow && dashboardUntil ? `统计截至 ${new Date(dashboardUntil * 1000).toLocaleString()}` : ''}</Paragraph>
                )}
                <RequestSummaryNotice summary={summaryForWindow} />
                <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit,minmax(170px,1fr))', gap: 16, marginBottom: 20 }}>
                  {statCards.map(([label, value, color, formatter]) => <Card key={label}><Statistic title={label} value={value == null ? '-' : formatter ? formatter(value) : fmt(value)} valueStyle={{ color }} /></Card>)}
                </div>
                <TrafficStatistics api={api} windowKey={dashboardWindow} sessionSignal={sessionSignal} />
                <Card className="trend-card" title="历史窗口趋势" style={{ marginTop: 20 }} extra={<Text type="secondary">该窗口最近 {windowSamples.length} 次刷新</Text>}>
                  <div className="trend-grid">
                    <div className="trend-layout">
                      <div>
                        <Text type="secondary">缓存命中率</Text>
                        <div className="trend-value">{windowStats ? `${windowStats.cacheRate.toFixed(1)}%` : '-'}{windowLabel}</div>
                        <Text type="secondary">缓存读取 token / 输入 token</Text>
                      </div>
                      <Sparkline values={windowStats ? windowSamples.map(sample => sample.cacheRate) : []} ariaLabel="缓存命中率趋势" />
                    </div>
                    <div className="trend-layout">
                      <div>
                        <Text type="secondary">平均首 token</Text>
                        <div className="trend-value">{windowStats?.avgTtfb ? `${(windowStats.avgTtfb / 1000).toFixed(2)}s` : '-'}{windowLabel}</div>
                        <Text type="secondary">已记录首 token 的请求</Text>
                      </div>
                      <Sparkline values={windowStats ? windowSamples.filter(sample => sample.avgTTFB != null).map(sample => sample.avgTTFB) : []} color="#12a594" ariaLabel="平均首 token 趋势" />
                    </div>
                  </div>
                </Card>
                <Card
                  title="最近请求"
                  extra={(
                    <Space>
                      <Text type="secondary">{dashboardLogs.length} 条</Text>
                      <Button size="small" type="link" onClick={onOpenRequests}>查看全部与筛选</Button>
                    </Space>
                  )}
                  style={{ marginTop: 20 }}
                >
                  <Table rowKey="id" columns={requestColumns} dataSource={dashboardLogs} pagination={{ pageSize: 10 }} scroll={{ x: 1480 }} locale={{ emptyText: '暂无请求记录' }} />
                </Card>
              </>

  );
}
