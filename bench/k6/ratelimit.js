import http from 'k6/http';
import { check } from 'k6';
import { Counter, Rate } from 'k6/metrics';

const TARGET_URL = __ENV.TARGET_URL || 'http://127.0.0.1:18080/bench';
const GOOD_RATE = parseInt(__ENV.GOOD_RATE || '10', 10);
const ABUSIVE_RATE = parseInt(__ENV.ABUSIVE_RATE || '60', 10);
const WARMUP_SECS = parseInt(__ENV.WARMUP_SECS || '15', 10);
const MEASURE_SECS = parseInt(__ENV.MEASURE_SECS || '60', 10);

const goodOk = new Counter('good_200');
const goodLimited = new Counter('good_429');
const goodErrorRate = new Rate('good_non_200_rate');

const abusiveOk = new Counter('abusive_200');
const abusiveLimited = new Counter('abusive_429');
const abusiveRetryAfter = new Counter('abusive_retry_after');

export const options = {
  noConnectionReuse: false,
  discardResponseBodies: true,
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  scenarios: {
    good_warmup: {
      executor: 'constant-arrival-rate',
      rate: GOOD_RATE,
      timeUnit: '1s',
      duration: `${WARMUP_SECS}s`,
      preAllocatedVUs: 5,
      maxVUs: 15,
      exec: 'hitGoodWarmup',
      gracefulStop: '1s',
    },
    abusive_warmup: {
      executor: 'constant-arrival-rate',
      rate: ABUSIVE_RATE,
      timeUnit: '1s',
      duration: `${WARMUP_SECS}s`,
      preAllocatedVUs: 10,
      maxVUs: 30,
      exec: 'hitAbusiveWarmup',
      gracefulStop: '1s',
    },
    good_measure: {
      executor: 'constant-arrival-rate',
      rate: GOOD_RATE,
      timeUnit: '1s',
      duration: `${MEASURE_SECS}s`,
      startTime: `${WARMUP_SECS + 1}s`,
      preAllocatedVUs: 5,
      maxVUs: 15,
      exec: 'hitGoodMeasure',
      gracefulStop: '2s',
    },
    abusive_measure: {
      executor: 'constant-arrival-rate',
      rate: ABUSIVE_RATE,
      timeUnit: '1s',
      duration: `${MEASURE_SECS}s`,
      startTime: `${WARMUP_SECS + 1}s`,
      preAllocatedVUs: 10,
      maxVUs: 30,
      exec: 'hitAbusiveMeasure',
      gracefulStop: '2s',
    },
  },
};

const goodParams = { headers: { 'X-Forwarded-For': '198.51.100.10' } };
const abusiveParams = { headers: { 'X-Forwarded-For': '198.51.100.20' } };

export function hitGoodWarmup() {
  http.get(TARGET_URL, goodParams);
}

export function hitAbusiveWarmup() {
  http.get(TARGET_URL, abusiveParams);
}

export function hitGoodMeasure() {
  const res = http.get(TARGET_URL, goodParams);
  const is200 = check(res, { 'good client 200': (r) => r.status === 200 });
  if (res.status === 200) goodOk.add(1);
  if (res.status === 429) goodLimited.add(1);
  goodErrorRate.add(!is200);
}

export function hitAbusiveMeasure() {
  const res = http.get(TARGET_URL, abusiveParams);
  if (res.status === 200) abusiveOk.add(1);
  if (res.status === 429) {
    abusiveLimited.add(1);
    const ra = res.headers['Retry-After'] || res.headers['retry-after'] || '';
    if (ra !== '') abusiveRetryAfter.add(1);
  }
}
