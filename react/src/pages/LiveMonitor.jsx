import React, { useEffect, useId, useMemo, useRef, useState } from 'react';
import { buildLiveSeries, findLivePoint, liveScale, liveValue, liveWindow, LIVE_RANGES } from '../lib/liveCharts.js';
import './liveMonitor.css';

const EMPTY_POINTS = [];
const STATUS_LABELS = {
  connecting: '正在连接',
  live: '实时更新',
  reconnecting: '正在重连',
  offline: '连接中断',
};

const BLUE = '#356ae6';
const INDIGO = '#6952bc';
const TEAL = '#087d75';
const GREEN = '#16805b';
const RED = '#c64056';
const AMBER = '#a85c18';

const METRICS = [
  {
    field: 'current_concurrency', title: '当前并发', unit: '个请求', kind: 'integer',
    series: [{ field: 'current_concurrency', label: '在途请求', color: BLUE }],
  },
  {
    field: 'rpm', title: '请求速率 · RPM', unit: '请求/分', kind: 'integer',
    series: [{ field: 'rpm', label: '请求速率', color: INDIGO }],
    details: '按请求开始时间计数',
  },
  {
    field: 'tpm', title: 'Token 吞吐 · TPM', unit: 'token/分', kind: 'integer',
    series: [{ field: 'tpm', label: 'Token 吞吐', color: TEAL }],
    details: [{ field: 'input_tokens', label: '输入' }, { field: 'output_tokens', label: '输出' }],
  },
  {
    field: 'avg_ttfb_ms', title: '平均首 token 延迟', unit: 'ms', kind: 'duration',
    series: [{ field: 'avg_ttfb_ms', label: '首 token 延迟', color: TEAL }],
    details: '仅统计已收到首 token 的请求',
  },
  {
    field: 'avg_latency_ms', title: '平均响应耗时', unit: 'ms', kind: 'duration',
    series: [{ field: 'avg_latency_ms', label: '响应耗时', color: INDIGO }],
    details: '按请求完成时间统计',
  },
  {
    field: 'cache_rate', title: '缓存命中率', unit: '%', kind: 'percent',
    series: [{ field: 'cache_rate', label: '缓存命中率', color: BLUE }],
    details: '按已报告缓存信息的输入 token 计算',
  },
  {
    field: 'completed', title: '已完成请求', unit: '个请求', kind: 'integer',
    series: [
      { field: 'successes', label: '成功', color: GREEN },
      { field: 'failures', label: '失败', color: RED, dashed: true },
    ],
    details: 'series',
  },
  {
    field: 'success_rate', title: '请求成功率', unit: '%', kind: 'percent',
    series: [
      { field: 'success_rate', label: '成功率', color: GREEN },
      { field: 'failure_rate', label: '失败率', color: RED, dashed: true },
    ],
    details: 'series',
  },
  {
    field: 'credits_consumed', title: 'WorkBuddy 积分消耗', unit: '积分', kind: 'credits',
    series: [{ field: 'credits_consumed', label: '已知积分', color: AMBER }],
    details: 'credits',
  },
];

