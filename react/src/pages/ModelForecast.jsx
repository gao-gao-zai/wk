import React, { useEffect, useMemo, useState } from 'react';
import { Alert, App, Button, Checkbox, Drawer, Input, InputNumber, Modal, Segmented, Select, Table, Typography } from 'antd';
import { DownOutlined, ReloadOutlined, UpOutlined, ClockCircleOutlined, ExclamationCircleOutlined } from '@ant-design/icons';
import { createLatestQuery } from '../lib/consoleState';
import {
  comparisonHits, forecastAt, forecastBasis, forecastDuration as duration, forecastPrices, formatCredits,
  hasActivity, nextForecastRefresh, poolRunway, presetHits, referenceModels, runwayLevel, sameHit, unavailableReason,
} from '../lib/modelForecast';
import './modelForecast.css';

const { Text } = Typography;
const endpoint = '/admin/model-forecast';
const fmt = (v, max = 2) => Number.isFinite(v) ? v.toLocaleString('zh-CN', { maximumFractionDigits: max }) : '—';
const count = n => n === Infinity ? '不限' : n >= 1e8 ? fmt(n / 1e8) + ' 亿' : n >= 1e4 ? fmt(n / 1e4) + ' 万' : fmt(n);
const stamp = unix => new Date(unix * 1000).toLocaleString('zh-CN', {
  timeZone: 'Asia/Shanghai', month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
});
const withRetry = (reason, at) => at ? reason + '，最早 ' + stamp(at) + ' 可重试' : reason;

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
      <label>每个账号的 24 小时周期总 token 限额
        <InputNumber value={daily} onChange={setDaily} min={0} max={1e15} step={1000000} placeholder="留空或填 0 表示不限额" />
      </label>
      <Text type="secondary">输入已包含缓存读取，另加输出。留空或填 0 表示不施加周期限额。设置仅用于预测，不改变上游额度和调度。</Text>
      {row.limit_history?.count > 0 && <div className="forecast-limit-suggestion">
        <Text>完整周期 6004 样本：{row.limit_history.count} 次，中位数 {count(row.limit_history.median)} token。</Text>
        <Text type="secondary">观察范围 {count(row.limit_history.min)}–{count(row.limit_history.max)}；仅供手动判断，不是官方限额，也不会自动应用。</Text>
      </div>}
      <Checkbox checked={manual} onChange={e => setManual(e.target.checked)}>手动设置每百万 token 消耗的积分</Checkbox>
      <Text type="secondary">三项费率用于缓存模拟；默认历史实扣情景直接使用完整样本均价。</Text>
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

