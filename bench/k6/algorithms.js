import http from 'k6/http';
import { check } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';

const TARGET_URL = __ENV.TARGET_URL || 'http://127.0.0.1:18080/bench';
const VUS = parseInt(__ENV.VUS || '24', 10);
const WARMUP_SECS = parseInt(__ENV.WARMUP_SECS || '15', 10);
const MEASURE_SECS = parseInt(__ENV.MEASURE_SECS || '60', 10);
const KEY_SPACE = parseInt(__ENV.KEY_SPACE || '120', 10);

const measureReqs = new Counter('measure_reqs');
const measureErrors = new Rate('measure_errors');
const measureDuration = new Trend('measure_duration', true);
const backend1Hits = new Counter('backend_1_hits');
const backend2Hits = new Counter('backend_2_hits');
const backend3Hits = new Counter('backend_3_hits');
const backendOtherHits = new Counter('backend_other_hits');

export const options = {
  noConnectionReuse: false,
  discardResponseBodies: true,
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  scenarios: {
    warmup: {
      executor: 'constant-vus',
      vus: VUS,
      duration: `${WARMUP_SECS}s`,
      exec: 'hitWarmup',
      gracefulStop: '1s',
    },
    measure: {
      executor: 'constant-vus',
      vus: VUS,
      duration: `${MEASURE_SECS}s`,
      startTime: `${WARMUP_SECS + 1}s`,
      exec: 'hitMeasure',
      gracefulStop: '2s',
    },
  },
};

function requestHeaders() {
  const key = `client-${(__VU * 97 + __ITER) % KEY_SPACE}`;
  return {
    headers: {
      'X-Client-Key': key,
    },
  };
}

export function hitWarmup() {
  http.get(TARGET_URL, requestHeaders());
}

export function hitMeasure() {
  const res = http.get(TARGET_URL, requestHeaders());
  const ok = check(res, {
    'status is 200': (r) => r.status === 200,
  });
  measureReqs.add(1);
  measureErrors.add(!ok);
  measureDuration.add(res.timings.duration);

  const id = res.headers['X-Backend-Id'] || res.headers['x-backend-id'] || '';
  if (id === 'backend-1') {
    backend1Hits.add(1);
  } else if (id === 'backend-2') {
    backend2Hits.add(1);
  } else if (id === 'backend-3') {
    backend3Hits.add(1);
  } else {
    backendOtherHits.add(1);
  }
}
