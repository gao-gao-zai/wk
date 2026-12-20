import test from 'node:test';
import assert from 'node:assert/strict';
import {
  comparisonHits, forecastAt, forecastBasis, forecastDuration, forecastPrices, formatCredits, hasActivity,
  nextForecastRefresh, poolRunway, runwayLevel, sameHit, unavailableReason,
} from './modelForecast.js';

const sample = {
  requests: 4, total: 1000, input: 800, cached: 400, output: 200, known_input: 800,
  paid_requests: 2, paid_input: 400, paid_cached: 200, paid_output: 100, paid_credits: 0.021, credits: 0.021,
  unpriced_requests: 2, unpriced_input: 400, unpriced_cached: 200, unpriced_output: 100,
};
const row = {
  model: 'example', daily_tokens: 0, sample, rates: [100, 10, 200],
  accounts: [{ credits: 100, used: 0, ends_at: 0 }, { credits: 2, used: 900000, ends_at: 2000 }],
};

test('cache is a fraction of known input, output is charged even at 100% hits', () => {
  const b = forecastBasis(row, 3600);
  assert.equal(b.hit, 0.5);
  assert.equal(b.output, 0.2);
  assert.equal(b.speed, 1000);
  assert.equal(forecastAt(row, b, 0, 1000).price, 120);
  assert.equal(forecastAt(row, b, 0.5, 1000).price, 84);
  const full = forecastAt(row, b, 1, 1000);
  assert.equal(full.price, 48);
  assert.equal(full.tokens, Math.floor(100e6 / 48) + Math.floor(2e6 / 48));
  assert.equal(full.hours, full.tokens / 1000);
  assert.equal(full.dailyLeft, null);
});

test('per-account cap precedes summation and does not pool daily headroom', () => {
  const m = { ...row, daily_tokens: 1000000 };
  const b = forecastBasis(m, 3600, 20000, 0);
  const a = forecastAt(m, b, 0.5, 1000);
  assert.equal(a.tokens, 1000000 + Math.floor(2e6 / 55));
  assert.equal(a.dailyLeft, 1100000);
  assert.equal(a.capped, 1);
  assert.equal(a.nextCycle, 2000);
  assert.ok(Math.abs(a.creditHours - a.creditTokens / b.speed) < 1e-8);
  assert.equal(a.hours, a.creditHours);
});

test('unknown cache is not a zero and its real charges never calibrate price', () => {
  const m = { ...row, rates: null, sample: { ...sample, credits: 50.021, known_input: 400, cached: 200 } };
  const basis = forecastBasis(m, 3600);
  assert.equal(basis.hit, 0.5);
  assert.equal(basis.coverage, 0.5);
  assert.ok(Math.abs(forecastAt(m, basis, basis.hit, 0).price - 42) < 1e-10);
  assert.deepEqual(forecastPrices(row).rates, row.rates);
  const cold = { ...m, sample: { ...sample, paid_credits: 0, paid_requests: 0, known_input: 0, cached: 0 } };
  assert.equal(forecastBasis(cold, 3600).hit, null);
  assert.equal(forecastPrices(cold).rates, null);
  assert.equal(forecastAt(cold, forecastBasis(cold, 0), 0.5, 0).tokens, null);
  const simulation = forecastBasis(cold, 0, 1000000, 10, 'glm-5.3-flash');
  assert.equal(simulation.hypothetical, true);
  assert.ok(forecastAt(cold, simulation, 0.5, 0).hours > 0);
  assert.equal(forecastPrices(cold).rates, null);
  assert.equal(forecastPrices({ ...cold, model: 'deepseek-v4.1-flash' }).rates[1], 0.726);
  assert.equal(forecastBasis({ ...cold, sample: { ...cold.sample, known_input: 800 } }, 3600).hit, 0);
});

test('missing balance, no spend, a zero cache price and insufficient history', () => {
  const b = forecastBasis(row, 59);
  assert.equal(forecastAt({ ...row, accounts: [], unknown: 2 }, b, 0, 0).tokens, null);
  assert.equal(forecastAt({ ...row, accounts: [{ credits: 0 }], unknown: 2 }, b, 0, 0).hours, null);
  assert.equal(forecastAt({ ...row, accounts: [], unverified: 1 }, b, 0, 0).tokens, null);
  assert.equal(forecastAt({ ...row, accounts: [] }, b, 0, 0).tokens, 0);
  assert.equal(forecastAt(row, b, 0, 0).hours, null);
  const free = { ...b, rates: [1, 0, 1], speed: 100, output: 0 };
  assert.equal(forecastAt(row, free, 1, 0).tokens, Infinity);
  const capped = forecastAt({ ...row, daily_tokens: 100, accounts: [...row.accounts, { credits: 0, used: 0 }] }, free, 1, 0);
  assert.equal(capped.tokens, 100);
  assert.equal(capped.dailyLeft, 100);
  assert.equal(capped.creditHours, Infinity);
});

