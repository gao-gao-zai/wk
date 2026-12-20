import React, { useEffect, useMemo, useState } from 'react';
import { Alert, Button, Card, Checkbox, Empty, Select, Table, Tabs, Typography } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { createLatestQuery } from '../lib/consoleState';
import { cycleEndLabel, modelCyclesPath } from '../lib/modelCycles';
import './modelCycles.css';
import ModelForecast from './ModelForecast';

const { Text } = Typography;
const tabs = [
  { key: 'current', label: '当前周期' },
  { key: 'forecast', label: '余量预测' },
  { key: 'limits', label: '6004 对照' },
  { key: 'history', label: '周期历史' },
];
const integerFormat = new Intl.NumberFormat();
const creditFormat = new Intl.NumberFormat(undefined, { maximumFractionDigits: 4 });
const timeFormat = new Intl.DateTimeFormat('zh-CN', {
  year: 'numeric', month: '2-digit', day: '2-digit',
  hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
});
const numberText = (value, format = integerFormat) => Number.isFinite(value) ? format.format(value) : '—';
const timeText = value => value > 0 ? timeFormat.format(value * 1000) : '—';

function CycleTime({ row }) {
  return <div className="model-cycle-lines">
    <span>起点 {timeText(row.started_at)}</span>
    <Text type="secondary">{cycleEndLabel(row) || '结束'} {timeText(row.ends_at)}</Text>
  </div>;
}

function LimitCount({ row }) {
  return <div className="model-cycle-lines">
    <span>{numberText(row.limit_count)}{row.limit_count > 0 && ' 次'}</span>
    {row.first_limit_at > 0 && <Text type="secondary">{row.first_limit_at === row.last_limit_at ? '' : '首次 '}{timeText(row.first_limit_at)}</Text>}
    {row.last_limit_at > 0 && row.last_limit_at !== row.first_limit_at && <Text type="secondary">最近 {timeText(row.last_limit_at)}</Text>}
  </div>;
}

