package otp

import (
	"context"
	"testing"
	"time"
)

func TestStore_MultiChannelTokenRetention(t *testing.T) {
	ctx := context.Background()
	store := GetStore()

	recipient := "+919876543210"

	// 1. User requests WhatsApp OTP
	store.SaveWithChannel(ctx, recipient, "token_whatsapp_123", "whatsapp", 5*time.Minute)

	tokens := store.GetTokens(ctx, recipient)
	if len(tokens) != 1 || tokens[0] != "token_whatsapp_123" {
		t.Fatalf("Expected 1 WhatsApp token, got: %v", tokens)
	}

	// 2. User also requests SMS OTP -> both tokens must be retained
	store.SaveWithChannel(ctx, recipient, "token_sms_456", "sms", 5*time.Minute)

	tokens = store.GetTokens(ctx, recipient)
	if len(tokens) != 2 {
		t.Fatalf("Expected 2 tokens (WhatsApp + SMS), got: %d (%v)", len(tokens), tokens)
	}

	foundWhatsApp := false
	foundSMS := false
	for _, tok := range tokens {
		if tok == "token_whatsapp_123" {
			foundWhatsApp = true
		}
		if tok == "token_sms_456" {
			foundSMS = true
		}
	}

	if !foundWhatsApp || !foundSMS {
		t.Fatalf("Expected both WhatsApp and SMS tokens to exist, foundWhatsApp: %v, foundSMS: %v", foundWhatsApp, foundSMS)
	}

	// 3. User requests a second SMS OTP -> should replace older SMS token but keep WhatsApp
	store.SaveWithChannel(ctx, recipient, "token_sms_789", "sms", 5*time.Minute)
	tokens = store.GetTokens(ctx, recipient)
	if len(tokens) != 2 {
		t.Fatalf("Expected 2 tokens after resending SMS, got: %d (%v)", len(tokens), tokens)
	}

	foundOldSMS := false
	foundNewSMS := false
	for _, tok := range tokens {
		if tok == "token_sms_456" {
			foundOldSMS = true
		}
		if tok == "token_sms_789" {
			foundNewSMS = true
		}
	}
	if foundOldSMS {
		t.Fatalf("Expected old SMS token to be replaced by new SMS token")
	}
	if !foundNewSMS {
		t.Fatalf("Expected new SMS token to be present")
	}

	// 4. Verification deletes all tokens for this recipient
	store.Delete(ctx, recipient)
	tokens = store.GetTokens(ctx, recipient)
	if len(tokens) != 0 {
		t.Fatalf("Expected 0 tokens after Delete, got: %d", len(tokens))
	}
}

func TestStore_TokenAutoExpiration(t *testing.T) {
	ctx := context.Background()
	store := GetStore()

	recipient := "+919999999999"

	// Save token with 1 second expiry
	store.SaveWithChannel(ctx, recipient, "token_expiring_soon", "sms", 1*time.Second)

	tokens := store.GetTokens(ctx, recipient)
	if len(tokens) != 1 {
		t.Fatalf("Expected 1 active token before expiration")
	}

	// Wait 1.1s for expiration
	time.Sleep(1100 * time.Millisecond)

	tokens = store.GetTokens(ctx, recipient)
	if len(tokens) != 0 {
		t.Fatalf("Expected expired token to be excluded, got: %v", tokens)
	}
}

func TestStore_CooldownTenantScopedAndNormalized(t *testing.T) {
	ctx := context.Background()
	store := NewStoreWithClient(nil, "test_otps")

	// 1. First request allowed for tenant-a
	allowed, retryAfter, err := store.CheckAndSetCooldown(ctx, "User@Example.com", "tenant-a", 1*time.Second)
	if err != nil || !allowed || retryAfter != 0 {
		t.Fatalf("expected first send allowed, got allowed=%v retryAfter=%d err=%v", allowed, retryAfter, err)
	}

	// 2. Duplicate normalized recipient on same tenant blocked
	allowed, retryAfter, err = store.CheckAndSetCooldown(ctx, "  user@example.com ", "tenant-a", 1*time.Second)
	if err != nil || allowed || retryAfter <= 0 {
		t.Fatalf("expected duplicate blocked with retryAfter>0, got allowed=%v retryAfter=%d err=%v", allowed, retryAfter, err)
	}

	// 3. Same recipient on a different tenant MUST be allowed
	allowed, _, err = store.CheckAndSetCooldown(ctx, "user@example.com", "tenant-b", 1*time.Second)
	if err != nil || !allowed {
		t.Fatalf("expected different tenant allowed, got allowed=%v err=%v", allowed, err)
	}

	// 4. After cooldown expires, tenant-a is allowed again
	time.Sleep(1100 * time.Millisecond)
	allowed, _, err = store.CheckAndSetCooldown(ctx, "user@example.com", "tenant-a", 1*time.Second)
	if err != nil || !allowed {
		t.Fatalf("expected send allowed after cooldown expiry, got allowed=%v err=%v", allowed, err)
	}
}