test('real charges without token details contribute to mixed spending but never to calibration', () => {
  const model = { ...row, sample: { ...sample, credits: 60, paid_credits: 10, unpriced_requests: 0 } };
  const data = { models: [model], known: 1, credits: 100, now: 4600, since: 1000 };
  assert.equal(poolRunway(data).perHour, 60);
  assert.equal(poolRunway(data).hours, 100 / 60);
  assert.equal(poolRunway({ ...data, models: [{ ...model, sample: { ...model.sample, missing_requests: 1 } }] }).hours, null);
  assert.equal(poolRunway({ ...data, credits: 0, unknown: 1 }).hours, null);
  assert.equal(poolRunway({ ...data, models: [] }).hours, null);
  assert.equal(poolRunway({ ...data, since: 4599 }).hours, null);
  const run = poolRunway({ ...data, models: [row, row] });
  assert.equal(run.estimated, 4);
  assert.ok(Math.abs(run.perHour - 2 * (0.021 + 0.042)) < 1e-10);
  assert.equal(run.hours, 100 / run.perHour);
});

const now = 1000;
const acct = (credits, used, reset, wake = 0) => ({
  credits, used, ends_at: reset ? now + 3600 * reset : 0, available_at: wake ? now + 3600 * wake : 0,
});
// 1 point/token, 10 tokens/hour.
const simulate = (accounts, recovering = [], cap = 100) => forecastAt(
  { ...row, daily_tokens: cap, accounts, recovering },
  { speed: 10, rates: [1e6, 0, 1e6], output: 0 }, 0, now);

test('available accounts only include immediately usable tokens, while balances survive daily reset', () => {
  const mixed = simulate([acct(15, 99, 3), acct(25, 100, 4), acct(0.1, 0, 2)], [acct(50, 0, 3, 3)]);
  assert.deepEqual([mixed.availableCount, mixed.availableCredits, mixed.dailyExhausted, mixed.tokens], [1, 15, 1, 1]);
  const waiting = simulate([acct(110, 101, 2)]);
  assert.deepEqual([waiting.availableCount, waiting.availableCredits, waiting.credits, waiting.creditHours], [0, 0, 110, 27]);
  assert.equal(simulate([acct(2, 101, 2)], [], 0).availableCount, 1);
  assert.equal(forecastAt(row, forecastBasis(row, 3600), null, now).availableCount, null);
});

test('charges alone keep a model visible without inventing demand', () => {
  const m = { ...row, sample: { total: 0, requests: 0, credits: 0.002, input: 0, output: 0 } };
  assert.equal(hasActivity(m), true);
  assert.equal(forecastBasis(m, 3600).speed, 0);
  assert.equal(hasActivity({ sample: { ...m.sample, credits: 0 } }), false);
});

test('comparison merges duplicate observations, presets and custom rates without losing paid near-full hits', () => {
  assert.deepEqual(comparisonHits(0.5, 50), [0.5, 0, 0.8, 0.9, 0.95, 1]);
  assert.deepEqual(comparisonHits(0, 0), [0, 0.5, 0.8, 0.9, 0.95, 1]);
  assert.deepEqual(comparisonHits(null, null), [0, 0.5, 0.8, 0.9, 0.95, 1]);
  assert.deepEqual(comparisonHits(0.333, 33.3), [0.333, 0, 0.5, 0.8, 0.9, 0.95, 1]);
  assert.ok(sameHit(0.333, 33.3 / 100));
  assert.equal(sameHit(0.99999, 1), false);
  assert.equal(sameHit(null, 0), false);
});

test('alerts use first shortage, skip missing estimates and respect zero-cost daily caps', () => {
  assert.deepEqual([null, Infinity, 0, 0.99, 1, 5.99, 6].map(runwayLevel),
    [null, null, 'empty', 'critical', 'warning', 'warning', null]);
  const free = { speed: 100, rates: [1, 0, 1], output: 0 };
  const m = { ...row, accounts: [acct(10, 90, 5)] };
  const limited = forecastAt({ ...m, daily_tokens: 100 }, free, 1, now);
  assert.equal(limited.hours, 0.1);
  assert.equal(runwayLevel(limited.hours), 'critical');
  assert.equal(limited.creditHours, Infinity);
  assert.equal(forecastAt(m, free, 1, now).tokens, Infinity);
});

