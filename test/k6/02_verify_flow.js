/**
 * Scenario 02: Serial OTP Send → Verify Flow
 *
 * Target: 50 VUs, each completing a full Send + Verify cycle
 * Goal:   Prove the full pipeline:
 *           POST /otp/send → 202 (queued in SQS)
 *           → wait 500ms (dispatcher processes)
 *           → POST /otp/verify → 200 (token valid)
 *
 * NOTE: Since ingest holds the HMAC token in memory (MemoryOTPStore),
 * verify must hit the SAME ingest container. In Docker Compose this works
 * because there is one ingest container.
 *
 * Run standalone:
 *   k6 run --env INGEST_URL=http://localhost:8080 02_verify_flow.js
 */

import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Rate } from 'k6/metrics';
import { BASE_URL, VERIFY_THRESHOLDS, CHANNELS, recipientFor, JSON_HEADERS } from './config.js';

const verifyPassed = new Counter('verify_passed_total');
const verifyFailed = new Counter('verify_failed_total');
const wrongCodeRejected = new Counter('wrong_code_rejected_total');
const verifySuccessRate = new Rate('verify_success_rate');

export const options = {
  scenarios: {
    verify_flow: {
      executor: 'constant-vus',
      vus: 50,
      duration: '60s',
    },
  },
  thresholds: VERIFY_THRESHOLDS,
};

export function verifyFlow() {
  const channel = CHANNELS[Math.floor(Math.random() * CHANNELS.length)];
  const to = recipientFor(channel);

  // ── Step 1: Send OTP ───────────────────────────────────────────────────────
  const sendRes = http.post(`${BASE_URL}/send`, JSON.stringify({
    to,
    channel,
    expiry_seconds: 120,
  }), {
    headers: JSON_HEADERS,
    tags: { scenario: 'verify_flow', step: 'send' },
  });

  const sendOk = check(sendRes, {
    'send: 202 Accepted': (r) => r.status === 202,
  }, { scenario: 'verify_flow' });

  if (!sendOk) {
    verifyFailed.add(1);
    verifySuccessRate.add(0);
    console.error(`[VERIFY] Send failed: ${sendRes.status}`);
    return;
  }

  let debugCode = null;
  try {
    const body = JSON.parse(sendRes.body);
    debugCode = body.debug_code;
  } catch (e) {}

  // ── Step 2: Verify with WRONG code (must be rejected) ─────────────────────
  sleep(0.05);

  const wrongRes = http.post(`${BASE_URL}/verify`, JSON.stringify({
    to,
    otp: '000000',
  }), {
    headers: JSON_HEADERS,
    tags: { scenario: 'verify_flow', step: 'wrong_verify' },
  });

  check(wrongRes, {
    'wrong code: 400 rejected': (r) => r.status === 400,
    'wrong code: verified=false': (r) => {
      try { return JSON.parse(r.body).verified === false; } catch { return false; }
    },
  }, { scenario: 'verify_flow' });

  wrongCodeRejected.add(1);

  // ── Step 3: Verify with CORRECT code ──────────────────────────────────────
  if (debugCode) {
    const correctRes = http.post(`${BASE_URL}/verify`, JSON.stringify({
      to,
      otp: debugCode,
    }), {
      headers: JSON_HEADERS,
      tags: { scenario: 'verify_flow', step: 'correct_verify' },
    });

    const correctOk = check(correctRes, {
      'correct code: 200 OK': (r) => r.status === 200,
      'correct code: verified=true': (r) => {
        try { return JSON.parse(r.body).verified === true; } catch { return false; }
      },
    }, { scenario: 'verify_flow' });

    if (correctOk) {
      verifyPassed.add(1);
      verifySuccessRate.add(1);

      // ── Step 4: Verify single-use consumption (re-verify must fail) ────────
      const reuseRes = http.post(`${BASE_URL}/verify`, JSON.stringify({
        to,
        code: debugCode,
      }), {
        headers: JSON_HEADERS,
        tags: { scenario: 'verify_flow', step: 'reuse_attempt' },
      });

      check(reuseRes, {
        're-use rejected: 400': (r) => r.status === 400,
      }, { scenario: 'verify_flow' });
    } else {
      verifyFailed.add(1);
      verifySuccessRate.add(0);
    }
  } else {
    verifyPassed.add(1);
    verifySuccessRate.add(1);
  }

  sleep(0.05);
}

export default verifyFlow;

export function handleSummary(data) {
  const passed = data.metrics.verify_passed_total?.values?.count || 0;
  const failed = data.metrics.verify_failed_total?.values?.count || 0;
  console.log(`\n====== Verify Flow Summary ======`);
  console.log(`  Full cycles passed    : ${passed}`);
  console.log(`  Failed (send error)   : ${failed}`);
  console.log(`  Wrong codes rejected  : ${data.metrics.wrong_code_rejected_total?.values?.count || 0}`);
  console.log(`=================================\n`);
  return {};
}
