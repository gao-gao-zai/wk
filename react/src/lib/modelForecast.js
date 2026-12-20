// WorkBuddy reference scenarios in credits per million tokens (uncached
// input, cached input, output). Historical observations, not official prices.
// Scale all three together using *only* matching, upstream-priced requests.
const profiles = new Map([
  ['deepseek-v4.1-flash', [36.285, 0.726, 145.154]],
  ['deepseek-v4-pro', [163.25, 5.44, 489.74]],
  ['glm-5.3-flash', [18.92, 5.44, 66.21]],
  ['glm-5.3', [196.84, 49.21, 688.95]],
  ['glm-5.4', [203.2, 50.8, 711.2]],
  ['kimi-k3.1-pro', [400.83, 40.08, 2096.67]],
  ['kimi-k3', [601.15, 60.12, 3005.75]],
  ['kimi-k2.6', [139.24, 23.56, 578.39]],
  ['minimax-m3.1-flash', [28.78, 2.88, 115.13]],
  ['minimax-m3', [61.83, 12.37, 247.31]],
  ['minimax-m4', [179.81, 10.79, 719.25]],
]);

export const referenceModels = [...profiles.keys()];
export const horizon = 90 * 24;
const epsilon = 1e-9;
export const presetHits = [0, 50, 80, 90, 95, 100];

export function comparisonHits(observed, custom) {
  const hits = observed == null ? [] : [observed];
  const choices = [...presetHits, custom].filter(n => n != null).sort((a, b) => a - b);
  for (const n of choices) {
    // Only merge arithmetic round-off. A near-100% observation can still cost credits.
    const hit = n / 100;
    if (!hits.some(h => sameHit(h, hit))) hits.push(hit);
  }
  return hits;
}

export function sameHit(a, b) {
  return a != null && b != null && (a === b ||
    (a > 0 && b > 0 && a < 1 && b < 1 && Math.abs(a - b) <= Number.EPSILON));
}

export function hasActivity({ sample }) {
  return sample.requests > 0 || sample.total > 0 || sample.credits > 0;
}

export function runwayLevel(hours) {
  if (!Number.isFinite(hours)) return null;
  if (hours <= 0) return 'empty';
  return hours < 1 ? 'critical' : hours < 6 ? 'warning' : null;
}

// Keep the warning threshold and the duration actually shown in sync.
export function forecastDuration(hours) {
  if (hours == null) return '暂无估计';
  if (hours > horizon) return '超过 90 天';
  if (hours === 0) return '已用完';
  if (hours < 1 / 60) return '不足 1 分钟';
  if (hours < 1) return '约 ' + Math.round(hours * 60) + ' 分钟';
  const days = hours >= 24;
  const amount = (days ? hours / 24 : hours).toLocaleString('zh-CN', { maximumFractionDigits: 1 });
  return '约 ' + amount + (days ? ' 天' : ' 小时');
}

export function formatCredits(value) {
  if (!Number.isFinite(value)) return '—';
  if (value > 0 && value < 0.0001) return '<0.0001';
  return value.toLocaleString('zh-CN', { maximumFractionDigits: 4 });
}

export function forecastPrices(row) {
  if (Array.isArray(row.rates) && row.rates.length === 3 && row.rates.every(n => Number.isFinite(n) && n >= 0)) {
    return { rates: row.rates, source: '手动费率', manualRates: true };
  }
  const s = row.sample;
  const ref = profiles.get(row.model);
  // Unknown models use tentative price ratios only. Never scale the rates
  // using credits from requests outside the known-cache calibration sample.
  const base = ref || [1, 0.1, 4];
  const weight = (s.paid_input - s.paid_cached) * base[0] + s.paid_cached * base[1] + s.paid_output * base[2];
  if (weight > 0 && s.paid_credits > 0 && s.paid_requests > 0) {
    return {
      rates: base.map(x => x * (1e6 * s.paid_credits / weight)),
      source: ref ? '实扣校准' : '实扣校准 · 假设费率比 1 / 0.1 / 4',
      tentative: !ref || s.paid_credits < 0.1 || s.paid_requests < 10,
    };
  }
  return ref ? { rates: ref, source: '历史参考价', tentative: true } : { rates: null, source: '请填写费率' };
}

