# Paperplane

Serverless, multi-channel OTP & transactional message delivery engine built in Go for AWS Lambda, SQS, DynamoDB, and SES.

Website & Managed Cloud: [usepaperplane.tech](https://usepaperplane.tech)

## Features
- **Multi-Channel OTP Delivery**:
  - **Email** via **AWS SES** (default for email recipients, with custom domain DKIM verification)
  - **WhatsApp** via **Meta WhatsApp Cloud API** (default for phone numbers)
  - **SMS** via **AWS SNS** (`"channel": "sms"`)
- **Serverless Queueing Architecture**: API ingestion Lambda (`cmd/ingest`) + SQS queue + worker dispatcher Lambda (`cmd/dispatcher`) for burst protection and reliable delivery.
- **Built-in Self-Hosted AWS Console (`GET /`)**:
  - Embedded standalone UI (`cmd/ingest/public/index.html`) served directly from your Lambda Function URL.
  - **One-time secret sign-in (no repeated login)**: Enter `PAPERPLANE_SECRET_KEY` once and the console automatically sets a **7-day `HttpOnly` HMAC-signed session cookie (`pp_session`)**, so you stay signed in across reloads without pasting your secret key again (click **Lock / Sign Out** anytime to clear the cookie).
  - Includes **Delivery Logs** (filterable by date), **Send & Verify OTP** tester, **SES Custom Domain & DKIM** DNS table, and a 1-click **Copy AWS Secret CLI** CloudShell helper.
  - Automatically disabled (`404`) when proxied with multi-tenant headers (`X-Tenant-ID` / `tenant_id`) or `PAPERPLANE_DASHBOARD_ENABLED=false`.
- **One-Click Infrastructure**: Deploy into your own AWS account using [`cloudformation.yaml`](./cloudformation.yaml).

## API Endpoints (`cmd/ingest`)

Authenticate API requests using `Authorization: Bearer <PAPERPLANE_SECRET_KEY>`, `X-Paperplane-Secret`, `X-API-Key`, or the `pp_session` dashboard cookie.

- `GET /` — Paperplane Console
- `POST /send` — Generate (or accept) an OTP and queue delivery via Email, WhatsApp, or SMS
- `POST /verify` — Verify a submitted OTP for a recipient
- `GET /logs` — Query delivery logs (supports `?date=YYYY-MM-DD`)
- `POST /domain/verify` — Register a custom domain in AWS SES and return DKIM CNAME records
- `GET /domain/status?domain=...` — Check AWS SES domain verification status and DKIM records
- `GET /health` — Health check

## OTP Flow

1. **Send OTP (`POST /send`)**
   - Email (`{"to": "user@example.com"}`) → routes via **AWS SES**
   - Phone (`{"to": "+918xxxxxxx0"}`) → routes via **WhatsApp** (or `"channel": "sms"` for **AWS SNS**)
   - Response:
     ```json
     {"id": "msg_otp_...", "status": "queued", "to": "+918xxxxxxx0", "channel": "whatsapp", "expires_in": 300}
     ```
2. **Verify OTP (`POST /verify`)**
   - Request: `{"to": "+918xxxxxxx0", "otp": "849201"}`
   - Response: `{"verified": true, "recipient": "+918xxxxxxx0"}`

## Self-Hosting on AWS

Deploy [`cloudformation.yaml`](./cloudformation.yaml) in your AWS account to provision the DynamoDB tables (`paperplane_otps`, `paperplane_logs`, `paperplane_usage`), SQS queue, IAM roles, and Lambda functions.

To retrieve your `PAPERPLANE_SECRET_KEY` later in AWS CloudShell:

```bash
aws lambda get-function-configuration \
  --function-name paperplane-ingest \
  --region us-east-1 \
  --query 'Environment.Variables.PAPERPLANE_SECRET_KEY' \
  --output text
```

## Repository Layout
- `cmd/ingest`: Lambda Function URL API handler + embedded self-hosted console (`public/index.html`)
- `cmd/dispatcher`: SQS consumer Lambda dispatching Email (SES), WhatsApp (Meta), and SMS (SNS)
- `pkg/`: OTP generation/storage, AWS DynamoDB/SES/SNS & WhatsApp adapters
- `sdk/`: Client SDKs
- `test/` & `run_tests.sh`: Integration and unit tests
- `cloudformation.yaml`: AWS CloudFormation template for self-hosted deployment

## License
Source-available under [LICENSE](./LICENSE) (**No Reselling**):
- **Allowed**: Self-host and run Paperplane in your own AWS account for your own personal or commercial apps.
- **Not allowed**: Reselling, white-labeling, or offering Paperplane as a hosted/managed SaaS API to third parties without permission (`parthtiw710@usepaperplane.tech`).