test('first shortage and final exhaustion account for pauses across multiple daily resets', () => {
  const a = simulate([acct(220, 80, 6)]);
  assert.deepEqual([a.tokens, a.hours, a.creditHours], [20, 2, 40]);
  const b = simulate([acct(110, 100, 2)]);
  assert.deepEqual([b.tokens, b.hours, b.creditHours], [0, 0, 27]);
  const c = simulate([acct(220, 0, 0)]);
  assert.deepEqual([c.tokens, c.hours, c.creditHours], [100, 10, 50]);
});

test('overlapping windows do not create false gaps or carry over unused quota', () => {
  const a = simulate([acct(110, 80, 1)]);
  assert.deepEqual([a.tokens, a.hours, a.creditHours], [20, 11, 11]);
  const b = simulate([acct(115, 80, 1)]);
  assert.deepEqual([b.tokens, b.hours, b.creditHours], [20, 11, 25.5]);
  const c = simulate([acct(100, 80, 2), acct(50, 0, 16)]);
  assert.deepEqual([c.tokens, c.hours, c.creditHours], [70, 15, 15]);
});

test('recoveries respect individual dates, local retries and daily limits', () => {
  const a = simulate([acct(20, 0, 0)], [acct(50, 100, 1, 1)]);
  assert.deepEqual([a.tokens, a.hours, a.creditHours], [20, 7, 7]);
  const b = simulate([acct(20, 0, 0)], [acct(50, 0, 0, 3)], 0);
  assert.deepEqual([b.tokens, b.hours, b.creditHours], [20, 2, 8]);
  const c = simulate([], [acct(50, 100, 2, 5)]);
  assert.deepEqual([c.tokens, c.hours, c.creditHours], [0, 0, 10]);
  const d = simulate([acct(20, 0, 0)], [acct(20, 0, 0, 2)], 0);
  assert.deepEqual([d.tokens, d.hours, d.creditHours], [20, 4, 4]);
  const e = simulate([acct(1000000, 0, 0)], [], 1);
  assert.equal(e.hours, 0.1);
  assert.equal(e.creditHours, Infinity);
});

test('hourly reference agrees with event jumps for staggered daily limits and recoveries', () => {
  let seed = 291;
  const random = n => {
    seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0;
    return seed % n;
  };
  for (let run = 0; run < 300; run++) {
    const cap = 1 + random(20);
    const list = Array.from({ length: 1 + random(6) }, () =>
      acct(1 + random(60), random(cap + 3), 1 + random(24), random(3) ? 0 : 1 + random(24)));
    const result = forecastAt({ ...row, daily_tokens: cap,
      accounts: list.filter(a => !a.available_at), recovering: list.filter(a => a.available_at) },
    { speed: 1, rates: [1e6, 0, 1e6], output: 0 }, 0, now);
    const state = [...list.filter(a => !a.available_at), ...list.filter(a => a.available_at)];
    assert.ok(result.tokens <= result.todayTokens && result.todayTokens <= result.creditTokens);
    let gap = null, t = 0;
    while (state.some(a => a.credits > 0) && t < 2160) {
      const at = now + t * 3600;
      for (const a of state) {
        if (at === a.ends_at) {
          a.ends_at = Infinity;
          a.used = 0;
        }
      }
      const next = state.filter(a => a.available_at <= at && a.credits > 0 && a.used < cap)
        .sort((a, b) => a.ends_at - b.ends_at)[0];
      if (next) {
        if (!Number.isFinite(next.ends_at)) next.ends_at = at + 86400;
        next.credits--; next.used++;
      }
      else gap ??= t;
      t++;
    }
    assert.equal(result.hours, gap ?? t, 'first gap ' + run);
    assert.equal(result.creditHours, t, 'final depletion ' + run);
  }
});

// 23:00 in Beijing. A reset exactly one hour later belongs to the next day.
const evening = Date.parse('2026-12-31T15:00:00Z') / 1000;
const midnight = evening + 3600;
const priced = { speed: 0, rates: [1e6, 0, 1e6], output: 0 };
const atNight = (accounts, recovering = [], cap = 100, hit = 0, basis = priced) =>
  forecastAt({ ...row, accounts, recovering, daily_tokens: cap }, basis, hit, evening);
const quantities = r => [r.tokens, r.todayTokens, r.creditTokens];

test('refresh follows the first live boundary, including hidden models, then Beijing midnight', () => {
  const a = { ...row, accounts: [{ ends_at: evening + 1 }], daily_tokens: 0 };
  const b = { ...row, accounts: [{ ends_at: evening + 90 }], daily_tokens: 100,
    recovering: [{ available_at: evening + 60, ends_at: evening + 40 }],
    reset_at: evening + 60, retry_at: evening + 10 };
  const next = now => nextForecastRefresh({ now, models: [a, b] });
  assert.equal(next(evening), evening + 10);
  assert.equal(next(evening + 10), evening + 40);
  assert.equal(next(evening + 40), evening + 60);
  assert.equal(next(evening + 60), evening + 90);
  assert.equal(next(evening + 90), midnight);
  assert.equal(next(midnight), midnight + 86400);
});

