package pp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Global configuration — no init required!
// Usage:
//   import "github.com/arcops/paperplane/sdk/pp"
//   pp.APIKey = "pp_live_xxxx"
//   res, err := pp.Send("+918279012305")
//   ver, err := pp.Verify("+918279012305", "375666")
//   logs, err := pp.Logs(10)
var (
	APIKey     = getEnv("NEXT_PUBLIC_PAPERPLANE_KEY", getEnv("PAPERPLANE_API_KEY", getEnv("ARCOPS_API_KEY", "")))
	BaseURL    = getEnv("NEXT_PUBLIC_PAPERPLANE_URL", getEnv("PAPERPLANE_URL", "https://api.arcopscloud.in"))
	HTTPClient = &http.Client{Timeout: 15 * time.Second}
)

type SendOtpResult struct {
	Status    string `json:"status"`
	To        string `json:"to"`
	Channel   string `json:"channel,omitempty"`
	ID        string `json:"id,omitempty"`
	ExpiresIn int    `json:"expires_in,omitempty"`
	Error     string `json:"error,omitempty"`
}

type VerifyOtpResult struct {
	Verified  bool   `json:"verified"`
	Recipient string `json:"recipient,omitempty"`
	Error     string `json:"error,omitempty"`
}

type DeliveryLogItem struct {
	ID        string `json:"id"`
	To        string `json:"to"`
	Channel   string `json:"channel,omitempty"`
	Status    string `json:"status"`
	CreatedAt string `json:"createdAt"`
}

type LogsResponse struct {
	Date     string            `json:"date,omitempty"`
	Count    int               `json:"count"`
	Logs     []DeliveryLogItem `json:"logs"`
	TenantID string            `json:"tenant_id,omitempty"`
	Error    string            `json:"error,omitempty"`
}

type LogFilterOptions struct {
	Date  string
	Limit int
}

// Send triggers an OTP to email or mobile number (auto-detects channel).
func Send(to string) (*SendOtpResult, error) {
	var res SendOtpResult
	err := request("POST", "/send", map[string]string{"to": to}, &res)
	return &res, err
}

// Verify validates the OTP code submitted by the user.
func Verify(to, otp string) (*VerifyOtpResult, error) {
	var res VerifyOtpResult
	err := request("POST", "/verify", map[string]string{"to": to, "otp": strings.TrimSpace(otp)}, &res)
	return &res, err
}

// Logs fetches delivery history with optional limit (e.g. Logs(10) or Logs(LogFilterOptions{Limit: 20, Date: "2026-11-12"})).
func Logs(opts ...interface{}) (*LogsResponse, error) {
	limit := 50
	date := ""

	if len(opts) > 0 {
		switch v := opts[0].(type) {
		case int:
			limit = v
		case LogFilterOptions:
			if v.Limit > 0 {
				limit = v.Limit
			}
			date = v.Date
		}
	}

	qs := "?limit=" + strconv.Itoa(limit)
	if date != "" {
		qs += "&date=" + url.QueryEscape(date)
	}

	var res LogsResponse
	err := request("GET", "/logs"+qs, nil, &res)
	return &res, err
}

func request(method, endpoint string, bodyData interface{}, out interface{}) error {
	if APIKey == "" {
		return fmt.Errorf("paperplane: pp.APIKey is not set. Please set pp.APIKey = \"pp_live_...\" or set PAPERPLANE_API_KEY environment variable")
	}

	var bodyReader io.Reader
	if bodyData != nil && method == "POST" {
		b, err := json.Marshal(bodyData)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewBuffer(b)
	}

	u := strings.TrimRight(BaseURL, "/") + endpoint
	req, err := http.NewRequest(method, u, bodyReader)
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+APIKey)
	req.Header.Set("X-Paperplane-Secret", APIKey)
	req.Header.Set("User-Agent", "paperplane-go-sdk/0.1.0")

	resp, err := HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	if out != nil {
		_ = json.Unmarshal(respBytes, out)
	}

	if resp.StatusCode >= 400 {
		return fmt.Errorf("paperplane error (HTTP %d): %s", resp.StatusCode, string(respBytes))
	}

	return nil
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

