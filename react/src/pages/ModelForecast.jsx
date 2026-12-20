import React, { useEffect, useMemo, useState } from 'react';
import { Alert, App, Button, Checkbox, InputNumber, Modal, Select, Table, Tooltip, Typography } from 'antd';
import { ReloadOutlined } from '@ant-design/icons';
import { createLatestQuery } from '../lib/consoleState';
import { forecastAt, forecastBasis, forecastPrices, horizon, poolRunway, referenceModels } from '../lib/modelForecast';
import './modelForecast.css';

const { Text } = Typography;
const endpoint = '/admin/model-forecast';
const fmt = (v, max = 2) => Number.isFinite(v) ? v.toLocaleString('zh-CN', { maximumFractionDigits: max }) : '—';
const count = n => n === Infinity ? '不限' : n >= 1e8 ? fmt(n / 1e8) + ' 亿' : n >= 1e4 ? fmt(n / 1e4) + ' 万' : fmt(n);
const stamp = unix => new Date(unix * 1000).toLocaleString('zh-CN', { month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });
const duration = h => h == null ? '暂无估计' : h > horizon ? '超过 90 天' : h === 0 ? '已用完' : h < 1 / 60 ? '不足 1 分钟'
  : h < 1 ? '约 ' + Math.round(h * 60) + ' 分钟' : h < 24 ? '约 ' + fmt(h, 1) + ' 小时' : '约 ' + fmt(h / 24, 1) + ' 天';

function ForecastEditor({ row, api, onClose, onSaved }) {
  const { message } = App.useApp();
  const [daily, setDaily] = useState(row.daily_tokens || null);
  const [manual, setManual] = useState(!!row.rates);
  const [rates, setRates] = useState(() => forecastPrices(row).rates || [null, null, null]);
  const [saving, setSaving] = useState(false);
  const invalid = (daily != null && (!Number.isSafeInteger(daily) || daily < 0 || daily > 1e15)) ||
    (manual && rates.some((v, i) => !Number.isFinite(v) || v < 0 || v > 1e9 || (i !== 1 && v === 0)));
  const save = async () => {
    if (invalid || saving) return;
    setSaving(true);
    try {
      await api(endpoint, { method: 'PUT', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ model: row.model, daily_tokens: daily ?? 0, rates: manual ? rates : null }) });
      message.success('已保存模型预测设置');
      onSaved();
    } catch (e) { message.error(e.message || '保存失败'); }
    finally { setSaving(false); }
  };
  return <Modal open title={'预测设置 · ' + row.model} onCancel={saving ? undefined : onClose}
    okText="保存" cancelText="取消" confirmLoading={saving} okButtonProps={{ disabled: invalid }} onOk={save}>
    <div className="forecast-form">
      <label>每个账号的每日总 token 限额
        <InputNumber value={daily} onChange={setDaily} min={0} max={1e15} step={1000000} placeholder="留空或填 0 表示不限额" />
      </label>
      <Text type="secondary">输入已包含缓存读取，另加输出。清空恢复不限额。设置保存到本实例，仅用于预测，不改变上游额度和调度。</Text>
      <Checkbox checked={manual} onChange={e => setManual(e.target.checked)}>手动设置每百万 token 消耗的积分</Checkbox>
      {manual && ['未命中输入', '缓存读取', '输出'].map((name, i) =>
        <label key={name}>{name}
          <InputNumber min={0} max={1e9} value={rates[i]} onChange={v => setRates(rates.map((x, j) => i === j ? v : x))} />
        </label>)}
      {invalid && <Text type="danger">限额须为非负整数，三项费率需填全，仅缓存读取费率可以为 0。</Text>}
    </div>
  </Modal>;
}

function Scenario({ result, row }) {
  const { tokens, hours, price, capped, creditTokens, creditHours } = result;
  const hint = '当前 ' + (tokens === Infinity ? '不限' : fmt(tokens)) + ' token，每百万总 token 约 ' + fmt(price, 4) +
    ' 积分。计入预计恢复的账号后，积分可买 ' + count(creditTokens) + ' token。当前有 ' + capped + ' 个账号先受日额限制。';
  const label = tokens == null ? (price == null ? '待补费率' : '可用量未知')
    : tokens === 0 ? (row.accounts.length ? '当前已用完' : '暂无可用账号')
      : hours == null ? '缺少速度' : '首次用完 ' + duration(hours);
  return <Tooltip title={tokens == null ? null : hint}>
    <div className="model-cycle-lines">
      <Text strong>{count(tokens)}</Text>
      <Text type="secondary">{label}</Text>
      {price === 0 ? <Text type="secondary">模拟零扣费</Text> :
        creditHours != null && <Text type="secondary">积分耗尽 {duration(creditHours)}</Text>}
    </div>
  </Tooltip>;
}

