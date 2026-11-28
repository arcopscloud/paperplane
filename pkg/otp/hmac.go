package otp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
)

var (
	ErrInvalidToken = errors.New("invalid or corrupted token format")
	ErrTokenExpired = errors.New("OTP token has expired")
	ErrCodeMismatch = errors.New("invalid OTP verification code")
)

// GenerateNumericOTP generates a secure random N-digit OTP code string
func GenerateNumericOTP(length int) (string, error) {
	if length <= 0 {
		length = 6
	}
	const digits = "0123456789"
	result := make([]byte, length)
	for i := 0; i < length; i++ {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(digits))))
		if err != nil {
			return "", err
		}
		result[i] = digits[num.Int64()]
	}
	return string(result), nil
}

// SignToken generates a stateless HMAC-signed token for an OTP
func SignToken(secretKey, recipient, code string, expiryDuration time.Duration) (string, error) {
	if expiryDuration == 0 {
		expiryDuration = 5 * time.Minute
	}
	expiry := time.Now().Add(expiryDuration).Unix()

	// Payload message format: recipient:code:expiry
	data := fmt.Sprintf("%s:%s:%d", recipient, code, expiry)

	mac := hmac.New(sha256.New, []byte(secretKey))
	mac.Write([]byte(data))
	sigHex := hex.EncodeToString(mac.Sum(nil))

	// Raw token: recipient|expiry|sigHex
	rawToken := fmt.Sprintf("%s|%d|%s", recipient, expiry, sigHex)
	return base64.URLEncoding.EncodeToString([]byte(rawToken)), nil
}

// VerifyToken verifies the user-submitted code against the signed token
func VerifyToken(secretKey, tokenStr, submittedCode string) (string, error) {
	decodedBytes, err := base64.URLEncoding.DecodeString(tokenStr)
	if err != nil {
		return "", ErrInvalidToken
	}

	parts := strings.Split(string(decodedBytes), "|")
	if len(parts) != 3 {
		return "", ErrInvalidToken
	}

	recipient := parts[0]
	expiryUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", ErrInvalidToken
	}
	expectedSigHex := parts[2]

	// 1. Check expiration
	if time.Now().Unix() > expiryUnix {
		return recipient, ErrTokenExpired
	}

	// 2. Compute expected HMAC with submitted code
	data := fmt.Sprintf("%s:%s:%d", recipient, submittedCode, expiryUnix)
	mac := hmac.New(sha256.New, []byte(secretKey))
	mac.Write([]byte(data))
	actualSigHex := hex.EncodeToString(mac.Sum(nil))

	// 3. Constant-time comparison to prevent timing attacks
	if subtle.ConstantTimeCompare([]byte(actualSigHex), []byte(expectedSigHex)) != 1 {
		return recipient, ErrCodeMismatch
	}

	return recipient, nil
}
