import test from 'node:test';
import assert from 'node:assert/strict';
import { comparisonHits, forecastAt, forecastBasis, forecastPrices, hasActivity, nextForecastRefresh, poolRunway, runwayLevel, sameHit } from './modelForecast.js';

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
  assert.deepEqual(comparisonHits(0.5, 50), [0.5, 0, 0.9]);
  assert.deepEqual(comparisonHits(0, 0), [0, 0.5, 0.9]);
  assert.deepEqual(comparisonHits(null, null), [0, 0.5, 0.9]);
  assert.deepEqual(comparisonHits(0.333, 33.3), [0.333, 0, 0.5, 0.9]);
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
          a.ends_at += 86400;
          a.used = 0;
        }
      }
      const next = state.filter(a => a.available_at <= at && a.credits > 0 && a.used < cap)
        .sort((a, b) => a.ends_at - b.ends_at)[0];
      if (next) { next.credits--; next.used++; }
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