test('credit totals cover the same accounts as total tokens without unlocking them early', () => {
  const active = { credits: 15, used: 99, ends_at: midnight };
  const depleted = { credits: 25, used: 100, ends_at: midnight };
  const later = { credits: 50, used: 95, ends_at: midnight, available_at: evening + 600 };
  const tomorrow = { credits: 70, used: 100, ends_at: midnight, available_at: midnight };
  const m = atNight([active, depleted], [later, tomorrow]);
  assert.deepEqual(quantities(m), [1, 6, 160]);
  assert.deepEqual([m.credits, m.availableCredits, m.availableCount, m.dailyLeft], [160, 15, 1, 1]);
  const waiting = atNight([], [later]);
  assert.deepEqual(quantities(waiting), [0, 5, 50]);
  assert.deepEqual([waiting.credits, waiting.availableCredits, waiting.dailyLeft], [50, 0, 0]);
  const uncertain = forecastAt({ ...row, accounts: [], recovering: [later], daily_tokens: 100, unknown: 1 }, priced, 0, evening);
  assert.deepEqual(quantities(uncertain), [null, 5, 50]);
  assert.equal(uncertain.dailyLeft, null);
});

test('today includes usable windows before Beijing midnight, capped once per account', () => {
  const a = { credits: 300, used: 80, ends_at: midnight - 1 };
  assert.deepEqual(quantities(atNight([a])), [20, 120, 300]);
  assert.deepEqual(quantities(atNight([{ ...a, credits: 80 }])), [20, 80, 80]);
  assert.deepEqual(quantities(atNight([a, { ...a, credits: 10 }])), [30, 130, 310]);
  assert.deepEqual(quantities(atNight([{ ...a, ends_at: midnight }])), [20, 20, 300]);
  assert.deepEqual(quantities(atNight([{ ...a, ends_at: evening }])), [100, 100, 300]);
  assert.deepEqual(quantities(atNight([{ credits: 300, used: 0 }])), [100, 100, 300]);
  assert.deepEqual(quantities(atNight([a], [], 100, 0.5, { ...priced, speed: 1 })), [20, 120, 600]);
});

test('today separates current unavailability, reset, and later recovery', () => {
  const a = { credits: 300, used: 100, ends_at: evening + 600 };
  const r = atNight([a]);
  assert.deepEqual(quantities(r), [0, 100, 300]);
  assert.equal(r.hours, 0);
  for (const at of [a.ends_at, midnight - 1, midnight, midnight + 1]) {
    const recovering = [{ ...a, used: 40, available_at: at }];
    assert.deepEqual(quantities(atNight([], recovering)), [0, at < midnight ? 100 : 0, 300]);
    assert.deepEqual(quantities(atNight([], recovering, 0)), [0, at < midnight ? 300 : 0, 300]);
  }
  assert.deepEqual(quantities(atNight([], [{ ...a, used: 40, available_at: evening + 1 }])), [0, 160, 300]);
});

test('zero price, missing price and uncertain balances have distinct daily and total amounts', () => {
  const a = { credits: 300, used: 100, ends_at: midnight };
  assert.deepEqual(quantities(atNight([a], [], 100, 1)), [0, 0, Infinity]);
  assert.deepEqual(quantities(atNight([a], [], 0, 1)), [Infinity, Infinity, Infinity]);
  assert.deepEqual(quantities(atNight([a], [], 100, null)), [0, 0, null]);
  assert.deepEqual(quantities(atNight([{ ...a, ends_at: midnight - 1 }], [], 100, null)), [0, null, null]);
  assert.deepEqual(quantities(atNight([], [], 0, null)), [0, 0, 0]);
  for (const missing of [{ unknown: 1 }, { unverified: 1 }]) {
    assert.deepEqual(quantities(forecastAt({ ...row, accounts: [], ...missing }, priced, 0, evening)), [null, null, null]);
  }
});

test('cost uses only the tokens each account can spend on this model', () => {
  const rich = { credits: 9000, used: 99, ends_at: midnight };
  const poor = { credits: 2.5, used: 0, ends_at: midnight };
  const a = atNight([rich, poor]);
  // 1 token from the rich account and 2 from the other, not min(9002.5, 101).
  assert.deepEqual(quantities(a), [3, 3, 9002]);
  assert.deepEqual([a.currentCost, a.todayCost, a.availableCredits, a.dailyLeft], [3, 3, 9002.5, 101]);
  const b = atNight([rich, poor], [], 100, 0.5);
  assert.deepEqual([b.tokens, b.currentCost, b.todayCost], [6, 3, 3]);
  const c = atNight([rich, poor], [], 0);
  assert.deepEqual([c.tokens, c.currentCost, c.todayCost], [9002, 9002, 9002]);
});

