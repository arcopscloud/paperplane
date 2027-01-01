package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paperplane/pkg/types"

	"github.com/aws/aws-sdk-go-v2/service/sesv2"
)

type mockSESClient struct {
	fn    func(ctx context.Context, params *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error)
	calls []*sesv2.SendEmailInput
}

func (m *mockSESClient) SendEmail(ctx context.Context, params *sesv2.SendEmailInput, _ ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error) {
	m.calls = append(m.calls, params)
	if m.fn != nil {
		return m.fn(ctx, params)
	}
	return &sesv2.SendEmailOutput{}, nil
}

func newTestProvider(primary, fallback sesEmailAPI, now time.Time) *SESProvider {
	cur := now
	return &SESProvider{
		primaryAPI:     primary,
		fallbackAPI:    fallback,
		primaryRegion:  "ap-south-1",
		fallbackRegion: "us-east-1",
		reportEmail:    "parthtiw710@gmail.com",
		defaultSender:  "noreply@usepaperplane.tech",
		primaryTimeout: 200 * time.Millisecond,
		alertTimeout:   200 * time.Millisecond,
		burstCooldown:  2 * time.Second,
		nowFn:          func() time.Time { return cur },
	}
}

func TestSESFailover_NormalUsesPrimaryOnly(t *testing.T) {
	primary := &mockSESClient{}
	fallback := &mockSESClient{}
	p := newTestProvider(primary, fallback, time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC))

	err := p.SendEmail(context.Background(), types.MessagePayload{
		From:    "auth@example.com",
		To:      "user@example.com",
		Subject: "OTP",
		Body:    "123456",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(primary.calls) != 1 || len(fallback.calls) != 0 {
		t.Fatalf("expected 1 primary and 0 fallback calls, got primary=%d fallback=%d", len(primary.calls), len(fallback.calls))
	}
}

func TestSESFailover_BurstBypassAndRecovery(t *testing.T) {
	now := time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	failBurst := true
	primary := &mockSESClient{
		fn: func(_ context.Context, _ *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error) {
			if failBurst {
				return nil, errors.New("ThrottlingException: Maximum sending rate exceeded")
			}
			return &sesv2.SendEmailOutput{}, nil
		},
	}
	fallback := &mockSESClient{}
	p := newTestProvider(primary, fallback, now)
	p.nowFn = func() time.Time { return now }

	msg := types.MessagePayload{From: "auth@example.com", To: "user@example.com", Subject: "OTP", Body: "123456"}

	// 1. Burst error -> bypasses to fallback, no alert email
	if err := p.SendEmail(context.Background(), msg); err != nil {
		t.Fatalf("expected fallback success, got %v", err)
	}
	if len(primary.calls) != 1 || len(fallback.calls) != 1 {
		t.Fatalf("expected primary=1 fallback=1, got primary=%d fallback=%d", len(primary.calls), len(fallback.calls))
	}

	// 2. Within 2s cooldown -> goes straight to fallback (primary skipped)
	now = now.Add(1 * time.Second)
	if err := p.SendEmail(context.Background(), msg); err != nil {
		t.Fatalf("expected cooldown fallback success, got %v", err)
	}
	if len(primary.calls) != 1 || len(fallback.calls) != 2 {
		t.Fatalf("expected primary still 1 and fallback=2 during cooldown, got primary=%d fallback=%d", len(primary.calls), len(fallback.calls))
	}

	// 3. After 2s cooldown -> returns to primary automatically
	failBurst = false
	now = now.Add(2 * time.Second)
	if err := p.SendEmail(context.Background(), msg); err != nil {
		t.Fatalf("expected primary recovery success, got %v", err)
	}
	if len(primary.calls) != 2 || len(fallback.calls) != 2 {
		t.Fatalf("expected primary=2 fallback=2 after recovery, got primary=%d fallback=%d", len(primary.calls), len(fallback.calls))
	}
}

func TestSESFailover_DailyQuotaShiftsForDayAndAlertsOnce(t *testing.T) {
	now := time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	primary := &mockSESClient{
		fn: func(_ context.Context, _ *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error) {
			return nil, errors.New("Daily message quota exceeded")
		},
	}
	fallback := &mockSESClient{}
	p := newTestProvider(primary, fallback, now)
	p.nowFn = func() time.Time { return now }

	msg := types.MessagePayload{From: "customer@custom.dev", To: "user@example.com", Subject: "OTP", Body: "123456"}

	// First call triggers day pause + fallback send + 1 alert email (using DEFAULT_SENDER)
	if err := p.SendEmail(context.Background(), msg); err != nil {
		t.Fatalf("expected fallback success, got %v", err)
	}
	if len(primary.calls) != 1 || len(fallback.calls) != 2 {
		t.Fatalf("expected primary=1 fallback=2 (OTP + alert), got primary=%d fallback=%d", len(primary.calls), len(fallback.calls))
	}
	alertCall := fallback.calls[1]
	if got := *alertCall.FromEmailAddress; got != "noreply@usepaperplane.tech" {
		t.Fatalf("expected alert From to prefer DEFAULT_SENDER, got %q", got)
	}
	if got := alertCall.Destination.ToAddresses[0]; got != "parthtiw710@gmail.com" {
		t.Fatalf("expected alert To parthtiw710@gmail.com, got %q", got)
	}
	if !strings.Contains(*alertCall.Content.Simple.Subject.Data, "daily_quota_exceeded") {
		t.Fatalf("unexpected alert subject: %q", *alertCall.Content.Simple.Subject.Data)
	}

	// Second call same day skips primary and sends NO extra alert
	now = now.Add(2 * time.Hour)
	if err := p.SendEmail(context.Background(), msg); err != nil {
		t.Fatalf("expected fallback success, got %v", err)
	}
	if len(primary.calls) != 1 || len(fallback.calls) != 3 {
		t.Fatalf("expected primary=1 fallback=3 (no extra alert), got primary=%d fallback=%d", len(primary.calls), len(fallback.calls))
	}

	// Next UTC day re-probes primary
	now = time.Date(2027, 1, 2, 0, 0, 1, 0, time.UTC)
	if err := p.SendEmail(context.Background(), msg); err != nil {
		t.Fatalf("expected fallback success on next day probe, got %v", err)
	}
	if len(primary.calls) != 2 {
		t.Fatalf("expected primary re-probe on next UTC day, got primary=%d", len(primary.calls))
	}
}

func TestSESFailover_PrimaryTimeoutTriggersUnexpectedAlert(t *testing.T) {
	now := time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC)
	primary := &mockSESClient{
		fn: func(ctx context.Context, _ *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	fallback := &mockSESClient{}
	p := newTestProvider(primary, fallback, now)
	p.primaryTimeout = 50 * time.Millisecond

	err := p.SendEmail(context.Background(), types.MessagePayload{
		From: "auth@example.com", To: "user@example.com", Subject: "OTP", Body: "123456",
	})
	if err != nil {
		t.Fatalf("expected fallback success on timeout, got %v", err)
	}
	if len(fallback.calls) != 2 {
		t.Fatalf("expected OTP + 1 unexpected_outage alert on fallback, got %d", len(fallback.calls))
	}
	if !strings.Contains(*fallback.calls[1].Content.Simple.Subject.Data, "unexpected_outage") {
		t.Fatalf("unexpected alert subject: %q", *fallback.calls[1].Content.Simple.Subject.Data)
	}
}

func TestSESFailover_PermanentErrorDoesNotFailover(t *testing.T) {
	primary := &mockSESClient{
		fn: func(_ context.Context, _ *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error) {
			return nil, errors.New("MessageRejected: Email address is not verified")
		},
	}
	fallback := &mockSESClient{}
	p := newTestProvider(primary, fallback, time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC))

	err := p.SendEmail(context.Background(), types.MessagePayload{
		From: "auth@example.com", To: "bad@example.com", Subject: "OTP", Body: "123456",
	})
	if err == nil {
		t.Fatalf("expected permanent error to be returned")
	}
	if len(fallback.calls) != 0 {
		t.Fatalf("expected 0 fallback calls on permanent error, got %d", len(fallback.calls))
	}
}

func TestSESFailover_BothRegionsFailReturnsError(t *testing.T) {
	primary := &mockSESClient{
		fn: func(_ context.Context, _ *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error) {
			return nil, errors.New("ThrottlingException: Maximum sending rate exceeded")
		},
	}
	fallback := &mockSESClient{
		fn: func(_ context.Context, _ *sesv2.SendEmailInput) (*sesv2.SendEmailOutput, error) {
			return nil, errors.New("ThrottlingException: Maximum sending rate exceeded")
		},
	}
	p := newTestProvider(primary, fallback, time.Date(2027, 1, 1, 6, 0, 0, 0, time.UTC))

	err := p.SendEmail(context.Background(), types.MessagePayload{
		From: "auth@example.com", To: "user@example.com", Subject: "OTP", Body: "123456",
	})
	if err == nil {
		t.Fatalf("expected error when both regions fail")
	}
}

