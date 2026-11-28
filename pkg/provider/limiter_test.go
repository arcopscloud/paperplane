package provider

import (
	"context"
	"testing"
	"time"

	"paperplane/pkg/types"
)

func TestRateLimiter_LocalPause(t *testing.T) {
	limiter := GetLimiter()

	if limiter.IsPaused(types.ModeWhatsApp) {
		t.Fatalf("Expected WhatsApp provider not paused initially")
	}

	limiter.PauseProvider(context.Background(), types.ModeWhatsApp, "", 150*time.Millisecond)

	if !limiter.IsPaused(types.ModeWhatsApp) {
		t.Fatalf("Expected WhatsApp provider to be paused")
	}

	time.Sleep(200 * time.Millisecond)

	if limiter.IsPaused(types.ModeWhatsApp) {
		t.Fatalf("Expected WhatsApp provider pause to expire")
	}
}

func TestRateLimiter_IsRateLimitError(t *testing.T) {
	cases := []struct {
		errStr   string
		expected bool
	}{
		{"HTTP 429 Too Many Requests", true},
		{"Meta Graph API error code 130429", true},
		{"Rate limit exceeded", true},
		{"ThrottlingException: Rate exceeded", true},
		{"InvalidParameterException: bad input", false},
		{"Network timeout", false},
	}

	for _, c := range cases {
		got := IsRateLimitError(errWithString(c.errStr))
		if got != c.expected {
			t.Errorf("For error '%s', expected %v, got %v", c.errStr, c.expected, got)
		}
	}
}

type customErr string

func (e customErr) Error() string { return string(e) }
func errWithString(s string) error { return customErr(s) }
