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
export const presetHits = [0, 50, 90];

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

export function forecastPrices(row) {
  if (row.rates) return { rates: row.rates, source: '手动费率' };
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
      a.end += 24 * (Math.floor((elapsed + epsilon - a.end) / 24) + 1);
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

function quotaToday(account, cap, left, now, midnight) {
  const ready = Math.max(now, account.available_at || now);
  if (ready >= midnight) return 0;
  if (!cap) return Infinity;
  // At most one reset fits before midnight. The current window can only
  // contribute if the account is usable before that reset.
  const reset = account.ends_at;
  if (!(reset > now && reset < midnight)) return left;
  return (ready < reset ? left : 0) + cap;
}

export function forecastAt(row, basis, hit, now) {
  const { rates, output, speed } = basis;
  const price = rates && hit != null
    ? (1 - output) * ((1 - hit) * rates[0] + hit * rates[1]) + output * rates[2]
    : null;
  const cap = row.daily_tokens;
  const midnight = nextBeijingMidnight(now);
  let todayTokens = 0, hasTodayQuota = false;
  let tokens = 0, credits = 0, creditTokens = 0, dailyLeft = 0, capped = 0, nextCycle = 0;
  let readyCredits = 0;
  let availableCount = 0, availableCredits = 0, dailyExhausted = 0;
  const accounts = [];
  for (const a of [...row.accounts, ...(row.recovering || [])]) {
    if (!(a.credits > 0)) continue;
    const expired = a.ends_at > 0 && a.ends_at <= now;
    const left = cap ? Math.max(0, cap - (expired ? 0 : a.used || 0)) : Infinity;
    const budget = price > 0 ? Math.floor(a.credits * 1e6 / price) : price === 0 ? Infinity : null;
    accounts.push({ ...a, budget, left });
    credits += a.credits;
    const today = quotaToday(a, cap, left, now, midnight);
    if (today > 0) hasTodayQuota = true;
    if (budget != null) {
      creditTokens += budget;
      // A reset replenishes the daily quota, never the credit balance.
      todayTokens += Math.min(today, budget);
    }
    if (a.available_at > now) continue;
    readyCredits += a.credits;
    dailyLeft += left;
    // Keep depleted accounts in the timeline for later resets, but never
    // include their balance in the number immediately usable by this model.
    if (left === 0) dailyExhausted++;
    if (left > 0 && budget > 0) {
      availableCount++;
      availableCredits += a.credits;
    }
    if (cap && a.ends_at > now && (!nextCycle || a.ends_at < nextCycle)) nextCycle = a.ends_at;
    if (budget != null) {
      tokens += Math.min(left, budget);
      if (left < budget) capped++;
    }
  }
  const uncertain = row.unknown > 0 || row.unverified > 0;
  const noCapacity = !readyCredits || dailyLeft === 0;
  function estimate(amount, hasQuota) {
    if (!hasQuota) return uncertain ? null : 0;
    if (price == null || (amount === 0 && uncertain)) return null;
    return amount;
  }
  tokens = estimate(tokens, !noCapacity);
  const times = price == null || !accounts.length
    ? { hours: null, creditHours: null }
    : timeline(accounts, cap, speed, now, price === 0);
  return {
    price, tokens, credits, capped, nextCycle, uncertain,
    availableCount: price == null && !noCapacity ? null : availableCount,
    availableCredits: price == null && !noCapacity ? null : availableCredits,
    dailyExhausted,
    dailyLeft: cap && (readyCredits || !uncertain) ? dailyLeft : null,
    todayTokens: estimate(todayTokens, hasTodayQuota),
    creditTokens: estimate(creditTokens, accounts.length > 0),
    hours: tokens === 0 ? 0 : tokens == null ? null : times.hours,
    creditHours: times.creditHours === 0 && uncertain ? null : times.creditHours,
  };
}

// Real charges (including those without usage) count exactly once. Only
// fully itemized, unpriced successes may be estimated. Never use a
// temporary reference model to fill gaps in the mixed-traffic estimate.
export function poolRunway(data) {
  const seconds = data.now - data.since;
  let spent = 0, estimated = 0, missing = 0;
  for (const row of data.models) {
    const s = row.sample;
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
  return { estimated, missing, perHour, hours: perHour && !missing && usable ? data.credits / perHour : null };
}
