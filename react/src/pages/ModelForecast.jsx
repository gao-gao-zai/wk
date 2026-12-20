import React, { useEffect, useMemo, useState } from 'react';
import { Alert, App, Button, Checkbox, Drawer, Input, InputNumber, Modal, Segmented, Select, Table, Typography } from 'antd';
import { DownOutlined, ReloadOutlined, UpOutlined, ClockCircleOutlined, ExclamationCircleOutlined } from '@ant-design/icons';
import { createLatestQuery } from '../lib/consoleState';
import {
  comparisonHits, forecastAt, forecastBasis, forecastPrices, hasActivity, horizon,
  nextForecastRefresh, poolRunway, presetHits, referenceModels, runwayLevel, sameHit,
} from '../lib/modelForecast';
import './modelForecast.css';

const { Text } = Typography;
const endpoint = '/admin/model-forecast';
const fmt = (v, max = 2) => Number.isFinite(v) ? v.toLocaleString('zh-CN', { maximumFractionDigits: max }) : '—';
const count = n => n === Infinity ? '不限' : n >= 1e8 ? fmt(n / 1e8) + ' 亿' : n >= 1e4 ? fmt(n / 1e4) + ' 万' : fmt(n);
const stamp = unix => new Date(unix * 1000).toLocaleString('zh-CN', { timeZone: 'Asia/Shanghai', month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });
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

const pct = value => value == null ? '—' : value > 0 && value < 0.0005 ? '<0.1%'
  : value > 0.9995 && value < 1 ? '>99.9%' : fmt(value * 100, 1) + '%';

function Runway({ hours, tokens, compact = false }) {
  if (tokens === Infinity) return <span className="forecast-free">零扣费 · 不限时</span>;
  const level = runwayLevel(hours);
  if (hours == null) return <Text type="secondary">{tokens == null ? '暂无估计' : '缺少用量速度'}</Text>;
  const label = tokens === 0 ? '暂不可用' : duration(hours);
  if (!level) return <strong>{label}</strong>;
  const urgent = level !== 'warning';
  return <span className={'forecast-time ' + level}>
    {urgent ? <ExclamationCircleOutlined /> : <ClockCircleOutlined />}
    <span>{label}</span>
    {!compact && level !== 'empty' && <small>{urgent ? '即将用尽' : '余量偏低'}</small>}
  </span>;
}

function Amount({ value }) {
  return <strong className="forecast-amount" title={Number.isFinite(value) ? fmt(value) : undefined}>{count(value)}</strong>;
}

function limitLabel(row) {
  const { result, basis, accounts } = row;
  if (result.todayTokens > result.tokens && result.tokens != null) return '现在可用 ' + count(result.tokens);
  if (result.todayTokens === 0 && result.creditTokens > 0) return '今天暂无额度';
  if (!accounts.length) return result.uncertain ? '账号待核实' : row.limited ? '账号限流中' : '暂无可用账号';
  if (result.dailyLeft === 0) return result.uncertain ? '已知日额用完，部分账号待核实' : '日额已用完';
  if (!basis.rates) return '待设置费率';
  if (result.price == null) return '请选择模拟缓存率';
  if (result.tokens == null) return '可用量未知';
  if (result.price === 0) return row.daily_tokens ? '零扣费，仍受日额限制' : '不消耗积分';
  if (result.capped) return result.capped === accounts.length ? '受日额限制' : '部分账号受日额限制';
  return '受积分限制';
}

