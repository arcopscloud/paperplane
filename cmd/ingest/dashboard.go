package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

//go:embed public/index.html
var dashboardHTML []byte

//go:embed public/paperplane.png
var paperplaneIcon []byte

const (
	dashboardCookieName = "pp_session"
	dashboardSessionTTL = 7 * 24 * time.Hour
)

// isStandaloneDashboardAllowed blocks the embedded dashboard on ArcOps MT proxied requests
// (which carry X-Tenant-ID / tenant_id) or when explicitly disabled via env.
func isStandaloneDashboardAllowed(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PAPERPLANE_DASHBOARD_ENABLED")), "false") {
		return false
	}
	if r == nil {
		return true
	}
	if strings.TrimSpace(r.Header.Get("X-Tenant-ID")) != "" {
		return false
	}
	if strings.TrimSpace(r.URL.Query().Get("tenant_id")) != "" {
		return false
	}
	return true
}

func secretFingerprint(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:8])
}

func sessionSigningKey(expectedSecret string) []byte {
	k := strings.TrimSpace(secretKey)
	if k == "" || k == "arcops-default-otp-secret-key-change-in-prod" {
		if expectedSecret != "" {
			return []byte(expectedSecret)
		}
	}
	return []byte(k)
}

func signDashboardSession(expectedSecret string, now time.Time) string {
	exp := now.Add(dashboardSessionTTL).Unix()
	fp := secretFingerprint(expectedSecret)
	payload := strconv.FormatInt(exp, 10) + "." + fp
	mac := hmac.New(sha256.New, sessionSigningKey(expectedSecret))
	mac.Write([]byte(payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + sig
}

func validateDashboardCookie(r *http.Request, expectedSecret string) bool {
	if !isStandaloneDashboardAllowed(r) {
		return false
	}
	c, err := r.Cookie(dashboardCookieName)
	if err != nil || strings.TrimSpace(c.Value) == "" {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	fp := parts[1]
	expectedFP := secretFingerprint(expectedSecret)
	if subtle.ConstantTimeCompare([]byte(fp), []byte(expectedFP)) != 1 {
		return false
	}
	payload := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, sessionSigningKey(expectedSecret))
	mac.Write([]byte(payload))
	expectedSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(parts[2]), []byte(expectedSig)) == 1
}

func isHTTPSRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func handleDashboardIcon(w http.ResponseWriter, r *http.Request) {
	if !isStandaloneDashboardAllowed(r) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(paperplaneIcon)
}

func handleDashboardPage(w http.ResponseWriter, r *http.Request) {
	if !isStandaloneDashboardAllowed(r) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(dashboardHTML)
}

func handleDashboardSessionCheck(w http.ResponseWriter, r *http.Request) {
	if !isStandaloneDashboardAllowed(r) {
		http.NotFound(w, r)
		return
	}
	expectedSecret := os.Getenv("PAPERPLANE_SECRET_KEY")
	w.Header().Set("Content-Type", "application/json")
	if expectedSecret != "" && !validateDashboardCookie(r, expectedSecret) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"authenticated":false}`))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"authenticated":true}`))
}

func handleDashboardSessionLogin(w http.ResponseWriter, r *http.Request) {
	if !isStandaloneDashboardAllowed(r) {
		http.NotFound(w, r)
		return
	}
	expectedSecret := os.Getenv("PAPERPLANE_SECRET_KEY")
	var req struct {
		APIKey string `json:"api_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(expectedSecret) == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"PAPERPLANE_SECRET_KEY not configured"}`))
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(req.APIKey)), []byte(expectedSecret)) != 1 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid PAPERPLANE_SECRET_KEY"}`))
		return
	}

	token := signDashboardSession(expectedSecret, time.Now())
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(dashboardSessionTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"authenticated":true}`))
}

func handleDashboardLogout(w http.ResponseWriter, r *http.Request) {
	if !isStandaloneDashboardAllowed(r) {
		http.NotFound(w, r)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     dashboardCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"authenticated":false}`))
}

