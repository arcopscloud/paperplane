/**
 * Scenario 01: OTP Blast Load Test
 *
 * Target: 1200+ req/s sustained for 60 seconds
 * Goal:   Validate ingest + SQS enqueue under real client-scale load
 *
 * Architecture under test:
 *   k6 → [POST /otp/send] → Ingest (Go) → Floci SQS → Dispatcher (Go) → Floci SES/SNS
 *
 * Run standalone:
 *   k6 run --env INGEST_URL=http://localhost:8080 01_otp_blast.js
 */

import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';
import { BASE_URL, BLAST_THRESHOLDS, CHANNELS, recipientFor, JSON_HEADERS } from './config.js';

// ─── Custom Metrics ──────────────────────────────────────────────────────────
const otpQueued      = new Counter('otp_queued_total');
const otpQueueErrors = new Counter('otp_queue_errors_total');
const ingestLatency  = new Trend('ingest_p95_latency', true);
const queuedRate     = new Rate('otp_queued_rate');

// ─── Test Options ────────────────────────────────────────────────────────────
export const options = {
  scenarios: {
    otp_blast: {
      executor: 'ramping-arrival-rate',
      startRate: 100,          // Start at 100 req/s
      timeUnit: '1s',
      preAllocatedVUs: 300,
      maxVUs: 500,
      stages: [
        { duration: '10s', target: 400  },  // Ramp to 400 req/s
        { duration: '10s', target: 800  },  // Ramp to 800 req/s
        { duration: '10s', target: 1200 },  // Ramp to 1200 req/s (target)
        { duration: '30s', target: 1200 },  // Hold at 1200 req/s for 30s
        { duration: '10s', target: 0    },  // Graceful ramp down
      ],
    },
  },
  thresholds: BLAST_THRESHOLDS,
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

// ─── Test Execution ──────────────────────────────────────────────────────────
export function otpBlast() {
  const channel = CHANNELS[Math.floor(Math.random() * CHANNELS.length)];
  const to = recipientFor(channel);

  const payload = JSON.stringify({
    to,
    channel,
    expiry_seconds: 300,
  });

  const res = http.post(`${BASE_URL}/send`, payload, {
    headers: JSON_HEADERS,
    tags: { scenario: 'otp_blast', channel },
  });

  ingestLatency.add(res.timings.duration);

  const ok = check(res, {
    'status is 202 Accepted': (r) => r.status === 202,
    'response has message id': (r) => {
      try { return JSON.parse(r.body).id !== undefined; } catch { return false; }
    },
    'response status is queued': (r) => {
      try { return JSON.parse(r.body).status === 'queued'; } catch { return false; }
    },
  }, { scenario: 'otp_blast' });

  if (ok) {
    otpQueued.add(1);
    queuedRate.add(1);
  } else {
    otpQueueErrors.add(1);
    queuedRate.add(0);
    console.error(`[BLAST] Failed: ${res.status} body=${res.body.substring(0, 200)}`);
  }
}

export default otpBlast;

export function handleSummary(data) {
  const p95 = data.metrics.http_req_duration?.values?.['p(95)'];
  const rps = data.metrics.http_reqs?.values?.rate;
  console.log(`\n====== Blast Summary ======`);
  console.log(`  Peak RPS achieved  : ${rps ? rps.toFixed(0) : 'N/A'} req/s`);
  console.log(`  p95 Ingest Latency : ${p95 ? p95.toFixed(2) : 'N/A'} ms`);
  console.log(`  OTPs Queued        : ${data.metrics.otp_queued_total?.values?.count || 0}`);
  console.log(`  Queue Errors       : ${data.metrics.otp_queue_errors_total?.values?.count || 0}`);
  console.log(`===========================\n`);
  return {};
}