function ModelDetails({ row, custom, now, onEdit, assumptions }) {
  const { basis, sample, result } = row;
  const scenarios = comparisonHits(basis.hit, custom).map(hit => ({
    hit, label: (sameHit(hit, basis.hit) ? '观测 ' : '') + pct(hit),
    ...forecastAt(row, basis, hit, now),
  }));
  const largest = Math.max(1, ...scenarios.map(x => Number.isFinite(x.todayTokens) ? x.todayTokens : 0));
  const separateTimes = scenarios.some(item => item.creditHours != null && item.hours !== item.creditHours);
  const issues = [
    [result.dailyExhausted, '日额已用完'], [row.limited, '限流中'], [row.retry_only, '仅知重试时间'], [row.exhausted, '积分耗尽'],
    [row.unknown, '余额未知'], [row.unverified, '权限未核实'], [row.stale, '余额超过 30 分钟未更新'],
  ].filter(([n]) => n > 0);
  return <div className="forecast-details">
    <div className="forecast-heading">
      <strong>缓存率对比</strong>
      <Button size="small" onClick={onEdit}>修改限额与费率</Button>
    </div>
    {assumptions && <div className="forecast-simulation">模拟参数 · {assumptions}</div>}
    {!basis.rates && <Text type="warning">请填写费率，或在模拟参数中选择参考模型。</Text>}
    {!basis.speed && <Text type="secondary">缺少用量速度，可在模拟参数中填写每小时用量来估计时间。</Text>}
    <div className={separateTimes ? 'forecast-compare' : 'forecast-compare compact'}>
      <div><span>缓存率</span><span>今天可用</span><span>总可用</span><span>可连续使用</span>{separateTimes && <span>积分耗尽</span>}</div>
      {scenarios.map(item => <div key={item.hit} className={sameHit(item.hit, row.hit) ? 'is-selected' : ''}>
        <span>{item.label}</span>
        <span>
          <Amount value={item.todayTokens} />
          {item.todayTokens != null && <i style={{ width: (item.todayTokens === Infinity ? 100 : item.todayTokens / largest * 100) + '%' }} />}
        </span>
        <Amount value={item.creditTokens} />
        <span className="forecast-compare-time" data-label="连续使用"><Runway hours={item.hours} tokens={item.tokens} compact /></span>
        {separateTimes && <span className="forecast-compare-time" data-label="积分耗尽">{item.price === 0 ? '不耗积分' : duration(item.creditHours)}</span>}
      </div>)}
    </div>
    <Text type="secondary">单位为 token。今天可用含明日零点前预计恢复的额度（北京时间），总可用按剩余积分跨周期估算。</Text>
    {separateTimes && <Text type="secondary">可连续使用时间算到首次额度不足。积分耗尽时间还计入等待日额重置、账号恢复的时间。</Text>}
    <strong>账号与额度</strong>
    <dl>
      <dt>现在可用</dt><dd>{count(result.tokens)} token</dd>
      <dt>当前可用账号</dt><dd>{result.availableCount == null ? '待确定费率和缓存率'
        : result.availableCount + ' 个账号 · ' + fmt(result.availableCredits) + ' 积分'}</dd>
      {result.credits > 0 && result.credits !== result.availableCredits &&
        <><dt>总可用对应积分</dt><dd>{fmt(result.credits)} 积分{row.recovering?.length > 0 && '（含预计恢复账号）'}</dd></>}
      <dt>每号日额</dt><dd>{row.daily_tokens ? fmt(row.daily_tokens) + ' token' : '不限额'}</dd>
      {row.daily_tokens > 0 && <><dt>合计日额余量</dt><dd>{count(result.dailyLeft)} token</dd></>}
      {result.nextCycle > 0 && <><dt>最早周期重置</dt><dd>{stamp(result.nextCycle)}</dd></>}
      {row.reset_at > 0 && <><dt>最早预计恢复</dt><dd>{stamp(row.reset_at)}</dd></>}
      {row.retry_at > 0 && <><dt>最早可重试</dt><dd>{stamp(row.retry_at)}</dd></>}
      {issues.length > 0 && <><dt>账号状态</dt><dd>{issues.map(([n, text]) => n + ' 个' + text).join(' · ')}</dd></>}
    </dl>
    <details className="forecast-pricing">
      <summary>查看费率与计算依据 · 缓存率 {pct(row.hit)}</summary>
      <dl>
        <dt>用量速度</dt><dd>{basis.speed ? count(basis.speed) + ' token / 小时' : '未知'}</dd>
        <dt>输出占比</dt><dd>{pct(basis.output)}{row.assumedOutput && '（假设）'}</dd>
        <dt>缓存数据覆盖率</dt><dd>{pct(basis.coverage)}</dd>
        <dt>可校准请求</dt><dd>{fmt(sample.paid_requests)} / {fmt(sample.requests)}</dd>
        <dt>计价依据</dt><dd>{basis.source}{basis.tentative && '（低置信）'}</dd>
        {basis.rates && <><dt>未命中 / 缓存 / 输出</dt><dd>{basis.rates.map(n => fmt(n, 4)).join(' / ')} 积分每百万 token</dd></>}
        {result.price != null && <>
          <dt>综合消耗</dt><dd>{fmt(result.price, 4)} 积分每百万 token</dd>
          <dt>先受日额限制</dt><dd>{result.capped} 个账号</dd>
        </>}
      </dl>
    </details>
  </div>;
}

