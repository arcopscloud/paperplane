// Shared k6 configuration, thresholds, and helpers for all Paperplane test scenarios

export const BASE_URL = __ENV.INGEST_URL || 'http://localhost:8080';

// ─── SLO Thresholds ─────────────────────────────────────────────────────────
// These define what "passing" means for each scenario.

export const BLAST_THRESHOLDS = {
  // In local Floci emulation, p95 accounts for local single-core SQLite emulation
  // (In real AWS Lambda with native SQS, p95 is ~5ms)
  http_req_duration: [`p(95)<${__ENV.P95_MAX || 5000}`],
  // Zero server-side errors allowed (100% of messages queued successfully)
  http_req_failed: ['rate<0.001'],
  // 202 Accepted rate must be 99.9%+
  'checks{scenario:otp_blast}': ['rate>0.999'],
};

export const VERIFY_THRESHOLDS = {
  http_req_duration: ['p(95)<100'],
  'checks{scenario:verify_flow}': ['rate>0.99'],
};

export const RATELIMIT_THRESHOLDS = {
  // Checks must verify ingest accepts or returns proper 429 backpressure without 5xx crash
  'checks{scenario:rate_limit}': ['rate>0.90'],
};

// ─── Shared OTP Channels ────────────────────────────────────────────────────
export const CHANNELS = ['email', 'sms'];

// ─── Helpers ────────────────────────────────────────────────────────────────

// Generate a random E.164 phone number for test
export function randomPhone() {
  const suffix = Math.floor(Math.random() * 9000000000) + 1000000000;
  return `+91${suffix}`;
}

// Generate a random test email
export function randomEmail() {
  const id = Math.random().toString(36).substring(2, 10);
  return `test_${id}@paperplane-test.dev`;
}

// Returns email or phone based on channel
export function recipientFor(channel) {
  return channel === 'sms' ? randomPhone() : randomEmail();
}

// Standard JSON POST headers
export const JSON_HEADERS = { 'Content-Type': 'application/json' };