test('today cost counts recoveries once, never renewing the same balance', () => {
  const a = { credits: 30, used: 90, ends_at: evening + 60 };
  const later = { credits: 100, used: 95, ends_at: midnight, available_at: evening + 300 };
  const tomorrow = { ...later, available_at: midnight };
  const r = atNight([a], [later, tomorrow]);
  assert.deepEqual(quantities(r), [10, 35, 230]);
  assert.deepEqual([r.currentCost, r.todayCost], [10, 35]);
  const free = atNight([a], [], 0, 1);
  assert.deepEqual([free.currentCost, free.todayCost], [0, 0]);
  const missing = atNight([a], [], 100, null);
  assert.deepEqual([missing.currentCost, missing.todayCost], [null, null]);
  const reset = atNight([{ ...a, used: 100 }], [], 100, null);
  assert.deepEqual([reset.currentCost, reset.todayCost], [0, null]);
});

test('pool flags the first individual shortage without pooling model quotas or adding shared credits', () => {
  const model = { ...row, model: 'limited', daily_tokens: 100, rates: [1e6, 0, 1e6],
    accounts: [acct(95, 98, 8), acct(5, 0, 8)],
    sample: { ...sample, total: 10, input: 10, output: 0, cached: 0, known_input: 10, credits: 10, unpriced_requests: 0 } };
  const other = { ...model, model: 'other', daily_tokens: 0 };
  const data = { models: [other, model], known: 2, credits: 100, now, since: now - 3600 };
  const r = poolRunway(data);
  assert.equal(r.hours, 5);
  assert.deepEqual(r.firstLimit, { model: 'limited', hours: 0.7 });
  assert.equal(poolRunway({ ...data, models: [other] }).firstLimit, null);
  assert.equal(poolRunway({ ...data, credits: 10 }).firstLimit, null);
  assert.equal(poolRunway({ ...data, since: now - 59 }).firstLimit, null);
  assert.equal(poolRunway({ ...data, models: [{ ...model, sample: { ...model.sample, total: 0 } }] }).firstLimit, null);
  const blocked = { ...model, accounts: [acct(95, 100, 8)] };
  assert.deepEqual(poolRunway({ ...data, models: [blocked] }).firstLimit, { model: 'limited', hours: 0, reason: '本周期日额已用完' });
  assert.equal(poolRunway({ ...data, models: [{ ...blocked, unknown: 1 }] }).firstLimit, null);
  assert.equal(poolRunway({ ...data, models: [{ ...model, sample: { ...model.sample, missing_requests: 1 } }] }).firstLimit, null);
});

const observed = {
  ...row, model: 'A', rates: [36.285, 0.726, 145.154],
  accounts: [acct(1000, 0, 13)],
  sample: { ...sample, input: 1e6, total: 1e6, output: 0, cached: 0, known_input: 1e6,
    credits: 36.285, unpriced_requests: 0 },
};
const overview = (models, credits = 1000) =>
  poolRunway({ now, since: now - 3600, models, known: 1, unknown: 0, credits });

test('a missing cache sample or tariff preserves the daily time bound, not a free price', () => {
  const a = { ...observed, daily_tokens: 2e6 };
  const b = { ...observed, model: 'B', daily_tokens: 1e7, accounts: [acct(1000, 9.9e6, 13)] };
  for (const limited of [
    { ...b, sample: { ...b.sample, known_input: 0 } },
    { ...b, rates: null, sample: { ...b.sample, paid_requests: 0, paid_credits: 0 } },
  ]) {
    const basis = forecastBasis(limited, 3600);
    const r = forecastAt(limited, basis, basis.hit, now);
    assert.deepEqual([r.price, r.hours, r.quotaHours, r.creditHours], [null, null, 0.1, null]);
    assert.deepEqual([...quantities(r), r.currentCost, r.todayCost], [null, null, null, null, null]);
    assert.deepEqual(overview([a, limited]).firstLimit, { model: 'B', hours: 0.1, quotaOnly: true });
    const skipped = overview([a, { ...limited, daily_tokens: 0 }]);
    assert.equal(skipped.unranked, 1);
    assert.deepEqual(skipped.firstLimit, { model: 'A', hours: 2 });
  }
  assert.deepEqual(overview([a, b]).firstLimit, { model: 'B', hours: 0.1 });
});