export function forecastBasis(row, seconds, speed = null, outputPct = null, reference = null) {
  const s = row.sample;
  const observed = s.input + s.output;
  const pricing = forecastPrices(row);
  if (!pricing.rates && reference && profiles.has(reference)) {
    pricing.rates = profiles.get(reference);
    pricing.source = '仅模拟 · 参考 ' + reference;
    pricing.hypothetical = true;
  }
  return {
    ...pricing,
    actualPrice: s.actual_tokens > 0 && Number.isFinite(s.actual_credits) && s.actual_credits >= 0
      ? s.actual_credits * 1e6 / s.actual_tokens : null,
    actualRequests: s.actual_requests || 0,
    hit: s.known_input > 0 ? s.cached / s.known_input : null,
    coverage: s.input > 0 ? s.known_input / s.input : null,
    output: outputPct == null ? (observed > 0 ? s.output / observed : 0.1) : outputPct / 100,
    speed: speed ?? (seconds >= 60 ? s.total * 3600 / seconds : 0),
  };
}

// One model, constant demand. Consume the earliest expiring active quota
// first. A wait never spends points and a reset replaces unused daily tokens.
// Jump between events, never iterate by token or second.
function timeline(accounts, cap, speed, now, free) {
  if (!(speed > 0)) return { hours: null, creditHours: null };
  let elapsed = 0, gap = null;
  const active = accounts.filter(a => a.budget > 0).map(a => ({
    budget: a.budget, left: a.left,
    ready: Math.max(0, ((a.available_at || now) - now) / 3600),
    end: cap && a.ends_at > now ? (a.ends_at - now) / 3600 : Infinity,
  }));
  if (!active.length) return { hours: 0, creditHours: 0 };
  // Uncapped or entirely credit-limited. No daily threshold can bind.
  if (active.every(a => a.left >= a.budget)) {
    if (active.every(a => a.ready === 0)) {
      const hours = active.reduce((sum, a) => sum + a.budget, 0) / speed;
      return { hours, creditHours: hours };
    }
    for (const a of active.sort((a, b) => a.ready - b.ready)) {
      if (a.ready > elapsed + epsilon) gap ??= elapsed;
      elapsed = Math.max(elapsed, a.ready) + a.budget / speed;
    }
    return { hours: gap ?? elapsed, creditHours: free ? Infinity : elapsed };
  }
  // Store earliest first-use or reset at the tail. A single event changes
  // just one account, so avoid rescanning the entire pool per activation.
  const ready = [], waiting = [];
  const beyond = free || active.some(a => a.budget > a.left + cap * (horizon / 24));
  function enqueue(a) {
    if (a.end <= elapsed + epsilon) {
      // An expired account stays idle until its next use starts a new window.
      a.end = Infinity;
      a.left = cap;
    }
    const wake = Math.max(a.ready, a.left > 0 ? 0 : a.end);
    const queue = wake > elapsed + epsilon ? waiting : ready;
    a.event = queue === waiting ? wake : a.end;
    let lo = 0, hi = queue.length;
    while (lo < hi) {
      const mid = (lo + hi) >>> 1, other = queue[mid];
      if (other.event > a.event || (other.event === a.event && other.order > a.order)) lo = mid + 1;
      else hi = mid;
    }
    queue.splice(lo, 0, a);
  }
  active.forEach((a, i) => { a.order = i; enqueue(a); });
  while (elapsed < horizon && (ready.length || waiting.length)) {
    while (waiting.length && waiting.at(-1).event <= elapsed + epsilon) enqueue(waiting.pop());
    if (!ready.length) {
      gap ??= elapsed;
      if (beyond) break;
      elapsed = waiting.at(-1).event;
      continue;
    }
    const a = ready.pop();
    if (a.end <= elapsed + epsilon) {
      enqueue(a);
      continue;
    }
    // No existing cycle means its first 24h window begins at first use.
    if (!Number.isFinite(a.end)) a.end = elapsed + 24;
    const until = Math.min(a.end, waiting.at(-1)?.event ?? Infinity, horizon);
    const available = Math.min(a.budget, a.left);
    const amount = Math.min(available, (until - elapsed) * speed);
    a.budget -= amount;
    a.left -= amount;
    elapsed = amount === available ? elapsed + amount / speed : until;
    if (a.budget > 0) enqueue(a);
  }
  const end = ready.length || waiting.length ? Infinity : elapsed;
  return { hours: gap ?? end, creditHours: end };
}

