/**
 * Master k6 Test Suite for Paperplane
 *
 * Runs all three scenarios in orchestrated sequence:
 *   1. OTP Blast (1200 req/s sustained ingest test)
 *   2. Serial Send -> Verify Flow (complete lifecycle check)
 *   3. Rate Limit Burst & SQS Backpressure (overload handling)
 *
 * Usage:
 *   k6 run run_all.js
 *   docker compose --profile load up k6
 */

import { otpBlast } from './01_otp_blast.js';
import { verifyFlow } from './02_verify_flow.js';
import { rateLimitBurst } from './03_rate_limit.js';

export { otpBlast, verifyFlow, rateLimitBurst };

export const options = {
  scenarios: {
    // ── Phase 1: High-Throughput Blast (0s - 35s) ──
    otp_blast: {
      executor: 'ramping-arrival-rate',
      startRate: 100,
      timeUnit: '1s',
      preAllocatedVUs: 150,
      maxVUs: 400,
      stages: [
        { duration: '5s', target: 300 },   // Warmup to 300 req/s
        { duration: '5s', target: 800 },   // Ramp to 800 req/s
        { duration: '15s', target: 1200 }, // Peak 1200 req/s
        { duration: '5s', target: 1200 }, // Sustain 1200 req/s
        { duration: '5s', target: 0 },    // Ramp down
      ],
      exec: 'otpBlast',
    },

    // ── Phase 2: Serial Send -> Verify Flow (38s - 58s) ──
    verify_flow: {
      executor: 'constant-vus',
      vus: 25,
      duration: '20s',
      startTime: '38s',
      exec: 'verifyFlow',
    },

    // ── Phase 3: Rate Limit & SQS Backpressure Burst (60s - 75s) ──
    rate_limit_burst: {
      executor: 'shared-iterations',
      iterations: 300,
      vus: 50,
      maxDuration: '15s',
      startTime: '60s',
      exec: 'rateLimitBurst',
    },
  },

  thresholds: {
    // Blast latency: calibrated for local Floci single-core container emulation
    'http_req_duration{scenario:otp_blast}': ['p(95)<5000'],
    // Blast error rate: less than 1% failure
    'http_req_failed{scenario:otp_blast}': ['rate<0.01'],
    // Verify flow success rate: 95%+
    'checks{scenario:verify_flow}': ['rate>0.95'],
    // Ingest must not crash during rate limit bursts
    'checks{scenario:rate_limit_burst}': ['rate>0.90'],
  },

  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
};

export function handleSummary(data) {
  const blastP95 = data.metrics['http_req_duration{scenario:otp_blast}']?.values?.['p(95)'];
  const totalReqs = data.metrics.http_reqs?.values?.count || 0;
  const failedRate = data.metrics.http_req_failed?.values?.rate || 0;

  console.log(`
======================================================================
  ✈️  PAPERPLANE E2E INTEGRATION & LOAD TEST SUMMARY
======================================================================
  Total HTTP Requests  : ${totalReqs}
  Overall Failure Rate : ${(failedRate * 100).toFixed(2)}%
  Blast p95 Latency    : ${blastP95 ? blastP95.toFixed(2) + ' ms' : 'N/A'}
  
  Scenarios Executed:
    [1] OTP Blast (1200 req/s target)    : COMPLETE
    [2] Serial Send -> Verify Flow        : COMPLETE
    [3] Carrier 429 & SQS Backpressure   : COMPLETE
======================================================================
`);
  return {};
}