test('daily-only forecasts respect activation, quota renewal, first use and missing demand', () => {
  const bound = (accounts, recovering, daily_tokens = 100, speed = 10) =>
    forecastAt({ ...row, accounts, recovering, daily_tokens }, { ...priced, speed }, null, now).quotaHours;
  const a = [acct(30, 90, 1)];
  assert.equal(bound(a, [acct(1, 100, 0.5, 2)]), 21);
  assert.equal(bound(a, [acct(1, 100, 0.5, 12)]), 11);
  assert.equal(bound([acct(2, 21, 4), acct(3, 0, 0)], [], 23, 2), 24);
  assert.equal(bound(a, [], 100, 0), null);
  assert.equal(bound(a, [], 0), null);
  assert.equal(bound([acct(1, 0, 0)], [], 1000), null);
});

test('one uncapped model never raises an early warning from token flooring or float noise', () => {
  for (const credits of [362.85, ...Array.from({ length: 1000 }, (_, i) => i + 1)]) {
    assert.equal(overview([{ ...observed, accounts: [acct(credits, 0, 0)] }], credits).firstLimit, null);
  }
});

test('future warnings require a full minute and visibly different durations', () => {
  const model = { ...observed, daily_tokens: 3600, sample: { ...observed.sample, total: 3600, credits: 3600 },
    accounts: [acct(10000, 0, 12)] };
  assert.equal(overview([model], 3659).firstLimit, null);
  assert.equal(forecastDuration(1), forecastDuration(1.04));
  assert.equal(overview([model], 3744).firstLimit, null);
  assert.equal(overview([model], 3960).firstLimit.hours, 1);
  const short = { ...model, daily_tokens: 120 };
  assert.equal(overview([short], 179).firstLimit, null);
  assert.equal(overview([short], 180).firstLimit.hours, 2 / 60);
});

test('a short retry is not a zero balance, a quota reset or a claim of eventual recovery', () => {
  const retry = { ...observed, accounts: [], limited: 1, retry_only: 1, retry_at: now + 30 };
  const r = forecastAt(retry, forecastBasis(retry, 3600), 0, now);
  assert.deepEqual(quantities(r), [0, null, null]);
  assert.deepEqual([r.todayCost, r.creditHours, r.quotaHours], [null, null, null]);
  assert.deepEqual(overview([retry]).firstLimit,
    { model: 'A', hours: 0, reason: '账号限流中', retryAt: now + 30 });
  const recovering = { ...observed, accounts: [], recovering: [acct(20, 0, 1, 1)], limited: 1 };
  assert.deepEqual(overview([recovering]).firstLimit, { model: 'A', hours: 0, reason: '账号限流中' });
  assert.equal(overview([{ ...retry, unknown: 1 }]).firstLimit, null);
  const incomplete = { ...observed, model: 'other', sample: { ...observed.sample, missing_requests: 1 } };
  assert.equal(overview([incomplete, retry]).firstLimit.reason, '账号限流中');
  const recent = poolRunway({ now, since: now - 15, models: [retry], known: 1, credits: 1 });
  assert.equal(recent.hours, null);
  assert.equal(recent.firstLimit.reason, '账号限流中');
  const retryWithCap = forecastAt({ ...retry, daily_tokens: 100 }, forecastBasis(retry, 3600), 0, now);
  assert.equal(retryWithCap.dailyLeft, null);
  const mixed = { ...observed, accounts: [acct(10, 100, 1)], daily_tokens: 100, limited: 1, retry_only: 1 };
  assert.equal(overview([mixed]).firstLimit.reason, '部分账号限流，其余账号本周期日额已用完');
});

test('current availability distinguishes permission, daily quota and credit restrictions', () => {
  const reason = m => unavailableReason(m, forecastAt(m, forecastBasis(m, 3600), 0, now));
  assert.equal(reason(observed), null);
  assert.equal(reason({ ...observed, accounts: [] }), '暂无可用账号');
  assert.equal(reason({ ...observed, accounts: [], exhausted: 1 }), '可支配积分不足');
  assert.equal(reason({ ...observed, accounts: [acct(0.000001, 0, 1)] }), '可支配积分不足');
  assert.equal(reason({ ...observed, accounts: [acct(10, 100, 1)], daily_tokens: 100 }), '本周期日额已用完');
});

test('credit balances and estimates retain small positive values and distinguish unknown from zero', () => {
  assert.deepEqual([null, undefined, NaN, 0, 0.00001, 0.0001, 0.0049, 0.004898475, 1000].map(formatCredits),
    ['—', '—', '—', '0', '<0.0001', '0.0001', '0.0049', '0.0049', '1,000']);
  const m = { ...observed, accounts: [acct(0.0049, 0, 1)] };
  const r = forecastAt(m, forecastBasis(m, 3600), 0, now);
  assert.equal(r.tokens, 135);
  assert.equal(formatCredits(r.currentCost), formatCredits(r.availableCredits));
});