// Snapshot times are Unix seconds. The reporting day is UTC+8, independent
// of the browser's timezone. Account cycles still reset at their own times.
export function nextBeijingMidnight(now) {
  const offset = 8 * 3600;
  return (Math.floor((now + offset) / 86400) + 1) * 86400 - offset;
}

// Re-read the server snapshot at a boundary rather than rolling a stale
// balance forward locally. Hidden rows can still affect the next event.
export function nextForecastRefresh({ now, models }) {
  let next = nextBeijingMidnight(now);
  const consider = at => {
    if (at > now && at < next) next = at;
  };
  for (const row of models) {
    consider(row.reset_at);
    consider(row.retry_at);
    for (const group of [row.accounts, row.recovering || []]) {
      for (const account of group) {
        consider(account.available_at);
        if (row.daily_tokens) consider(account.ends_at);
      }
    }
  }
  return next;
}

// Capacity ignores throughput. The deadline is strictly excluded.
function quotaWindow(account, cap, left, now, deadline) {
  const ready = Math.max(now, account.available_at || now);
  if (ready >= deadline) return 0;
  if (!cap) return Infinity;
  const reset = account.ends_at;
  if (!(reset > now && reset < deadline)) return left;
  return (ready < reset ? left : 0) + cap;
}

function quotaBounds(account, cap, left, now, deadline = null) {
  const ready = Math.max(now, account.available_at || now);
  if (deadline == null ? ready > now : ready >= deadline) return [0, 0];
  if (!cap) return [Infinity, Infinity];
  const source = account.cycle_source;
  // Missing provenance keeps old snapshots compatible, with reduced confidence.
  if (!source || source === 'anchored' || source === 'unused' || source === 'upstream') {
    const quota = deadline == null ? left : quotaWindow(account, cap, left, now, deadline);
    return [quota, quota];
  }
  const complete = Number.isFinite(account.history_24h) && account.history_24h >= 0 &&
    Number.isFinite(account.history_today) && account.history_today >= 0 &&
    account.history_today <= account.history_24h;
  if (!complete) return [0, deadline == null ? cap : 2 * cap];
  if (deadline == null) return [Math.max(0, cap - account.history_24h), cap];
  // Historical totals bound capacity; they are not a sliding release schedule.
  const history = deadline === now + 86400 ? 0 : account.history_today;
  const remaining = Math.max(0, cap - history);
  return [remaining, cap + remaining];
}