function Runway({ hours, tokens, quotaHours, compact = false }) {
  if (quotaHours != null) return <span className="forecast-time">日额上限{duration(quotaHours)}</span>;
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

function Capacity({ tokens, cost }) {
  return <>{count(tokens)} token{cost != null && <Text type="secondary">
    {' · '}{cost >= 0.0001 && '约 '}{formatCredits(cost)} 积分
  </Text>}</>;
}

const confidenceLabel = value => ({ high: '较高', medium: '一般', low: '较低' }[value] || '待核实');
const cycleLabel = value => ({ upstream: '上游限流确认', anchored: '按上游重置后首次使用估算', reconstructed: '历史重建',
  observed: '本地估计', unused: '无活动周期', unknown: '资料不足' }[value] || '资料不足');

function CapacityValue({ value, low, high }) {
  return <div className="forecast-capacity">
    <Amount value={value} />
    {low != null && high != null && low !== high && <span className="forecast-range">
      条件范围 {count(low)}–{high === Infinity ? '无有限上界' : count(high)}
    </span>}
  </div>;
}

function limitLabel(row) {
  const { result, basis, accounts } = row;
  const reason = unavailableReason(row, result);
  if (reason) return withRetry(reason, row.retry_at);
  if (!accounts.length) return '账号待核实';
  if (result.dailyLeft === 0) return result.uncertain ? '已知日额用完，部分账号待核实' : '日额已用完';
  if (result.price == null) return row.actual ? '缺少完整实扣样本' : !basis.rates ? '待设置费率' : '请选择模拟缓存率';
  if (result.tokens == null) return '可用量未知';
  if (result.price === 0) return row.daily_tokens ? '零扣费，仍受日额限制' : '不消耗积分';
  if (result.quotaBound > 0) return result.quotaBound + ' 号受周期额度限制';
  return '受积分限制';
}

function ModelDetails({ row, custom, now, onEdit, assumptions }) {
  const { basis, sample, result } = row;
  // The comparison and account rows only show capacity, never a timeline.
  const capacityBasis = { ...basis, speed: 0 };
  const scenarios = [
    { key: 'actual', label: '历史实扣结构', selected: row.actual, ...forecastAt(row, capacityBasis, basis.hit, now, true) },
    ...comparisonHits(basis.hit, custom).map(hit => ({
      key: 'hit-' + hit, label: '模拟 ' + pct(hit) + (sameHit(hit, basis.hit) ? '（已知样本）' : ''),
      selected: !row.actual && sameHit(hit, row.hit), ...forecastAt(row, capacityBasis, hit, now, false),
    })),
  ];
  const issues = [
    [result.dailyExhausted, '周期额度用完'], [row.limited, '限流中'], [row.retry_only, '仅知重试时间'], [row.exhausted, '可支配积分不足'],
    [row.unknown, '余额未知'], [row.unverified, '权限未核实'], [row.stale, '余额超过 30 分钟未更新'],
  ].filter(([n]) => n > 0);
  const accounts = [...(row.accounts || []), ...(row.recovering || [])].map((account, index) => {
    const single = { ...row, accounts: [account], recovering: [], unknown: 0, unverified: 0, stale: 0,
      retry_only: 0, limited: 0, exhausted: 0 };
    const readyAt = account.cycle_source === 'upstream' ? Math.max(account.available_at || 0, account.ends_at || 0) : account.available_at;
    return { ...account, readyAt, number: index + 1, result: forecastAt(single, capacityBasis, row.hit, now, row.actual) };
  });
  const scenarioColumns = [
    { title: '情景', dataIndex: 'label', width: 170 },
    { title: '现在可用', render: (_, item) => <CapacityValue value={item.tokens} low={item.nowLow} high={item.nowHigh} /> },
    { title: '今天可用', render: (_, item) => <CapacityValue value={item.todayTokens} low={item.todayLow} high={item.todayHigh} /> },
    { title: '未来 24 小时', render: (_, item) => <CapacityValue value={item.next24Tokens} low={item.next24Low} high={item.next24High} /> },
    { title: '跨周期总可用', render: (_, item) => count(item.creditTokens) },
  ];
  return <div className="forecast-details">
    <div className="forecast-heading">
      <strong>可用额度</strong>
      <Button size="small" onClick={onEdit}>设置限额与费率</Button>
    </div>
    <div className="forecast-detail-capacities">
      {[['现在可用', result.tokens, result.nowLow, result.nowHigh], ['今天可用', result.todayTokens, result.todayLow, result.todayHigh],
        ['未来 24 小时', result.next24Tokens, result.next24Low, result.next24High], ['跨周期总可用', result.creditTokens]].map(([label, value, low, high]) =>
        <div key={label}><span>{label}</span><CapacityValue value={value} low={low} high={high} /></div>)}
    </div>
    <Text type="secondary">可信度{confidenceLabel(result.confidence)} · {row.actual ? '按历史完整实扣结构' : '按假设缓存率与三项费率'}。区间是固定假设下的条件范围，不是统计置信区间或保底承诺。</Text>
    <dl>
      <dt>当前可用账号</dt><dd>{result.availableCount == null ? '待确定成本'
        : result.availableCount + ' 个 · 可支配 ' + formatCredits(result.availableCredits) + ' 积分'}</dd>
      <dt>当前约束</dt><dd>积分 {fmt(result.creditBound)} 号 · 周期额度 {fmt(result.quotaBound)} 号</dd>
      <dt>每号周期限额</dt><dd>{row.daily_tokens > 0 ? count(row.daily_tokens) + ' token（手动设置）' : '未设置，按不限额估算'}</dd>
      <dt>当前量对应消耗</dt><dd><Capacity tokens={result.tokens} cost={result.currentCost} /></dd>
      <dt>今日量对应消耗</dt><dd><Capacity tokens={result.todayTokens} cost={result.todayCost} /></dd>
      {result.credits > 0 && result.credits !== result.availableCredits &&
        <><dt>跨周期可支配积分</dt><dd>{formatCredits(result.credits)} 积分{row.recovering?.length > 0 && '（含预计恢复账号）'}</dd></>}
      {row.daily_tokens > 0 && <><dt>当前账号周期余量合计</dt><dd>{count(result.dailyLeft)} token（未按积分折减）</dd></>}
      {issues.length > 0 && <><dt>账号状态</dt><dd>{issues.map(([n, text]) => n + ' 个' + text).join(' · ')}</dd></>}
    </dl>
    <details className="forecast-pricing">
      <summary>不同缓存率情景</summary>
      {assumptions && <div className="forecast-note">辅助参数 · {assumptions}</div>}
      <Text type="secondary">历史实扣行包含缓存信息未知但可完整计价的成功样本；相同命中率的模拟行仅按三项费率和输出比例推算，二者含义不同。各行独占同一份积分，不能相加。</Text>
      <Table className="forecast-scenario-table" size="small" rowKey="key" pagination={false} scroll={{ x: 760 }}
        dataSource={scenarios} columns={scenarioColumns.map(col => ({ ...col, key: col.title }))} rowClassName={item => item.selected ? 'is-selected' : ''} />
      {!basis.rates && <Text type="warning">模拟需填写三项费率，或选择参考模型。</Text>}
    </details>
    <details className="forecast-pricing">
      <summary>匿名逐账号明细 · {accounts.length} 个</summary>
      <Text type="secondary">编号只在本次模型快照内有效，不含账号标识。单账号先取积分与周期约束的较小值，再合并；未知余额和权限未核实账号不计入可用量。</Text>
      <div className="forecast-account-list">
        {accounts.map(account => <details key={account.number} className="forecast-account">
          <summary><span>账号 {String(account.number).padStart(2, '0')}</span><span>{count(account.result.tokens)} token</span>
            <span>{account.readyAt > now ? '等待恢复' : account.result.quotaBound ? '周期额度约束' : account.result.creditBound ? '积分约束' : '待核实'}</span></summary>
          <dl>
            <dt>可支配积分</dt><dd>{formatCredits(account.credits)}</dd>
            <dt>现在可用</dt><dd><CapacityValue value={account.result.tokens} low={account.result.nowLow} high={account.result.nowHigh} /></dd>
            <dt>今天可用</dt><dd><CapacityValue value={account.result.todayTokens} low={account.result.todayLow} high={account.result.todayHigh} /></dd>
            <dt>未来 24 小时</dt><dd><CapacityValue value={account.result.next24Tokens} low={account.result.next24Low} high={account.result.next24High} /></dd>
            <dt>本周期已用</dt><dd>{account.cycle_source === 'unknown' ? '待核实' : count(account.used || 0) + ' token'}</dd>
            <dt>近 24 小时 / 今天已用</dt><dd>{count(account.history_24h)} / {count(account.history_today)} token</dd>
            <dt>周期依据</dt><dd>{cycleLabel(account.cycle_source)}</dd>
            {account.ends_at > now && <><dt>周期结束</dt><dd>{stamp(account.ends_at)}</dd></>}
            {account.readyAt > now && <><dt>预计可用</dt><dd>{stamp(account.readyAt)}</dd></>}
            {account.in_flight > 0 && <><dt>在途请求</dt><dd>{fmt(account.in_flight)} 笔（未结算金额未知，未额外扣减）</dd></>}
          </dl>
        </details>)}
        {!accounts.length && <Text type="secondary">暂无可计入的账号。</Text>}
      </div>
    </details>
    <details className="forecast-pricing">
      <summary>费率、样本与时间参考</summary>
      <dl>
        <dt>实扣综合成本</dt><dd>{formatCredits(basis.actualPrice)} 积分每百万 token</dd>
        <dt>当前情景成本</dt><dd>{formatCredits(result.price)} 积分每百万 token</dd>
        <dt>完整实扣样本</dt><dd>{fmt(basis.actualRequests)} 笔</dd>
        <dt>已知样本缓存率</dt><dd>{pct(basis.hit)}（覆盖输入 {pct(basis.coverage)}）</dd>
        <dt>模拟输出占比</dt><dd>{pct(basis.output)}{row.assumedOutput && '（假设）'}</dd>
        <dt>模拟费率依据</dt><dd>{basis.source}{basis.tentative && '（低置信）'}</dd>
        <dt>可校准请求</dt><dd>{fmt(sample.paid_requests)} / {fmt(sample.requests)}</dd>
        {basis.rates && <><dt>未命中 / 缓存 / 输出</dt><dd>{basis.rates.map(formatCredits).join(' / ')} 积分每百万 token</dd></>}
        {row.limit_history?.count > 0 && <><dt>完整周期 6004 观察</dt><dd>{row.limit_history.count} 次 · 中位 {count(row.limit_history.median)} token · 范围 {count(row.limit_history.min)}–{count(row.limit_history.max)}（未自动应用）</dd></>}
        <dt>历史速度</dt><dd>{basis.speed ? count(basis.speed) + ' token / 小时' : '未知'}</dd>
        <dt>连续使用参考</dt><dd><Runway hours={result.hours} tokens={result.tokens} quotaHours={result.quotaHours} compact /></dd>
        <dt>积分耗尽参考</dt><dd>{result.price === 0 ? '不耗积分' : duration(result.creditHours)}</dd>
        {result.nextCycle > 0 && <><dt>最早周期重置</dt><dd>{stamp(result.nextCycle)}</dd></>}
        {row.reset_at > 0 && <><dt>最早预计恢复</dt><dd>{stamp(row.reset_at)}</dd></>}
        {row.retry_at > 0 && <><dt>最早可重试</dt><dd>{stamp(row.retry_at)}（不保证恢复）</dd></>}
      </dl>
      <p className="forecast-note">时间仅按固定历史速度估计至首次中断，不参与容量计算；未来积分变化、其他模型抢占、权限变化与外部使用均可能改变结果。</p>
    </details>
  </div>;
}

export default function ModelForecast({ api }) {
  const [windowHours, setWindowHours] = useState(24);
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
  const pool = useMemo(() => data && poolRunway(data), [data]);
  const seconds = data && data.now - data.since;
  const assumptions = [
    speed != null && fmt(speed) + ' token / 小时',
    output != null && '输出 ' + fmt(output) + '%',
    reference && '缺费率时参考 ' + reference,
  ].filter(Boolean).join(' · ');
  const simulation = mode === 'actual' ? assumptions : [('缓存率 ' + (mode === 'custom'
    ? custom == null ? '待填写' : custom + '%' : mode + '%')), assumptions].filter(Boolean).join(' · ');
  const reset = () => {
    setMode('actual'); setCustom(80); setSpeed(null); setOutput(null); setReference(null);
  };
  const rows = useMemo(() => (data?.models || []).map(row => {
    const basis = forecastBasis(row, seconds, speed, output, reference);
    const hit = mode === 'actual' ? basis.hit : mode === 'custom' ? (custom == null ? null : custom / 100) : mode / 100;
    return { ...row, basis, hit, actual: mode === 'actual', result: forecastAt(row, basis, hit, data.now, mode === 'actual'),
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
      <Text type="secondary">可信度{confidenceLabel(row.result.confidence)} · {row.actual ? '历史实扣' : '模拟'}</Text>
      {!row.sample.total && row.sample.credits > 0 && <Text className="forecast-charge">
        无用量明细 · 实扣 {formatCredits(row.sample.credits)} 积分
      </Text>}
      <Text type="secondary">{row.daily_tokens > 0 ? '每号每周期 ' + count(row.daily_tokens) : '周期限额未设置'}</Text>
    </div> },
    { title: '现在可用', render: (_, row) => <div className="model-cycle-lines">
      <CapacityValue value={row.result.tokens} low={row.result.nowLow} high={row.result.nowHigh} />
      <Text type={row.result.tokens === 0 ? 'warning' : 'secondary'}>{limitLabel(row)}</Text>
    </div> },
    { title: '今天可用', render: (_, row) => <CapacityValue value={row.result.todayTokens} low={row.result.todayLow} high={row.result.todayHigh} /> },
    { title: '未来 24 小时', render: (_, row) => <CapacityValue value={row.result.next24Tokens} low={row.result.next24Low} high={row.result.next24High} /> },
    { title: '跨周期总可用', render: (_, row) => <Amount value={row.result.creditTokens} /> },
    { title: '操作', width: 116, render: (_, row) => <div className="forecast-actions">
      <Button size="small" type="link" aria-label={row.model + ' 可用额度详情'} onClick={() => setSelected(row.model)}>详情</Button>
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
        <div><span>当前可支配积分</span><strong>{formatCredits(data.known ? data.credits : null)}</strong>
          <span>已扣保留积分 · {data.known} 个账号余额已知{data.unknown > 0 && ' · ' + data.unknown + ' 个未知'}</span></div>
        <div><span>每小时消耗积分</span><strong>{pool.missing > 0 && pool.perHour ? '至少 ' : ''}{formatCredits(pool.perHour)}</strong>
          <span>{pool.estimated ? '含 ' + fmt(pool.estimated) + ' 笔估算' : '按上游已知实扣'}</span></div>
        <div className="forecast-time-reference"><span>混合流量时间参考</span><div className="forecast-pool-time"><Runway hours={pool.hours} compact /></div>
          <span>{pool.missing ? fmt(pool.missing) + ' 笔无法定价' : '按历史扣分估算，不计周期暂停'}</span></div>
      </div>
      {pool.firstLimit && <details className="forecast-note forecast-warning-reference"><summary>查看可能提前受限的模型（时间参考）</summary>
        <Text type="warning">
          {pool.firstLimit.model}{' '}
          {pool.firstLimit.reason
            ? withRetry(pool.firstLimit.reason, pool.firstLimit.retryAt)
            : pool.firstLimit.quotaOnly
              ? '仅按日额估算，连续使用上限' + duration(pool.firstLimit.hours)
              : '可能提前受限，可连续使用' + duration(pool.firstLimit.hours)}。
        </Text>
        {' '}按已核实账号和近期用量估算。{pool.unranked > 0 && '另有 ' + pool.unranked + ' 个活跃模型资料不足，未参与比较。'}
      </details>}
      {seconds < 60 && <Alert type="warning" showIcon message="日志不足一分钟，可在模拟参数中指定每小时用量。" />}
    </>}
    <div className="forecast-heading">
      <strong>模型余量</strong>
      <Input.Search allowClear aria-label="搜索模型" placeholder="搜索模型" value={search} onChange={e => setSearch(e.target.value)} />
    </div>
    <div className="forecast-tools">
      <span>计价情景</span>
      <Segmented aria-label="计价情景" value={mode} onChange={value => {
        setMode(value); if (value === 'actual') { setOutput(null); setReference(null); }
      }} options={[
        { label: '历史实扣', value: 'actual' }, ...presetHits.map(value => ({ value, label: '缓存 ' + value + '%' })),
        { label: '自定义', value: 'custom' },
      ]} />
      {mode === 'custom' && <InputNumber aria-label="自定义缓存率" addonAfter="%" value={custom} min={0} max={100} precision={1} onChange={setCustom} />}
      <Button onClick={() => setMore(!more)} aria-expanded={more}>
        {more ? '收起参数' : '模拟参数'} {more ? <UpOutlined /> : <DownOutlined />}
      </Button>
    </div>
    {more && <div className="model-cycle-filters">
      <label>每小时总 token<InputNumber value={speed} min={1} max={1e15} onChange={setSpeed} placeholder="按各模型历史速度" /></label>
      <label>模拟输出占比 (%)<InputNumber value={output} min={0} max={100} precision={2} onChange={value => {
        setOutput(value); if (mode === 'actual' && value != null) setMode('custom');
      }} placeholder="按历史，无样本用 10%" /></label>
      <label>模拟无费率时参考<Select allowClear value={reference} onChange={value => {
        setReference(value); if (mode === 'actual' && value) setMode('custom');
      }}
        placeholder="不套用其他价格" options={referenceModels.map(value => ({ value, label: value }))} /></label>
    </div>}
    {simulation && <div className="forecast-simulation" role="status">
      <span><b>模拟中</b> {simulation}</span>
      <Button type="link" size="small" onClick={reset}>恢复历史实扣</Button>
    </div>}
    <div className="forecast-note">单位为 token。今天截止北京时间次日零点，未来 24 小时从快照时刻起算；跨周期总可用按剩余积分估算。各模型共享积分，不能相加。{mode === 'actual' ? '默认按所选窗口的完整成功实扣结构估算。' : '模拟不影响整池概览。'}</div>
    <Table size="small" rowKey="model" pagination={false} dataSource={filtered} loading={!current || current.loading}
      locale={{ emptyText: search.trim() ? '未找到匹配的模型' : '暂无模型' }}
      columns={columns.map(col => ({ ...col, key: col.title, onCell: () => ({ 'data-label': col.title }) }))} />
    {canFold && <Button block type="text" aria-expanded={showAll} onClick={() => setShowAll(!showAll)}>
      {showAll ? <UpOutlined /> : <DownOutlined />}
      {showAll ? '收起' : '显示'}其余 {rows.length - active.length} 个近期无用量的模型
    </Button>}
    {data && <details className="forecast-notes">
      <summary>预测依据与数据范围</summary>
      <p>统计区间 {stamp(data.since)} 至 {stamp(data.now)}{seconds < windowHours * 3600 && '（日志未覆盖完整窗口）'}。{data.stale} 个账号的余额超过 30 分钟未更新。整池按历史扣分估算，不计日额暂停或未来充值。提前受限提示按每个模型各自的观测流量推算，不叠加其他模型对同一账号的扣分。</p>
      <p>当前情景无法确定单价时，按已核实账号的日额和恢复时间推算连续使用上限，积分不足会让时间更短。预计比整池早至少一分钟且显示时长不同时才提醒，当前不可用的模型直接提示。可重试时间不代表届时一定恢复。</p>
      <p>今天可用截止北京时间次日零点，未来 24 小时从快照时刻起算，均不按流速折减。若窗口内重置，重置前的余量需提前用完，不能结转。每个账号合并前后两段额度后，最多计入其积分可买量。截止时刻整点恢复的额度不计入该窗口。</p>
      <p>点值按当前本地周期估计。周期起点不清时，以近期已见用量计算条件范围；范围不表示上游逐笔滚动释放。缺失记录、外部消耗或共享限额会影响范围，不能当成保底；无有限上界也不等于已知免费。未设置周期限额时按不限额估算，不会自动应用历史样本的中位数。</p>
      <p>模型总可用包括有明确恢复时间的限流账号，不含仅知重试时间的账号。当前可支配积分只统计符合条件、未处于账号级冷却且余额已知的账号，已扣除保留积分。模型日额余量只合计当前能使用该模型且有可支配积分的账号，尚未按积分可买量折减。账号解封不会重置模型日额。日额含输入与输出，按上游时间或首次观测后 24 小时重置，记录不完整时可能高估余量。连续使用时间从现在算到首次中断。</p>
      <p>按固定速度优先消耗即将重置的日额，最多推演 90 天。只计已核实账号扣除保留积分后的余额，限流账号在已知恢复时间后计入。密钥分组、积分到期或新限流可能缩短可用时间。</p>
      <p>默认历史实扣情景直接采用所选窗口内成功、用量和实扣完整样本的综合成本，包含缓存状态未知的样本。已知样本缓存率仅看缓存读取量已知的输入，不能代表所有请求；手动缓存模拟使用三项费率和输出比例。样本少、价格变化或跨峰谷时段可能产生偏差。</p>
    </details>}
    <Drawer open={!!details} title={details?.model} width={900} onClose={() => setSelected(null)}>
      {details && <ModelDetails row={details} custom={custom} now={data.now} assumptions={assumptions}
        onEdit={() => { setSelected(null); setEditor(details); }} />}
    </Drawer>
    {editor && <ForecastEditor row={editor} api={api} onClose={() => setEditor(null)} onSaved={() => { setEditor(null); refresh(); }} />}
  </div>;
}