export default function ModelForecast({ api }) {
  const [windowHours, setWindowHours] = useState(6);
  const [custom, setCustom] = useState(80);
  const [speed, setSpeed] = useState(null);
  const [output, setOutput] = useState(null);
  const [reference, setReference] = useState(null);
  const [revision, setRevision] = useState(0);
  const [editor, setEditor] = useState(null);
  const [mode, setMode] = useState('actual');
  const [more, setMore] = useState(false);
  const [search, setSearch] = useState('');
  const [showAll, setShowAll] = useState(false);
  const [selected, setSelected] = useState(null);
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
  useEffect(() => {
    if (!data) return;
    const delay = (nextForecastRefresh(data) - data.now) * 1000;
    const due = Date.now() + delay;
    let fired = false;
    const reload = () => {
      if (fired || document.hidden) return;
      fired = true;
      setRevision(v => v + 1);
    };
    const resume = () => { if (Date.now() >= due) reload(); };
    const timer = setTimeout(reload, delay);
    document.addEventListener('visibilitychange', resume);
    window.addEventListener('pageshow', resume);
    return () => {
      clearTimeout(timer);
      document.removeEventListener('visibilitychange', resume);
      window.removeEventListener('pageshow', resume);
    };
  }, [data]);
  const pool = data && poolRunway(data);
  const seconds = data && data.now - data.since;
  const assumptions = [
    speed != null && fmt(speed) + ' token / 小时',
    output != null && '输出 ' + fmt(output) + '%',
    reference && '缺费率时参考 ' + reference,
  ].filter(Boolean).join(' · ');
  const simulation = [mode !== 'actual' && ('缓存率 ' + (mode === 'custom'
    ? custom == null ? '待填写' : custom + '%' : mode + '%')), assumptions].filter(Boolean).join(' · ');
  const reset = () => {
    setMode('actual'); setCustom(80); setSpeed(null); setOutput(null); setReference(null);
  };
  const rows = useMemo(() => (data?.models || []).map(row => {
    const basis = forecastBasis(row, seconds, speed, output, reference);
    const hit = mode === 'actual' ? basis.hit : mode === 'custom' ? (custom == null ? null : custom / 100) : mode / 100;
    return { ...row, basis, hit, result: forecastAt(row, basis, hit, data.now),
      assumedOutput: output == null && !(row.sample.input + row.sample.output) };
  }).sort((a, b) => b.sample.total - a.sample.total), [data, seconds, speed, output, reference, mode, custom]);
  const details = rows.find(row => row.model === selected);
  const query = search.trim().toLowerCase();
  const active = rows.filter(hasActivity);
  const canFold = !query && mode === 'actual' && active.length > 0 && active.length < rows.length;
  const filtered = query ? rows.filter(row => row.model.toLowerCase().includes(query))
    : canFold && !showAll ? active : rows;
  const columns = [
    { title: '模型', render: (_, row) => <div className="model-cycle-lines model-cycle-id">
      <Text strong>{row.model}</Text>
      {!row.sample.total && row.sample.credits > 0 && <Text className="forecast-charge">
        无用量明细 · 实扣 {row.sample.credits < 0.0001 ? '<0.0001' : fmt(row.sample.credits, 4)} 积分
      </Text>}
      {row.daily_tokens > 0 && <Text type="secondary">每号每天 {count(row.daily_tokens)}</Text>}
    </div> },
    { title: '缓存率', width: '10%', render: (_, row) => <Text type={row.hit == null ? 'secondary' : undefined}>
      {row.hit == null ? (mode === 'actual' ? '无样本' : '待填写') : pct(row.hit)}
    </Text> },
    { title: '今天可用', width: '19%', render: (_, row) => <div className="model-cycle-lines forecast-today">
      <Amount value={row.result.todayTokens} />
      <Text type={row.result.tokens === 0 ? 'warning' : 'secondary'}>{limitLabel(row)}</Text>
    </div> },
    { title: '总可用', width: '15%', render: (_, row) => <Amount value={row.result.creditTokens} /> },
    { title: '可连续使用', width: '20%', render: (_, row) => <div className="model-cycle-lines">
      <Runway hours={row.result.hours} tokens={row.result.tokens} />
      {row.result.tokens != null && (row.basis.hypothetical || row.basis.tentative || row.assumedOutput ||
        (mode === 'actual' && row.basis.coverage < 1) || row.result.uncertain || row.stale > 0) &&
        <Text type="secondary">{row.basis.hypothetical ? '模拟费率' : '数据有限，仅供参考'}</Text>}
    </div> },
    { title: '操作', width: 124, render: (_, row) => <div className="forecast-actions">
      <Button size="small" type="link" aria-label={row.model + ' 对比详情'} onClick={() => setSelected(row.model)}>对比</Button>
      <Button size="small" type="text" aria-label={row.model + ' 设置限额与费率'} onClick={() => setEditor(row)}>设置</Button>
    </div> },
  ];
  return <div className="forecast">
    <div className="forecast-heading">
      <strong>整池概览</strong>
      <div className="forecast-actions">
        <Select aria-label="历史窗口" value={windowHours} onChange={setWindowHours}
          options={[1, 6, 24].map(value => ({ value, label: '最近 ' + value + ' 小时' }))} />
        <Button icon={<ReloadOutlined />} loading={!current || current.loading} onClick={refresh}>刷新</Button>
      </div>
    </div>
    {current?.error && <Alert type="error" showIcon message="预测读取失败，请刷新重试。" />}
    {data && <>
      <div className="forecast-summary">
        <div><span>按当前流量，积分还能用</span><div className="forecast-pool-time"><Runway hours={pool.hours} /></div>
          <span>{pool.missing ? fmt(pool.missing) + ' 笔无法定价' : '按历史混合流量估算'}</span></div>
        <div><span>可用积分</span><strong>{fmt(data.known ? data.credits : null)}</strong>
          <span>{data.known} 个账号余额已知{data.unknown > 0 && ' · ' + data.unknown + ' 个未知'}</span></div>
        <div><span>每小时消耗积分</span><strong>{pool.missing > 0 && pool.perHour ? '至少 ' : ''}{fmt(pool.perHour)}</strong>
          <span>{pool.estimated ? '含 ' + fmt(pool.estimated) + ' 笔估算' : '按上游已知实扣'}</span></div>
      </div>
      {seconds < 60 && <Alert type="warning" showIcon message="日志不足一分钟，可在模拟参数中指定每小时用量。" />}
    </>}
    <div className="forecast-heading">
      <strong>模型余量</strong>
      <Input.Search allowClear aria-label="搜索模型" placeholder="搜索模型" value={search} onChange={e => setSearch(e.target.value)} />
    </div>
    <div className="forecast-tools">
      <span>缓存率</span>
      <Segmented aria-label="缓存率" value={mode} onChange={setMode} options={[
        { label: '观测值', value: 'actual' }, ...presetHits.map(value => ({ value, label: value + '%' })),
        { label: '自定义', value: 'custom' },
      ]} />
      {mode === 'custom' && <InputNumber aria-label="自定义缓存率" addonAfter="%" value={custom} min={0} max={100} precision={1} onChange={setCustom} />}
      <Button onClick={() => setMore(!more)} aria-expanded={more}>
        {more ? '收起参数' : '模拟参数'} {more ? <UpOutlined /> : <DownOutlined />}
      </Button>
    </div>
    {more && <div className="model-cycle-filters">
      <label>每小时总 token<InputNumber value={speed} min={1} max={1e15} onChange={setSpeed} placeholder="按各模型历史速度" /></label>
      <label>输出占比 (%)<InputNumber value={output} min={0} max={100} precision={2} onChange={setOutput} placeholder="按历史，无样本用 10%" /></label>
      <label>无费率时参考<Select allowClear value={reference} onChange={setReference}
        placeholder="不套用其他价格" options={referenceModels.map(value => ({ value, label: value }))} /></label>
    </div>}
    {simulation && <div className="forecast-simulation" role="status">
      <span><b>模拟中</b> {simulation}</span>
      <Button type="link" size="small" onClick={reset}>恢复观测值</Button>
    </div>}
    <div className="forecast-note">单位为 token。今天可用含今晚 24:00 前预计恢复的额度（北京时间），总可用按剩余积分跨周期估算。各模型共享积分，不能相加。{simulation && '模拟不影响整池概览。'}</div>
    <Table size="small" rowKey="model" pagination={false} dataSource={filtered} loading={!current || current.loading}
      locale={{ emptyText: search.trim() ? '未找到匹配的模型' : '暂无模型' }}
      columns={columns.map(col => ({ ...col, key: col.title, onCell: () => ({ 'data-label': col.title }) }))} />
    {canFold && <Button block type="text" aria-expanded={showAll} onClick={() => setShowAll(!showAll)}>
      {showAll ? <UpOutlined /> : <DownOutlined />}
      {showAll ? '收起' : '显示'}其余 {rows.length - active.length} 个近期无用量的模型
    </Button>}
    {data && <details className="forecast-notes">
      <summary>预测依据与数据范围</summary>
      <p>统计区间 {stamp(data.since)} 至 {stamp(data.now)}{seconds < windowHours * 3600 && '（日志未覆盖完整窗口）'}。{data.stale} 个账号的余额超过 30 分钟未更新。整池按历史混合流量估算，不计日额暂停或未来充值。</p>
      <p>今天可用是从快照时刻到北京时间次日零点前的额度上限，不按流速折减。若日内重置，重置前的余量需提前用完，不能结转。每个账号合并前后两段额度后，最多计入其积分可买量。零点整恢复的额度归次日。</p>
      <p>模型总可用包括有明确恢复时间的限流账号，不含仅知重试时间的账号。整池概览不计仍在账号级冷却的余额。账号解封不会重置模型日额。日额含输入与输出，按上游时间或首次观测后 24 小时重置，记录不完整时可能高估余量。连续使用时间从现在算到首次中断。</p>
      <p>按固定速度优先消耗即将重置的日额，最多推演 90 天。只计已核实账号扣除保留积分后的余额，限流账号在已知恢复时间后计入。密钥分组、积分到期或新限流可能缩短可用时间。</p>
      <p>实际缓存率只看缓存读取量已知的输入。旧日志中的零值可能代表缺失，覆盖不足时命中率可能偏高。费率按明细完整的实扣记录校准，样本少或跨峰谷时段可能有偏差。</p>
    </details>}
    <Drawer open={!!details} title={details?.model} width={700} onClose={() => setSelected(null)}>
      {details && <ModelDetails row={details} custom={custom} now={data.now} assumptions={assumptions}
        onEdit={() => { setSelected(null); setEditor(details); }} />}
    </Drawer>
    {editor && <ForecastEditor row={editor} api={api} onClose={() => setEditor(null)} onSaved={() => { setEditor(null); refresh(); }} />}
  </div>;
}