export function forecastAt(row, basis, hit, now, actual = false) {
  const { rates, output, speed } = basis;
  // The actual scenario deliberately needs neither a cache hit nor tariff ratios.
  // Explicit custom structure and manual tariffs use the simulation path.
  const actualCost = actual;
  const scenarioPrice = rates && hit != null && hit >= 0 && hit <= 1 && output >= 0 && output <= 1
    ? (1 - output) * ((1 - hit) * rates[0] + hit * rates[1]) + output * rates[2]
    : null;
  const candidate = actualCost ? basis.actualPrice : scenarioPrice;
  const price = Number.isFinite(candidate) && candidate >= 0 ? candidate : null;
  const cap = row.daily_tokens > 0 ? row.daily_tokens : 0;
  const midnight = nextBeijingMidnight(now), next24 = now + 86400;
  let todayTokens = 0, next24Tokens = 0, hasNowQuota = false, hasTodayQuota = false, hasNext24Quota = false;
  let tokens = 0, credits = 0, creditTokens = 0, dailyLeft = 0, capped = 0, nextCycle = 0;
  let nowLow = 0, nowHigh = 0, todayLow = 0, todayHigh = 0, next24Low = 0, next24High = 0;
  let readyCredits = 0, creditBound = 0, quotaBound = 0;
  let availableCount = 0, availableCredits = 0, dailyExhausted = 0;
  let confidence = (!actualCost && (basis.tentative || basis.hypothetical)) || !cap ? 'medium' : 'high';
  const accounts = [];
  for (const original of [...row.accounts, ...(row.recovering || [])]) {
    if (!(original.credits > 0)) continue;
    const a = original.cycle_source === 'upstream' && original.ends_at > now
      ? { ...original, available_at: Math.max(original.available_at || 0, original.ends_at) } : original;
    const untrusted = a.cycle_source && !['anchored', 'unused', 'upstream'].includes(a.cycle_source);
    const expired = a.ends_at > 0 && a.ends_at <= now;
    let left = cap ? Math.max(0, cap - (expired ? 0 : a.used || 0)) : Infinity;
    if (untrusted && !(a.available_at > now)) {
      const [low, high] = quotaBounds(a, cap, left, now);
      left = Math.max(low, Math.min(left, high));
    }
    const budget = price > 0 ? Math.floor(a.credits * 1e6 / price) : price === 0 ? Infinity : null;
    // Only the auxiliary quota timeline may ignore unknown spending.
    accounts.push({ ...a, budget: budget ?? Infinity, left });
    credits += a.credits;
    const today = quotaWindow(a, cap, left, now, midnight);
    const future = quotaWindow(a, cap, left, now, next24);
    if (today > 0) hasTodayQuota = true;
    if (future > 0) hasNext24Quota = true;
    const bounds = [null, midnight, next24].map(deadline => {
      const [low, high] = quotaBounds(a, cap, left, now, deadline);
      return budget == null ? [0, high] : [Math.min(budget, low), Math.min(budget, high)];
    });
    nowLow += bounds[0][0]; nowHigh += bounds[0][1];
    todayLow += bounds[1][0]; todayHigh += bounds[1][1];
    next24Low += bounds[2][0]; next24High += bounds[2][1];
    const point = (quota, index) => {
      const local = Math.min(quota, budget);
      // Keep a provisional local cycle inside the independently derived bounds.
      return untrusted ? Math.max(bounds[index][0], Math.min(local, bounds[index][1])) : local;
    };
    if (budget != null) {
      creditTokens += budget;
      // A new quota never creates a new balance.
      todayTokens += point(today, 1);
      next24Tokens += point(future, 2);
    }
    if (quotaBounds(a, cap, left, now)[1] > 0) hasNowQuota = true;
    if (untrusted && quotaBounds(a, cap, left, now, midnight)[1] > 0) hasTodayQuota = true;
    if (untrusted && quotaBounds(a, cap, left, now, next24)[1] > 0) hasNext24Quota = true;
    if (untrusted && bounds.some(([low, high]) => low !== high)) confidence = 'low';
    else if (!a.cycle_source && confidence === 'high') confidence = 'medium';
    if (a.in_flight) confidence = 'low';
    if (a.available_at > now) continue;
    readyCredits += a.credits;
    dailyLeft += left;
    if (left === 0) dailyExhausted++;
    if (left > 0 && budget > 0) {
      availableCount++;
      availableCredits += a.credits;
    }
    if (cap && a.ends_at > now && (!nextCycle || a.ends_at < nextCycle)) nextCycle = a.ends_at;
    if (budget != null) {
      tokens += point(left, 0);
      if (left < budget) { capped++; quotaBound++; }
      else if (budget !== Infinity) creditBound++;
    }
  }
  const uncertain = row.unknown > 0 || row.unverified > 0;
  const noCapacity = !readyCredits || !hasNowQuota;
  function estimate(amount, hasQuota) {
    if (!hasQuota) return uncertain ? null : 0;
    if (price == null || (amount === 0 && uncertain)) return null;
    return amount;
  }
  tokens = estimate(tokens, !noCapacity);
  todayTokens = estimate(todayTokens, hasTodayQuota);
  next24Tokens = estimate(next24Tokens, hasNext24Quota);
  const cost = amount => amount == null ? null : amount === 0 || price === 0 ? 0 : amount * price / 1e6;
  // A retry hint never promises eligibility or a fresh quota.
  const pendingRetry = row.retry_only > 0;
  if (pendingRetry && (!row.retry_at || row.retry_at < midnight)) {
    if (todayTokens === 0) todayTokens = null;
    todayHigh = null;
  }
  if (pendingRetry && (!row.retry_at || row.retry_at < next24)) {
    if (next24Tokens === 0) next24Tokens = null;
    next24High = null;
  }
  if (uncertain) nowHigh = todayHigh = next24High = null;
  if (uncertain || pendingRetry || row.stale > 0 || price == null) confidence = 'low';
  else if (actualCost && !(basis.actualRequests >= 10) && confidence === 'high') confidence = 'medium';
  const quotaOnly = price == null && cap > 0 && !noCapacity;
  const times = !accounts.length || (price == null && !quotaOnly)
    ? { hours: null, creditHours: null }
    : timeline(accounts, cap, speed, now, quotaOnly || price === 0);
  return {
    price, tokens, credits, capped, nextCycle, uncertain,
    actualCost, confidence, creditBound, quotaBound,
    nowLow, nowHigh, todayLow, todayHigh, next24Low, next24High,
    next24Tokens, next24Cost: cost(next24Tokens),
    availableCount: price == null && !noCapacity ? null : availableCount,
    availableCredits: price == null && !noCapacity ? null : availableCredits,
    dailyExhausted,
    dailyLeft: cap && (readyCredits || (!uncertain && !pendingRetry)) ? dailyLeft : null,
    todayTokens, currentCost: cost(tokens), todayCost: cost(todayTokens),
    creditTokens: pendingRetry && !creditTokens ? null : estimate(creditTokens, accounts.length > 0),
    hours: tokens === 0 ? 0 : tokens == null ? null : times.hours,
    quotaHours: quotaOnly && Number.isFinite(times.hours) ? times.hours : null,
    creditHours: quotaOnly || (times.creditHours === 0 && (uncertain || pendingRetry)) ? null : times.creditHours,
  };
}
// A temporary cooldown, a depleted daily allowance and a credit shortage
// can all produce zero tokens. Preserve the distinction in every view.
export function unavailableReason(row, result) {
  if (result.tokens !== 0) return null;
  const limited = row.retry_only || row.limited || row.recovering?.length;
  if (!row.accounts.length) {
    if (limited) return '账号限流中';
    return row.exhausted ? '可支配积分不足' : '暂无可用账号';
  }
  const reason = row.daily_tokens && result.dailyLeft === 0 ? '本周期日额已用完' : '可支配积分不足';
  return limited ? '部分账号限流，其余账号' + reason : reason;
}

