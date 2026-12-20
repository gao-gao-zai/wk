export const LIVE_RANGES = [
  { seconds: 60, label: '1 分钟' },
  { seconds: 300, label: '5 分钟' },
  { seconds: 3600, label: '1 小时' },
];

function lowerBound(points, at) {
  let left = 0;
  let right = points.length;
  while (left < right) {
    const middle = Math.floor((left + right) / 2);
    if (points[middle].at < at) left = middle + 1;
    else right = middle;
  }
  return left;
}

export function findLivePoint(points, at) {
  const point = points[lowerBound(points, at)];
  return point?.at === at ? point : null;
}

export function liveWindow(points, seconds) {
  const endAt = points.at(-1)?.at;
  if (endAt == null) return { startAt: null, endAt: null, samples: [] };
  const startAt = endAt - seconds;
  return { startAt, endAt, samples: points.slice(lowerBound(points, startAt)) };
}

export function liveValue(point, field) {
  if (!point) return null;
  const value = point[field === 'failure_rate' ? 'success_rate' : field];
  if (!Number.isFinite(value) || value < 0 || (field.endsWith('_rate') && value > 100)) return null;
  if (field === 'credits_consumed' && point.completed > 0 && point.credit_unknown_requests >= point.completed) return null;
  return field === 'failure_rate' ? 100 - value : value;
}

export function liveScale(max, kind) {
  if (kind === 'percent') return [100, 75, 50, 25, 0];
  if (max == null) return [];
  const target = max > 0 ? max / 4 : (kind === 'credits' ? 0.25 : 1);
  const magnitude = 10 ** Math.floor(Math.log10(target));
  const factor = [1, 2, 2.5, 5, 10].find(value => value * magnitude >= target);
  const rawStep = factor * magnitude;
  const step = kind === 'integer' ? Math.ceil(rawStep) : rawStep;
  return [4, 3, 2, 1, 0].map(tick => Number((step * tick).toPrecision(12)));
}

// Retain the first, last and both extrema per horizontal pixel bucket.
// Reconnect gaps and metrics with no sample split the stroke even inside one bucket.
export function buildLiveSeries(samples, field, startAt, endAt, columns) {
  const bucketSeconds = Math.max(1, Math.ceil((endAt - startAt) / Math.max(1, columns)));
  const segments = [];
  let segment = [];
  let bucket;
  let previousAt = null;
  let max = null;

  function flushBucket() {
    if (!bucket) return;
    const { first, last, min, max } = bucket;
    segment.push(first);
    if (first !== last) {
      const earlier = min.at <= max.at ? min : max;
      const later = earlier === min ? max : min;
      if (earlier.at > first.at && earlier.at < last.at) segment.push(earlier);
      if (later.at > earlier.at && later.at < last.at) segment.push(later);
      segment.push(last);
    }
    bucket = null;
  }

  function finishSegment() {
    flushBucket();
    if (segment.length) segments.push(segment);
    segment = [];
  }

  for (const point of samples) {
    const value = liveValue(point, field);
    if (value == null) {
      finishSegment();
      continue;
    }
    if (previousAt != null && point.at - previousAt > 1) finishSegment();

    const sample = { at: point.at, value };
    const index = Math.floor((point.at - startAt) / bucketSeconds);
    if (bucket?.index !== index) {
      flushBucket();
      bucket = { index, first: sample, min: sample, max: sample, last: sample };
    }
    if (value < bucket.min.value) bucket.min = sample;
    if (value > bucket.max.value) bucket.max = sample;
    bucket.last = sample;
    previousAt = point.at;
    max = max == null ? value : Math.max(max, value);
  }
  finishSegment();
  return { max, segments };
}