const capacityRow = (accounts, extra = {}) => ({ ...row, daily_tokens: 100, accounts, recovering: [], ...extra });
const capacityAt = (accounts, extra = {}) => forecastAt(capacityRow(accounts, extra), priced, 0, evening);
const allCapacities = result => [result.tokens, result.todayTokens, result.next24Tokens, result.creditTokens];
const intervals = result => [result.nowLow, result.nowHigh, result.todayLow, result.todayHigh, result.next24Low, result.next24High];

test('actual costs use complete successful charges including unknown cache and ignore unrelated charges', () => {
  const m = capacityRow([{ credits: 9, used: 0, cycle_source: 'unused' }], {
    rates: null, sample: { ...sample, known_input: 0, cached: 0, actual_tokens: 3e6,
      actual_credits: 6, actual_requests: 15, credits: 1000, paid_credits: 90 },
  });
  const b = forecastBasis(m, 3600);
  assert.equal(b.hit, null);
  assert.equal(b.actualPrice, 2);
  const r = forecastAt(m, b, null, evening, true);
  assert.equal(r.price, 2);
  assert.equal(r.actualCost, true);
  assert.deepEqual(allCapacities(r), [100, 100, 100, 4500000]);
  assert.equal(r.confidence, 'high');
  assert.equal(forecastAt(m, b, null, evening).price, null);
});

test('actual and manual tariff simulations remain separate, and missing actual price is not free', () => {
  const m = capacityRow([{ credits: 2, used: 0, cycle_source: 'unused' }], {
    rates: [1e6, 0, 1e6], sample: { ...sample, actual_tokens: 10, actual_credits: 5, actual_requests: 10 },
  });
  const b = forecastBasis(m, 3600, 0, 0);
  assert.equal(forecastAt(m, b, 0, evening).price, 1e6);
  assert.equal(forecastAt(m, b, 0, evening, true).price, 5e5);
  const missing = forecastBasis({ ...m, sample: { ...m.sample, actual_tokens: 0 } }, 3600);
  const r = forecastAt(m, missing, 0, evening, true);
  assert.equal(r.tokens, null);
  assert.equal(r.price, null);
  assert.equal(r.confidence, 'low');
  const free = forecastBasis({ ...m, sample: { ...m.sample, actual_credits: 0 } }, 3600);
  assert.equal(forecastAt(m, free, null, evening, true).price, 0);
});

test('trusted per-account quotas count each balance once with a strict 24 hour endpoint', () => {
  const a = { credits: 300, used: 80, ends_at: evening + 86400, cycle_source: 'anchored' };
  assert.deepEqual(allCapacities(capacityAt([a])), [20, 20, 20, 300]);
  assert.deepEqual(allCapacities(capacityAt([{ ...a, ends_at: evening + 86399 }])), [20, 20, 120, 300]);
  const before = capacityAt([{ ...a, ends_at: midnight - 1 }]);
  assert.deepEqual(allCapacities(before), [20, 120, 120, 300]);
  assert.deepEqual(intervals(before), [20, 20, 120, 120, 120, 120]);
  const poor = capacityAt([{ ...a, credits: 5 }, { ...a, credits: 9000, used: 99 }]);
  assert.deepEqual([poor.tokens, poor.creditBound, poor.quotaBound], [6, 1, 1]);
});

test('expired idle and unused accounts have one new window, never a synthetic daily phase', () => {
  for (const ends_at of [0, evening, evening - 3 * 86400]) {
    const r = capacityAt([{ credits: 500, used: ends_at ? 99 : 0, ends_at,
      cycle_source: ends_at ? 'anchored' : 'unused' }]);
    assert.deepEqual(allCapacities(r), [100, 100, 100, 500]);
  }
  const unused = capacityAt([{ credits: 500, used: 0, ends_at: 0, cycle_source: 'unused' }]);
  assert.deepEqual(allCapacities(unused), [100, 100, 100, 500]);
  // Recovery after an expired cycle starts its own next window at first use.
  const r = simulate([], [acct(220, 100, 1, 25)]);
  assert.equal(r.creditHours, 75);
});

test('uncertain cycles use the two complete history windows for conditional bounds', () => {
  const a = { credits: 300, used: 20, ends_at: midnight - 1, cycle_source: 'observed',
    history_24h: 80, history_today: 40 };
  const r = capacityAt([a]);
  assert.deepEqual(allCapacities(r), [80, 160, 180, 300]);
  assert.deepEqual(intervals(r), [20, 100, 60, 160, 100, 200]);
  assert.equal(r.confidence, 'low');
  // A small balance removes the practical impact of cycle uncertainty.
  const poor = capacityAt([{ ...a, credits: 10 }]);
  assert.deepEqual(intervals(poor), [10, 10, 10, 10, 10, 10]);
  assert.notEqual(poor.confidence, 'low');
});

