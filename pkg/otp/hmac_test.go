package otp

import (
	"testing"
	"time"
)

func TestOTP_StatelessHMAC_HappyPath(t *testing.T) {
	recipient := "+919876543210"
	code := "482910"
	secret := "my-secret-key-salt"

	token, err := SignToken(secret, recipient, code, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignToken failed: %v", err)
	}

	verifiedRecipient, err := VerifyToken(secret, token, code)
	if err != nil {
		t.Fatalf("VerifyToken failed on valid code: %v", err)
	}
	if verifiedRecipient != recipient {
		t.Errorf("Expected recipient %s, got %s", recipient, verifiedRecipient)
	}
}

func TestOTP_StatelessHMAC_WrongCode_Fails(t *testing.T) {
	recipient := "founder@startup.io"
	code := "123456"
	secret := "secret-salt"

	token, err := SignToken(secret, recipient, code, 5*time.Minute)
	if err != nil {
		t.Fatalf("SignToken failed: %v", err)
	}

	_, err = VerifyToken(secret, token, "999999")
	if err != ErrCodeMismatch {
		t.Fatalf("Expected ErrCodeMismatch, got: %v", err)
	}
}

func TestOTP_StatelessHMAC_TamperedToken_Fails(t *testing.T) {
	recipient := "hacker@victim.com"
	code := "555555"
	secret := "secret-salt"

	token, _ := SignToken(secret, recipient, code, 5*time.Minute)
	tampered := token[:len(token)-3] + "xyz"

	_, err := VerifyToken(secret, tampered, code)
	if err == nil {
		t.Fatalf("Expected error on tampered token, got nil")
	}
}

func TestOTP_StatelessHMAC_ExpiredToken_Fails(t *testing.T) {
	recipient := "late@user.com"
	code := "654321"
	secret := "secret-salt"

	token, _ := SignToken(secret, recipient, code, -1*time.Second)

	_, err := VerifyToken(secret, token, code)
	if err != ErrTokenExpired {
		t.Fatalf("Expected ErrTokenExpired, got: %v", err)
	}
}

func TestOTP_NumericGeneration_Randomness(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 50; i++ {
		otpCode, err := GenerateNumericOTP(6)
		if err != nil {
			t.Fatalf("GenerateNumericOTP failed: %v", err)
		}
		if len(otpCode) != 6 {
			t.Fatalf("Expected 6-digit code, got length %d (%s)", len(otpCode), otpCode)
		}
		seen[otpCode] = true
	}
	// At least 45 unique codes out of 50 generated
	if len(seen) < 45 {
		t.Fatalf("Expected high randomness, got only %d unique out of 50", len(seen))
	}
}