export default function ModelForecast({ api }) {
  const [windowHours, setWindowHours] = useState(6);
  const [custom, setCustom] = useState(80);
  const [speed, setSpeed] = useState(null);
  const [output, setOutput] = useState(null);
  const [reference, setReference] = useState(null);
  const [revision, setRevision] = useState(0);
  const [editor, setEditor] = useState(null);
  const [state, setState] = useState(null);
  const loader = useMemo(() => createLatestQuery(setState), []);
  const key = windowHours + ':' + revision;
  useEffect(() => {
    void loader.load(key, async signal => {
      const body = await api(endpoint + '?hours=' + windowHours, { signal, cache: 'no-store' });
      if (!Array.isArray(body?.models)) throw new Error('预测响应格式异常');
      return body;
    });
    return () => loader.cancel();
  }, [api, key, loader, windowHours]);
  const refresh = () => setRevision(v => v + 1);
  const current = state?.key === key ? state : null;
  const data = current?.data;
  const pool = data && poolRunway(data);
  const seconds = data && data.now - data.since;
  const scenarios = useMemo(() => (data?.models || []).map(row => {
    const basis = forecastBasis(row, seconds, speed, output, reference);
    const scenario = hit => forecastAt(row, basis, hit, data.now);
    return { ...row, basis, scenario, actual: scenario(basis.hit),
      preset: new Map([0, 50, 90].map(pct => [pct, scenario(pct / 100)])) };
  }), [data, seconds, speed, output, reference]);
  const rows = useMemo(() => scenarios.map(row => ({
    ...row, custom: custom != null && !row.preset.has(custom) ? row.scenario(custom / 100) : null,
  })), [scenarios, custom]);
  const columns = [
    { title: '模型 / 单号日额', width: 205, render: (_, row) => <div className="model-cycle-lines model-cycle-id">
      <Text strong>{row.model}</Text>
      <Text type="secondary">{row.daily_tokens ? fmt(row.daily_tokens) + ' token' : '不限额'}</Text>
      <Button type="link" size="small" className="model-cycle-compare" onClick={() => setEditor(row)}>修改限额与费率</Button>
    </div> },
    { title: '可用积分 / 周期', width: 192, render: (_, row) => <div className="model-cycle-lines">
      <Text>{fmt(!row.accounts.length && row.actual.uncertain ? null : row.actual.credits)} 分 · {row.accounts.length} 号</Text>
      {row.daily_tokens > 0 && <Text type="secondary">日额余 {count(row.actual.dailyLeft)}</Text>}
      {row.limited > 0 && <Text type="warning">{row.limited} 号限流中</Text>}
      {row.actual.nextCycle > 0 && <Text type="secondary">最早换周期约 {stamp(row.actual.nextCycle)}</Text>}
      {row.reset_at > 0 && <Text type="secondary">预计最早恢复 {stamp(row.reset_at)}</Text>}
      {row.retry_only > 0 && <Text type="warning">{row.retry_only} 号仅知可重试 {row.retry_at > 0 && stamp(row.retry_at)}</Text>}
      {row.exhausted > 0 && <Text type="secondary">{row.exhausted} 号无可用积分</Text>}
      {row.unknown > 0 && <Text type="warning">{row.unknown} 号余额不明</Text>}
      {row.unverified > 0 && <Text type="secondary">{row.unverified} 号权限未核实</Text>}
      {row.stale > 0 && <Text type="warning">{row.stale} 号余额超过 30 分钟</Text>}
    </div> },
    { title: '用量与计价', width: 183, render: (_, row) => <div className="model-cycle-lines">
      <Text>{row.basis.speed ? count(row.basis.speed) + ' token/h' : '暂无用量速度'}</Text>
      <Text type="secondary">输出 {fmt(100 * row.basis.output, 1)}%{output == null && !(row.sample.input + row.sample.output) && '（假设）'}</Text>
      <Text type="secondary">可校准 {fmt(row.sample.paid_requests)} / {fmt(row.sample.requests)} 笔</Text>
      <Text type={row.basis.coverage === 1 ? 'secondary' : 'warning'}>缓存覆盖 {row.basis.coverage == null ? '未知' : fmt(row.basis.coverage * 100, 1) + '%'}</Text>
      <Tooltip title={'每百万未命中 / 缓存读 / 输出积分 ' + (row.basis.rates?.map(x => fmt(x, 4)).join(' / ') || '未知') +
        '，实扣样本 ' + fmt(row.sample.paid_requests) + ' / ' + fmt(row.sample.requests)}>
        <Text type={row.basis.rates && !row.basis.hypothetical && !row.basis.tentative ? 'secondary' : 'warning'}>{row.basis.source}{row.basis.tentative && ' · 低置信'}</Text>
      </Tooltip>
    </div> },
    { title: '观测缓存率', width: 144, render: (_, row) => row.basis.hit == null ? '暂无样本' :
      <div className="model-cycle-lines"><Text type="secondary">{fmt(row.basis.hit * 100, 1)}%</Text><Scenario result={row.actual} row={row} /></div> },
    ...[...new Set([0, 50, 90, custom].filter(x => x != null))].sort((a, b) => a - b).map(hit => ({
      title: '缓存 ' + hit + '%', width: 164,
      render: (_, row) => <Scenario result={row.preset.get(hit) ?? row.custom} row={row} />,
    })),
  ];
  return <div className="forecast">
    <div className="model-cycle-filters">
      <label>历史窗口<Select value={windowHours} onChange={setWindowHours}
        options={[1, 6, 24].map(value => ({ value, label: '最近 ' + value + ' 小时' }))} /></label>
      <label>自定义缓存率 (%)<InputNumber value={custom} min={0} max={100} precision={1} onChange={setCustom} /></label>
      <label>每小时总 token<InputNumber value={speed} min={1} max={1e15} onChange={setSpeed} placeholder="按各模型历史速度" /></label>
      <label>输出占比 (%)<InputNumber value={output} min={0} max={100} precision={2} onChange={setOutput} placeholder="按历史，无样本用 10%" /></label>
      <label>无费率模型按此价格试算<Select allowClear value={reference} onChange={setReference}
        placeholder="不套用其他价格" options={referenceModels.map(value => ({ value, label: value }))} /></label>
      <Button icon={<ReloadOutlined />} loading={!current || current.loading} onClick={refresh}>刷新预测</Button>
    </div>
    {current?.error && <Alert type="error" showIcon message="预测读取失败，请刷新重试。" />}
    {data && <>
      <div className="forecast-summary">
        <div><span>整池已知可用积分</span><strong>{fmt(data.known ? data.credits : null)}</strong>
          <span>{data.known} 个已知余额 · {data.unknown} 个未知 · {data.stale} 个超过 30 分钟</span></div>
        <div><span>混合流量每小时耗分</span><strong>{pool.missing > 0 && pool.perHour ? '至少 ' : ''}{fmt(pool.perHour)}</strong>
          <span>{pool.missing ? fmt(pool.missing) + ' 笔无法定价' : pool.estimated ? '含 ' + fmt(pool.estimated) + ' 笔估算' : '按上游已知实扣'}</span></div>
        <div><span>整池积分预计可用</span><strong>{duration(pool.hours)}</strong>
          <span>按原流量持续消耗，不计日额暂停或充值</span></div>
      </div>
      <div className="model-cycle-notes">
        <Text>每个模型单独试算。每格依次显示当前可用 token、首次无额度可用的时间、跨日重置后最终耗尽积分的时间。各模型共用积分，不能相加。</Text>
        <Text type="secondary">推演按固定速度优先消耗即将重置的日额，额度不足时暂停，恢复后继续。最多推演 90 天，不计未来充值、积分到期或新限流。整池只按历史混合流量外推，不随模拟参数改变。</Text>
        {seconds < 60 && <Text type="warning">日志覆盖不足一分钟，暂不推算历史速度，可手动指定每小时用量。</Text>}
        <Text type="secondary">统计区间 {stamp(data.since)} 至 {stamp(data.now)}{seconds < windowHours * 3600 && '（日志未覆盖完整窗口）'}。缓存率按读取量占输入的比例，日额包含输入和输出。按账号分别取积分可买量和周期余量中较小的值。</Text>
      </div>
    </>}
    <Table size="small" rowKey="model" pagination={false} dataSource={rows} loading={!current || current.loading}
      columns={columns.map(col => ({ ...col, key: col.title, onCell: () => ({ 'data-label': col.title }) }))}
      scroll={{ x: columns.reduce((total, col) => total + col.width, 0) }} />
    <div className="model-cycle-notes">
      <Text type="secondary">仅计已核实可用的账号和扣除保留积分后的余额。已知重置时间的模型限流账号从预计恢复时开始计算，仅有本地重试时间的账号不作恢复假设。密钥分组可能进一步限制可用范围。</Text>
      <Text type="secondary">日额按每号每模型计算，优先用上游重置时间，否则按首次观测后 24 小时估计。历史缺失或实际周期中途开始记录会高估余量。</Text>
      <Text type="secondary">观测缓存率只统计缓存字段已知的输入。旧日志中 0 可能代表缺失，按未知处理，覆盖不足时命中率可能偏高。校准仅使用明细完整的实扣请求，样本少或跨峰谷时段可能偏差较大。悬停查看单价与可买量。</Text>
    </div>
    {editor && <ForecastEditor row={editor} api={api} onClose={() => setEditor(null)} onSaved={() => { setEditor(null); refresh(); }} />}
  </div>;
}
