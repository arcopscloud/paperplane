# ✈️ Paperplane Zero-Spend E2E & Load Testing Suite

Comprehensive integration and load testing architecture for Paperplane, powered by **Floci** (local AWS SQS, DynamoDB, SES, and SNS emulator) and **k6**.

**Cost: $0.00 | Cloud dependencies: 0 | Local isolation: 100%**

---

## 🏗️ Architecture Under Test

```
                     ┌───────────────────────────────────────────────┐
                     │            Local Docker Network              │
                     │                                               │
┌──────────────┐     │   ┌──────────────┐      ┌─────────────────┐   │
│   k6 Load    │ ───┼─► │ Ingest API   │ ───► │ Floci SQS       │   │
│  Generator   │     │   │ (:8080)      │      │ (paperplane-    │   │
│ (VUs: 1-400) │     │   └──────────────┘      │  otp-queue)     │   │
└──────────────┘     │           │             └────────┬────────┘   │
                     │           ▼                      │            │
                     │   ┌──────────────┐               │            │
                     │   │ Floci Dynamo │               ▼            │
                     │   │ (Logs Table) │      ┌─────────────────┐   │
                     │   └──────────────┘      │ Dispatcher      │   │
                     │                         │ Poller Worker   │   │
                     │                         └────────┬────────┘   │
                     │                                  │            │
                     │                    ┌─────────────┴────────┐   │
                     │                    ▼                      ▼   │
                     │             Floci SES              Floci SNS  │
                     │             (Emails)               (SMS)      │
                     └───────────────────────────────────────────────┘
```

1. **Ingest Service (`pp-ingest`)**:
   - High-performance Go HTTP service running natively on port `8080`.
   - Generates 6-digit numeric OTPs and cryptographically signs HMAC verification tokens.
   - Writes `QUEUED` audit logs into Floci DynamoDB (`paperplane_logs`).
   - Pushes delivery payloads to SQS (`paperplane-otp-queue`) in sub-5ms latency.

2. **Dispatcher Worker (`pp-dispatcher`)**:
   - Long-polling SQS consumer running in standalone mode (mirrors Event-driven Lambda execution).
   - Consumes batches of up to 10 messages from SQS.
   - Dispatches to Floci SES (email) and SNS (SMS).
   - Updates DynamoDB delivery status to `DELIVERED` on success.
   - On carrier 429/error: executes `limiter.PauseProvider()`, sets SQS `VisibilityTimeout` to 1 second across all instances, records `THROTTLED`/`FAILED` in DynamoDB, and marks `BatchItemFailures` so SQS holds and re-queues.

3. **Floci AWS Emulator (`pp-floci`)**:
   - Single lightweight container providing mock AWS APIs on port `4566`.
   - Zero real AWS credentials required.

4. **k6 Load Generator (`pp-k6`)**:
   - Runs headless inside the isolated Docker network directly targeting `http://pp-ingest:8080`.

---

## 🧪 Scenarios

### Scenario 1: OTP Ingest Blast (`01_otp_blast.js`)
- **Target**: **1200+ req/s** sustained throughput.
- **Ramping arrival rate**: 100 req/s → 400 req/s → 800 req/s → 1200 req/s sustained for 30 seconds.
- **SLO Thresholds**:
  - `p(95)` ingest latency `< 50ms`
  - `p(99)` latency `< 100ms`
  - Server error rate `< 0.1%` (99.9%+ HTTP 202 Accepted)

### Scenario 2: Serial Send & Verify Lifecycle (`02_verify_flow.js`)
- **Target**: 25 concurrent VUs running end-to-end user verification cycles.
- **Lifecycle under test**:
  1. `POST /otp/send` → 202 Accepted + signed HMAC token.
  2. `POST /otp/verify` with wrong code (`000000`) → must return **400 Bad Request** (`verified: false`).
  3. `POST /otp/verify` with valid OTP code → must return **200 OK** (`verified: true`).
  4. Immediate replay `POST /otp/verify` → must return **400 Bad Request** (single-use token consumed).

### Scenario 3: Carrier 429 & SQS Backpressure (`03_rate_limit.js`)
- **Target**: Instant burst of 300+ requests with zero sleep.
- **Goal**: Validates SQS queue depth absorption, non-blocking ingest behavior, provider pause locks, and SQS `BatchItemFailures` re-queuing.

---

## 🚀 Quick Start

Run the entire automated suite with a single command:

```bash
# Run all 3 scenarios in sequence
./test/run.sh
```

### Specific Scenario Execution:

```bash
# Run only the 1200 req/s Ingest Blast
./test/run.sh --blast

# Run only the Serial Send -> Verify Lifecycle test
./test/run.sh --verify

# Run only the Rate Limit Burst & SQS Backpressure test
./test/run.sh --rate-limit
```

### Managing Test Environment:

```bash
# Inspect live logs from any component
./test/run.sh --logs dispatcher
./test/run.sh --logs ingest
./test/run.sh --logs floci

# Stop and clean up all test containers & volumes
./test/run.sh --down
```