test('one missing history window uses wide bounds instead of interpreting missing as zero', () => {
  const a = { credits: 300, used: 20, ends_at: midnight - 1, cycle_source: 'reconstructed' };
  for (const history of [{}, { history_24h: 80 }, { history_today: 40 }, { history_24h: null, history_today: 0 }]) {
    const r = capacityAt([{ ...a, ...history }]);
    assert.deepEqual(intervals(r), [0, 100, 0, 200, 0, 200]);
    assert.equal(r.confidence, 'low');
  }
});

test('upstream cooldowns and later recoveries never spend or replenish the same balance twice', () => {
  const a = { credits: 130, used: 100, ends_at: midnight - 1, cycle_source: 'upstream' };
  const r = capacityAt([a]);
  assert.deepEqual(allCapacities(r), [0, 100, 100, 130]);
  assert.deepEqual(intervals(r), [0, 0, 100, 100, 100, 100]);
  const exact = capacityAt([], { recovering: [{ ...a, ends_at: evening + 86400, available_at: evening + 86400 }] });
  assert.deepEqual(allCapacities(exact), [0, 0, 0, 130]);
  const mixed = capacityAt([{ credits: 20, used: 95, ends_at: midnight - 1, cycle_source: 'anchored' }], {
    recovering: [{ ...a, credits: 50, available_at: evening + 10 }],
  });
  assert.deepEqual(allCapacities(mixed), [5, 70, 70, 70]);
});

test('unknown accounts, in flight requests and retry hints lower confidence without inventing balances', () => {
  const a = { credits: 30, used: 0, cycle_source: 'unused' };
  const unknown = capacityAt([a], { unknown: 1 });
  assert.deepEqual([unknown.nowLow, unknown.nowHigh, unknown.todayHigh, unknown.next24High], [30, null, null, null]);
  assert.equal(unknown.confidence, 'low');
  assert.equal(capacityAt([{ ...a, in_flight: 2 }]).confidence, 'low');
  assert.equal(capacityAt([a], { stale: 1 }).confidence, 'low');
  const retry = capacityAt([], { retry_only: 1, retry_at: evening + 1 });
  assert.deepEqual([retry.tokens, retry.todayTokens, retry.next24Tokens, retry.creditTokens], [0, null, null, null]);
  assert.deepEqual([retry.todayHigh, retry.next24High, retry.confidence], [null, null, 'low']);
});

test('pool warnings use actual sample pricing without needing a known cache hit', () => {
  const m = { ...observed, rates: null, daily_tokens: 100, accounts: [acct(1000, 90, 10)],
    sample: { ...observed.sample, total: 100, input: 100, known_input: 0, credits: 100,
      actual_tokens: 100, actual_credits: 100, actual_requests: 20 } };
  const r = overview([m]);
  assert.deepEqual(r.firstLimit, { model: 'A', hours: 0.1 });
  assert.equal(r.firstLimit.quotaOnly, undefined);
});

test('capacity estimates and bounds remain monotone across horizons and account summation', () => {
  const cases = [];
  for (const cycle_source of ['anchored', 'observed', 'reconstructed', 'unused', 'unknown']) {
    for (const credits of [0.25, 20, 80, 300]) {
      for (const used of [0, 20, 100]) {
        for (const ends_at of [0, evening - 1, midnight - 1, midnight, evening + 86400]) {
          cases.push({ credits, used, ends_at, cycle_source, history_24h: 80, history_today: 40 });
        }
      }
    }
  }
  for (const a of cases) {
    const r = capacityAt([a]);
    const [current, today, future, total] = allCapacities(r);
    assert.ok(current <= today && today <= future && future <= total, JSON.stringify(a));
    assert.ok(r.nowLow <= r.todayLow && r.todayLow <= r.next24Low);
    assert.ok(r.nowHigh <= r.todayHigh && r.todayHigh <= r.next24High);
    assert.ok(r.nowLow <= current && current <= r.nowHigh);
    assert.ok(r.todayLow <= today && today <= r.todayHigh);
    assert.ok(r.next24Low <= future && future <= r.next24High);
  }
  const pool = capacityAt(cases);
  const individual = cases.map(a => capacityAt([a]));
  for (const key of ['tokens', 'todayTokens', 'next24Tokens', 'creditTokens',
    'nowLow', 'nowHigh', 'todayLow', 'todayHigh', 'next24Low', 'next24High']) {
    assert.equal(pool[key], individual.reduce((sum, r) => sum + r[key], 0), key);
  }
});
