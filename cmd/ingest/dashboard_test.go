package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDashboardAccessAndCookieAuth(t *testing.T) {
	prevLogStore := logStore
	logStore = nil
	defer func() { logStore = prevLogStore }()

	t.Setenv("PAPERPLANE_SECRET_KEY", "pp_secret_test_123")
	t.Setenv("PAPERPLANE_DASHBOARD_ENABLED", "")
	r := SetupRouter()

	// 1. Standalone GET / serves HTML without leaking secret
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rr.Code)
	}
	if strings.Contains(rr.Body.String(), "pp_secret_test_123") {
		t.Fatal("GET / HTML leaked PAPERPLANE_SECRET_KEY")
	}

	// 2. ArcOps MT proxied request (X-Tenant-ID present) is blocked from dashboard
	mtReq := httptest.NewRequest(http.MethodGet, "/", nil)
	mtReq.Header.Set("X-Tenant-ID", "team_123")
	mtRR := httptest.NewRecorder()
	r.ServeHTTP(mtRR, mtReq)
	if mtRR.Code != http.StatusNotFound {
		t.Fatalf("MT GET / status = %d, want 404", mtRR.Code)
	}

	// 3. Wrong key rejected
	badLogin := httptest.NewRequest(http.MethodPost, "/auth/session", bytes.NewBufferString(`{"api_key":"wrong"}`))
	badRR := httptest.NewRecorder()
	r.ServeHTTP(badRR, badLogin)
	if badRR.Code != http.StatusUnauthorized {
		t.Fatalf("bad login status = %d, want 401", badRR.Code)
	}

	// 4. Valid key sets HttpOnly cookie and grants /logs access
	goodLogin := httptest.NewRequest(http.MethodPost, "/auth/session", bytes.NewBufferString(`{"api_key":"pp_secret_test_123"}`))
	goodRR := httptest.NewRecorder()
	r.ServeHTTP(goodRR, goodLogin)
	if goodRR.Code != http.StatusOK {
		t.Fatalf("good login status = %d, want 200", goodRR.Code)
	}
	cookies := goodRR.Result().Cookies()
	if len(cookies) == 0 || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}

	logsReq := httptest.NewRequest(http.MethodGet, "/logs", nil)
	logsReq.AddCookie(cookies[0])
	logsRR := httptest.NewRecorder()
	r.ServeHTTP(logsRR, logsReq)
	if logsRR.Code != http.StatusOK {
		t.Fatalf("GET /logs with cookie status = %d, want 200", logsRR.Code)
	}

	// 5. Rotating PAPERPLANE_SECRET_KEY immediately invalidates existing cookie
	t.Setenv("PAPERPLANE_SECRET_KEY", "pp_secret_rotated_456")
	rotReq := httptest.NewRequest(http.MethodGet, "/logs", nil)
	rotReq.AddCookie(cookies[0])
	rotRR := httptest.NewRecorder()
	r.ServeHTTP(rotRR, rotReq)
	if rotRR.Code != http.StatusUnauthorized {
		t.Fatalf("GET /logs after secret rotation = %d, want 401", rotRR.Code)
	}
}

func TestEmptySecretFailsClosed(t *testing.T) {
	t.Setenv("PAPERPLANE_SECRET_KEY", "")
	r := SetupRouter()

	logsReq := httptest.NewRequest(http.MethodGet, "/logs", nil)
	logsRR := httptest.NewRecorder()
	r.ServeHTTP(logsRR, logsReq)
	if logsRR.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /logs with empty secret = %d, want 503", logsRR.Code)
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/auth/session", strings.NewReader(`{"api_key":"anything"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginRR := httptest.NewRecorder()
	r.ServeHTTP(loginRR, loginReq)
	if loginRR.Code != http.StatusServiceUnavailable {
		t.Fatalf("POST /auth/session with empty secret = %d, want 503", loginRR.Code)
	}
}