const integerFormat = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 0 });
const fractionalFormat = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 2 });
const creditFormat = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 4 });
const compactFormat = new Intl.NumberFormat('zh-CN', { notation: 'compact', maximumFractionDigits: 1 });
const axisFormat = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 4 });
const clockFormat = new Intl.DateTimeFormat('zh-CN', { hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23' });
const hourFormat = new Intl.DateTimeFormat('zh-CN', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' });
const dateFormat = new Intl.DateTimeFormat('zh-CN', {
  year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
});

function formattedValue(value, kind) {
  if (value == null) return '—';
  if (kind === 'credits') return value > 0 && value < 0.0001 ? '<0.0001' : creditFormat.format(value);
  return (kind === 'integer' ? integerFormat : fractionalFormat).format(value);
}

function axisLabel(value) {
  if (value > 0 && value < 0.001) return value.toExponential(1);
  return (value >= 10000 ? compactFormat : axisFormat).format(value);
}

function drawPlot(canvas, width, height, series, max, startAt, seconds) {
  const scale = Math.min(window.devicePixelRatio || 1, 2);
  const physicalWidth = Math.round(width * scale);
  const physicalHeight = Math.round(height * scale);
  if (canvas.width !== physicalWidth) canvas.width = physicalWidth;
  if (canvas.height !== physicalHeight) canvas.height = physicalHeight;
  const context = canvas.getContext('2d');
  if (!context) return;
  context.setTransform(physicalWidth / width, 0, 0, physicalHeight / height, 0, 0);
  context.clearRect(0, 0, width, height);
  if (max == null) return;

  const x = at => 2 + (at - startAt) / seconds * (width - 4);
  const y = value => 2 + (1 - value / max) * (height - 4);
  context.lineWidth = 1.8;
  context.lineCap = 'round';
  context.lineJoin = 'round';
  for (const { segments, color, dashed } of series) {
    context.strokeStyle = color;
    context.fillStyle = color;
    context.setLineDash(dashed ? [5, 4] : []);
    context.beginPath();
    for (const segment of segments) {
      const first = segment[0];
      context.moveTo(x(first.at), y(first.value));
      for (let index = 1; index < segment.length; index += 1) {
        const point = segment[index];
        context.lineTo(x(point.at), y(point.value));
      }
    }
    context.stroke();
    context.beginPath();
    for (const segment of segments) {
      if (segment.length !== 1) continue;
      const first = segment[0];
      const left = x(first.at);
      const top = y(first.value);
      context.moveTo(left + 2, top);
      context.arc(left, top, 2, 0, Math.PI * 2);
    }
    context.fill();
  }
}

function Plot({ metric, plot, seconds }) {
  const { startAt, endAt, samples } = plot;
  const canvasRef = useRef(null);
  const plotRef = useRef(null);
  const [size, setSize] = useState({ width: 0, height: 0 });
  const [inspection, setInspection] = useState(null);
  const { width, height } = size;
  const hasTime = endAt != null;
  const series = useMemo(() => metric.series.map(line => ({
    ...line, ...buildLiveSeries(samples, line.field, startAt, endAt, Math.min(width, 480)),
  })), [metric, samples, startAt, endAt, width]);
  const peaks = series.map(line => line.max).filter(value => value != null);
  const ticks = liveScale(peaks.length ? Math.max(...peaks) : null, metric.kind);
  const max = ticks[0];

  useEffect(() => {
    const target = plotRef.current;
    function resize({ width, height }) {
      const next = { width: Math.round(width), height: Math.round(height) };
      setSize(previous => previous.width === next.width && previous.height === next.height ? previous : next);
    }
    resize(target.getBoundingClientRect());
    const observer = new ResizeObserver(([entry]) => resize(entry.contentRect));
    observer.observe(target);
    return () => observer.disconnect();
  }, []);

  useEffect(() => {
    if (width && height) drawPlot(canvasRef.current, width, height, series, max, startAt, seconds);
  }, [width, height, series, max, startAt, seconds]);

  const inspecting = inspection && inspection.at >= startAt && inspection.at <= endAt && hasTime;
  const fraction = inspecting ? (inspection.at - startAt) / seconds : 0;
  const point = inspecting ? findLivePoint(samples, inspection.at) : null;
  const pointTime = inspecting ? clockFormat.format(inspection.at * 1000) : '';
  const inspectValue = field => formattedValue(liveValue(point, field), metric.kind);

  function inspectPointer(event) {
    if (!hasTime || event.pointerType === 'touch') return;
    const rect = event.currentTarget.getBoundingClientRect();
    const position = Math.min(1, Math.max(0, (event.clientX - rect.left) / rect.width));
    const at = startAt + Math.round(position * seconds);
    setInspection(current => current?.at === at && !current.keyboard ? current : { at, keyboard: false });
  }

  function inspectKeyboard(event) {
    if (!hasTime) return;
    let at = inspecting ? inspection.at : endAt;
    switch (event.key) {
      case 'ArrowLeft': at = Math.max(startAt, at - 1); break;
      case 'ArrowRight': at = Math.min(endAt, at + 1); break;
      case 'Home': at = startAt; break;
      case 'End': at = endAt; break;
      case 'Escape': setInspection(null); return;
      default: return;
    }
    event.preventDefault();
    setInspection({ at, keyboard: true });
  }

  const timeFormat = seconds >= 3600 ? hourFormat : clockFormat;
  return (
    <div className="wb-live-chart">
      <div className="wb-live-axis-y" aria-hidden="true">
        {ticks.map(value => <span key={value}>{axisLabel(value)}</span>)}
      </div>
      <div
        className="wb-live-plot"
        ref={plotRef}
        role="group"
        tabIndex={peaks.length ? 0 : undefined}
        aria-label={metric.title + '趋势' + (peaks.length ? '。使用左右方向键查看采样。' : '')}
        onPointerMove={inspectPointer}
        onPointerLeave={() => setInspection(current => current?.keyboard ? current : null)}
        onKeyDown={inspectKeyboard}
        onBlur={() => setInspection(null)}
      >
        <canvas ref={canvasRef} aria-hidden="true" />
        {!peaks.length && <span className="wb-live-no-samples">{hasTime ? '暂无该指标采样' : '等待实时采样'}</span>}
        {inspecting && (
          <>
            <span className="wb-live-crosshair" style={{ left: (fraction * 100) + '%' }} aria-hidden="true" />
            <div
              className={'wb-live-tooltip' + (fraction > 0.5 ? ' wb-live-tooltip-left' : '')}
              aria-hidden={!inspection.keyboard}
              aria-live={inspection.keyboard ? 'polite' : 'off'}
            >
              <strong>{pointTime}</strong>
              {point && metric.series.map(line => (
                <span key={line.field}>{line.label} {inspectValue(line.field)}{liveValue(point, line.field) != null ? ' ' + metric.unit : ''}</span>
              ))}
              {!point && <span>暂无采样</span>}
            </div>
          </>
        )}
      </div>
      <div className="wb-live-axis-x" aria-hidden="true">
        {hasTime && [0, 0.5, 1].map(fraction => (
          <span key={fraction}>{timeFormat.format((startAt + seconds * fraction) * 1000)}</span>
        ))}
      </div>
    </div>
  );
}

function MetricDetails({ metric, point }) {
  const { details, kind, series } = metric;
  if (details === 'series') {
    return (
      <div className="wb-live-details">
        {series.map(line => {
          const value = liveValue(point, line.field);
          return (
            <span className="wb-live-legend" key={line.field}>
              <i style={{ '--wb-live-series': line.color }} className={line.dashed ? 'wb-live-dashed' : undefined} aria-hidden="true" />
              {line.label} <strong>{formattedValue(value, kind)}{kind === 'percent' && value != null ? '%' : ''}</strong>
            </span>
          );
        })}
      </div>
    );
  }
  if (details === 'credits') {
    const unknown = liveValue(point, 'credit_unknown_requests');
    const completed = liveValue(point, 'completed');
    return (
      <div className="wb-live-details">
        <span>已知消耗（含估算）</span>
        {unknown != null && completed != null && <span>已知 {integerFormat.format(Math.max(0, completed - unknown))} 条 · 未知 {integerFormat.format(unknown)} 条</span>}
      </div>
    );
  }
  return (
    <div className="wb-live-details">
      {Array.isArray(details) ? details.map(({ field, label }) => (
        <span key={field}>{label} <strong>{formattedValue(liveValue(point, field), 'integer')}</strong> token</span>
      )) : details}
    </div>
  );
}

function MetricCard({ metric, point, plot, seconds }) {
  const value = liveValue(point, metric.field);
  return (
    <article className="wb-live-card">
      <h3>{metric.title}</h3>
      <div className="wb-live-value">
        <strong>{formattedValue(value, metric.kind)}</strong>
        <span>{metric.unit}</span>
      </div>
      <Plot metric={metric} plot={plot} seconds={seconds} />
      <MetricDetails metric={metric} point={point} />
    </article>
  );
}

export default function LiveMonitor({ points = EMPTY_POINTS, status = 'connecting', updatedAt }) {
  const [seconds, setSeconds] = useState(300);
  const rangeId = useId();
  const point = points.at(-1);
  const updateTime = updatedAt ?? point?.at;
  const plot = useMemo(() => liveWindow(points, seconds), [points, seconds]);
  const statusLabel = STATUS_LABELS[status] || STATUS_LABELS.offline;

  return (
    <section className="wb-live" aria-label="实时指标">
      <header className="wb-live-toolbar">
        <div>
          <div className="wb-live-feed">
            <span className={'wb-live-status wb-live-status-' + status} role="status">{statusLabel}</span>
            {updateTime != null && (
              <span>
                最后更新 <time dateTime={new Date(updateTime * 1000).toISOString()}>{dateFormat.format(updateTime * 1000)}</time>
              </span>
            )}
            {point && status !== 'live' && <span>保留上次采样</span>}
          </div>
          <p>每秒采样。并发取秒末值，其他指标统计最近 60 秒。首 token 按上游首个数据帧计时，用量在请求结束后计入。</p>
        </div>
        <fieldset className="wb-live-ranges">
          <legend>趋势范围</legend>
          <div className="wb-live-range-options">
            {LIVE_RANGES.map(range => (
              <label key={range.seconds}>
                <input
                  type="radio"
                  name={rangeId}
                  value={range.seconds}
                  checked={seconds === range.seconds}
                  onChange={() => setSeconds(range.seconds)}
                />
                <span>{range.label}</span>
              </label>
            ))}
          </div>
        </fieldset>
      </header>
      <div className="wb-live-grid">
        {METRICS.map(metric => <MetricCard key={metric.field} metric={metric} point={point} plot={plot} seconds={seconds} />)}
      </div>
    </section>
  );
}