export default function ModelCycles({ api, accounts = [], initialAccountUID = '' }) {
  const [view, setView] = useState('current');
  const [firstOnly, setFirstOnly] = useState(true);
  const [accountUID, setAccountUID] = useState(initialAccountUID);
  const [accountSearch, setAccountSearch] = useState('');
  const [model, setModel] = useState('');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(50);
  const [revision, setRevision] = useState(0);
  const [request, setRequest] = useState(null);
  const [observedModels, setObservedModels] = useState([]);
  const loader = useMemo(() => createLatestQuery(state => {
    if (state.data) setObservedModels(state.data.models);
    setRequest(state);
  }), []);

  const path = modelCyclesPath({ view, accountUID, model, page, pageSize, firstOnly });
  const queryKey = `${path}:${revision}`;
  useEffect(() => {
    if (view === 'forecast') return;
    void loader.load(queryKey, async signal => {
      const body = await api(path, { signal, cache: 'no-store' });
      if (!Array.isArray(body?.items) || !Array.isArray(body?.models) || !Number.isInteger(body?.total)) {
        throw new Error('周期用量响应格式异常');
      }
      return body;
    });
    return () => loader.cancel();
  }, [api, loader, path, queryKey, view]);

  const result = request?.key === queryKey ? request : null;
  const data = result?.data;
  const loading = !result || result.loading;
  useEffect(() => {
    if (!data) return;
    const lastPage = Math.max(1, Math.ceil(data.total / pageSize));
    if (page > lastPage) setPage(lastPage);
  }, [data, page, pageSize]);

  const items = data?.items || [];
  const names = new Map(accounts.filter(account => account.uid).map(account => [account.uid, account.label || account.nickname || account.uid]));
  const accountOptions = [...new Set([...names.keys(), ...items.map(row => row.account_uid), accountUID].filter(Boolean))]
    .map(value => {
      const name = names.get(value);
      return { value, label: name && name !== value ? `${name} · ${value}` : value };
    });
  const enteredUID = accountSearch.trim();
  if (enteredUID && !accountOptions.some(option => option.value === enteredUID)) {
    accountOptions.unshift({ value: enteredUID, label: `按 UID 筛选 ${enteredUID}` });
  }
  const modelOptions = [...new Set([...observedModels, model].filter(Boolean))].sort()
    .map(value => ({ value, label: value }));

  const changeAccount = value => { setAccountUID(value || ''); setAccountSearch(''); setPage(1); };
  const showComparison = value => {
    changeAccount('');
    setModel(value);
    setView('limits');
  };
  const isLimits = view === 'limits';
  const columns = [
    { title: '账号', key: 'account', width: 174, render: (_, row) => {
      const name = names.get(row.account_uid);
      return <div className="model-cycle-lines model-cycle-id">
        {name && name !== row.account_uid && <Text strong>{name}</Text>}
        <Text type={name && name !== row.account_uid ? 'secondary' : undefined} copyable>{row.account_uid}</Text>
      </div>;
    } },
    { title: '模型', key: 'model', width: 170, render: (_, row) => <div className="model-cycle-lines model-cycle-id">
      <Text>{row.model}</Text>
      {(!isLimits || accountUID || model !== row.model) && <Button className="model-cycle-compare" type="link" size="small"
        aria-label={`跨账号对照 ${row.model} 的 6004 触发`} onClick={() => showComparison(row.model)}>同模型对照</Button>}
    </div> },
    isLimits
      ? { title: '6004 触发时间', dataIndex: 'observed_at', width: 180, render: (at, row) => <div className="model-cycle-lines">
        <span>{timeText(at)}</span>
        <Text type="secondary">本周期第 {row.limit_count} 次</Text>
        <Text type="secondary">起点 {timeText(row.started_at)}</Text>
      </div> }
      : { title: '周期起止', key: 'cycle', width: 200, render: (_, row) => <CycleTime row={row} /> },
    isLimits
      ? { title: '上游重置时间', dataIndex: 'reset_at', width: 170, render: timeText }
      : { title: '6004 触发', key: 'limits', width: 172, render: (_, row) => <LimitCount row={row} /> },
    { title: '请求数', dataIndex: 'requests', key: 'requests', width: 80, align: 'right', render: value => numberText(value) },
    { title: 'Token', key: 'tokens', width: 145, render: (_, row) => <div className="model-cycle-lines">
      <strong>{numberText(row.total_tokens)}</strong>
      <Text type="secondary">缓存读取 {numberText(row.cache_read_tokens)}</Text>
      <Text type="secondary">输出 {numberText(row.output_tokens)}</Text>
    </div> },
    { title: '积分消耗', key: 'credits', width: 130, render: (_, row) => <div className="model-cycle-lines">
      <strong>上游 {numberText(row.credits_upstream, creditFormat)}</strong>
      <Text type="secondary">估算 {numberText(row.credits_estimated, creditFormat)}</Text>
      {row.unknown_requests > 0 && <Text type="warning">积分未知 {numberText(row.unknown_requests)} 笔</Text>}
    </div> },
  ];

  return <Card className="model-cycle-card">
    <Tabs activeKey={view} items={tabs} onChange={key => { setView(key); setPage(1); }} />
    {view === 'forecast' ? <ModelForecast api={api} /> : <>
    <div className="model-cycle-filters">
      <label htmlFor="model-cycle-account">账号
        <Select id="model-cycle-account" showSearch allowClear placeholder="全部账号"
          value={accountUID || undefined} options={accountOptions} searchValue={accountSearch}
          onSearch={setAccountSearch} onBlur={() => setAccountSearch('')}
          optionFilterProp="label" onChange={changeAccount} />
      </label>
      <label htmlFor="model-cycle-model">模型
        <Select id="model-cycle-model" showSearch allowClear placeholder="全部模型"
          value={model || undefined} options={modelOptions} optionFilterProp="label"
          onChange={value => { setModel(value || ''); setPage(1); }} />
      </label>
      <Button icon={<ReloadOutlined />} loading={loading} onClick={() => setRevision(value => value + 1)}>刷新用量</Button>
      {isLimits && <Checkbox checked={firstOnly} onChange={e => { setFirstOnly(e.target.checked); setPage(1); }}>每周期只看首次触发</Checkbox>}
      {isLimits && accountUID && <Button onClick={() => changeAccount('')}>对照全部账号</Button>}
    </div>
    <div className="model-cycle-notes">
      {isLimits
        ? <Text type="secondary">每行记录一次 6004 触发前已入账的用量，后续对账不会改写快照。起点为首次观测，可能缺少早期用量。重置时间为 — 表示上游未提供可信时间。</Text>
        : <Text type="secondary">{view === 'history' ? '仅显示已结束的观测周期。' : '显示仍在进行的观测周期。'} 请求完成时入账。用量从功能上线时开始采集，观测周期可能只覆盖实际周期的一部分。未收到上游重置时间时，按首条观测后 24 小时预计结束。</Text>}
      <Text type="secondary">仅 WorkBuddy，记录保留 90 天。{data?.now > 0 && `读取于 ${timeText(data.now)}。`}</Text>
    </div>
    {result?.error && <Alert type="error" showIcon message="周期用量读取失败，请刷新重试。" />}
    <Table size="small" loading={loading}
      rowKey="tableKey" columns={columns.map(col => ({ ...col, onCell: () => ({ 'data-label': col.title }) }))}
      scroll={{ x: columns.reduce((width, col) => width + col.width, 0) }}
      dataSource={items.map((row, index) => ({ ...row, tableKey: `${page}-${index}` }))}
      pagination={data ? {
        current: page, pageSize, total: data.total, showSizeChanger: true, pageSizeOptions: [25, 50, 100],
        showTotal: total => `共 ${numberText(total)} 条`,
        onChange: (next, size) => { setPage(size === pageSize ? next : 1); setPageSize(size); },
      } : false}
      locale={{ emptyText: loading ? '正在加载…' : <Empty image={Empty.PRESENTED_IMAGE_SIMPLE}
        description={result?.error ? '周期用量暂不可用' : '当前筛选没有相关记录'} /> }} />
    </>}
  </Card>;
}