function earlierThanPool(limit, hours) {
  if (!limit) return false;
  // Current blocks are observable without a complete pool burn rate.
  if (limit.hours === 0) return true;
  // Whole-token budgets and floating point rates can differ by milliseconds.
  return hours != null && hours - limit.hours + epsilon >= 1 / 60 &&
    forecastDuration(limit.hours) !== forecastDuration(hours);
}

// Real charges (including those without usage) count exactly once. Only
// fully itemized, unpriced successes may be estimated. Never use a
// temporary reference model to fill gaps in the mixed-traffic estimate.
export function poolRunway(data) {
  const seconds = data.now - data.since;
  let spent = 0, estimated = 0, missing = 0;
  let firstLimit = null, unranked = 0;
  for (const row of data.models) {
    const s = row.sample;
    // Compare each model independently at its observed rate. These rows can
    // share accounts, so never sum their balances or simulate a new routing policy.
    if (s.total > 0) {
      const basis = forecastBasis(row, seconds);
      // Older snapshots predate the explicit complete-charge sample.
      const result = forecastAt(row, basis, basis.hit, data.now, Object.hasOwn(s, 'actual_tokens'));
      const hours = result.hours ?? result.quotaHours;
      if (hours == null) unranked++;
      if (Number.isFinite(hours) && hours <= horizon && (!firstLimit || hours < firstLimit.hours)) {
        firstLimit = { model: row.model, hours };
        if (result.quotaHours != null) firstLimit.quotaOnly = true;
        if (hours === 0) {
          firstLimit.reason = unavailableReason(row, result);
          if (row.retry_at > data.now) firstLimit.retryAt = row.retry_at;
        }
      }
    }
    spent += s.credits;
    missing += s.missing_requests || 0;
    if (!s.unpriced_requests) continue;
    const { rates } = forecastPrices(row);
    if (!rates) { missing += s.unpriced_requests; continue; }
    const input = s.unpriced_input, cached = s.unpriced_cached, out = s.unpriced_output;
    spent += ((input - cached) * rates[0] + cached * rates[1] + out * rates[2]) / 1e6;
    estimated += s.unpriced_requests;
  }
  const perHour = seconds >= 60 && spent > 0 ? spent * 3600 / seconds : null;
  const usable = data.known > 0 && (data.credits > 0 || !data.unknown);
  const hours = perHour && !missing && usable ? data.credits / perHour : null;
  return { estimated, missing, perHour, hours, unranked, firstLimit: earlierThanPool(firstLimit, hours) ? firstLimit : null };
}
