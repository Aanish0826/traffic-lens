import http from 'k6/http';
import { check } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';

const TARGET_URL = __ENV.TARGET_URL || 'http://127.0.0.1:18080/bench';
const RATE = parseInt(__ENV.RATE || '100', 10);
const WARMUP_SECS = parseInt(__ENV.WARMUP_SECS || '15', 10);
const MEASURE_SECS = parseInt(__ENV.MEASURE_SECS || '60', 10);

const measureReqs = new Counter('measure_reqs');
const measureFailedReqs = new Counter('measure_failed_reqs');
const measureErrors = new Rate('measure_errors');
const measureDuration = new Trend('measure_duration', true);

export const options = {
  noConnectionReuse: false,
  discardResponseBodies: true,
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  scenarios: {
    warmup: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: `${WARMUP_SECS}s`,
      preAllocatedVUs: 20,
      maxVUs: 60,
      exec: 'hitWarmup',
      gracefulStop: '1s',
    },
    measure: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: `${MEASURE_SECS}s`,
      startTime: `${WARMUP_SECS + 1}s`,
      preAllocatedVUs: 20,
      maxVUs: 60,
      exec: 'hitMeasure',
      gracefulStop: '2s',
    },
  },
};

export function hitWarmup() {
  http.get(TARGET_URL);
}

export function hitMeasure() {
  const res = http.get(TARGET_URL);
  const ok = check(res, {
    'status is 200': (r) => r.status === 200,
  });
  measureReqs.add(1);
  if (!ok) {
    measureFailedReqs.add(1);
  }
  measureErrors.add(!ok);
  measureDuration.add(res.timings.duration);
}
