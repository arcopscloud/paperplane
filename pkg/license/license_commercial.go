//go:build licensed

package license

import (
	"context"
	"net/http"
	"os"
	"time"
)

// CheckLicense verifies that the deployment is authorized under an active AWS Marketplace subscription
func CheckLicense(ctx context.Context) (bool, string) {
	licenseKey := os.Getenv("PAPERLANE_LICENSE_KEY")
	if licenseKey == "" {
		return false, "Commercial AWS Marketplace build requires an active PAPERLANE_LICENSE_KEY"
	}

	verifyURL := os.Getenv("ARCAUTH_VERIFY_URL")
	if verifyURL == "" {
		verifyURL = "https://auth.arcopscloud.in/v1/marketplace/verify"
	}

	client := &http.Client{Timeout: 3 * time.Second}
	req, err := http.NewRequestWithContext(ctx, "POST", verifyURL, nil)
	if err != nil {
		return true, "" // Grace period: don't block on request creation error
	}
	req.Header.Set("Authorization", "Bearer "+licenseKey)
	req.Header.Set("X-AWS-Account-ID", os.Getenv("AWS_ACCOUNT_ID"))

	resp, err := client.Do(req)
	if err != nil {
		// Network error / transient downtime: allow grace period
		return true, ""
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusForbidden {
		return false, "AWS Marketplace subscription inactive or cancelled"
	}

	return true, ""
}
