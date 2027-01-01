package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/akrylysov/algnhsa"
	"paperplane/pkg/license"
	"paperplane/pkg/logger"
	"paperplane/pkg/otp"
	"paperplane/pkg/provider"
	"paperplane/pkg/types"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/go-chi/chi/v5"
)

var (
	sqsClient     *sqs.Client
	queueURL      string
	secretKey     string
	defaultSender string
	otpStore      *otp.MemoryOTPStore
	logStore      *logger.LogStore
	sesProv       *provider.SESProvider
	waProv        *provider.WhatsAppProvider
)

func init() {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t.MaxIdleConns = 2000
		t.MaxIdleConnsPerHost = 2000
		t.IdleConnTimeout = 90 * time.Second
	}

	queueURL = os.Getenv("SQS_QUEUE_URL")
	secretKey = os.Getenv("HMAC_SECRET_KEY")
	if secretKey == "" {
		secretKey = "arcops-default-otp-secret-key-change-in-prod"
	}

	defaultSender = strings.TrimSpace(os.Getenv("DEFAULT_SENDER_EMAIL"))

	// High-throughput connection pooling to eliminate ephemeral port exhaustion at 1200+ req/s
	httpClient := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        2000,
			MaxIdleConnsPerHost: 2000,
			IdleConnTimeout:     90 * time.Second,
		},
		Timeout: 30 * time.Second,
	}

	cfg, err := config.LoadDefaultConfig(context.Background(),
		config.WithHTTPClient(httpClient),
	)
	if err == nil {
		sqsClient = sqs.NewFromConfig(cfg)
		dynamoClient := dynamodb.NewFromConfig(cfg)
		logStore = logger.NewLogStoreWithClient(dynamoClient, "")
		otpStore = otp.NewStoreWithClient(dynamoClient, "")
	} else {
		logStore = logger.InitLogStore(context.Background())
		otpStore = otp.InitOTPStore(context.Background())
	}
	sesProv, _ = provider.NewSESProvider(context.Background())
	waProv = provider.NewWhatsAppProvider()
}

// SetupRouter configures and returns the HTTP chi router
func SetupRouter() *chi.Mux {
	r := chi.NewRouter()

	// 1. Master Secret Authentication Middleware (Protects all endpoints except public dashboard shell & /health)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" || r.URL.Path == "/" || r.URL.Path == "/paperplane.png" || strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/webhooks/") {
				next.ServeHTTP(w, r)
				return
			}

			expectedSecret := strings.TrimSpace(os.Getenv("PAPERPLANE_SECRET_KEY"))
			if expectedSecret == "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte(`{"error":"PAPERPLANE_SECRET_KEY not configured"}`))
				return
			}
			{
				authHeader := r.Header.Get("Authorization")
				secretHeader := r.Header.Get("X-Paperplane-Secret")
				apiKeyHeader := r.Header.Get("X-API-Key")

				providedSecret := ""
				if strings.HasPrefix(authHeader, "Bearer ") {
					providedSecret = strings.TrimPrefix(authHeader, "Bearer ")
				} else if authHeader != "" {
					providedSecret = authHeader
				} else if secretHeader != "" {
					providedSecret = secretHeader
				} else if apiKeyHeader != "" {
					providedSecret = apiKeyHeader
				}

				if subtle.ConstantTimeCompare([]byte(providedSecret), []byte(expectedSecret)) != 1 &&
					!validateDashboardCookie(r, expectedSecret) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusUnauthorized)
					w.Write([]byte(`{"error":"unauthorized: invalid or missing paperplane secret"}`))
					return
				}
			}

			next.ServeHTTP(w, r)
		})
	})

	// 2. Commercial AWS Marketplace License enforcement middleware (No-op in Open Source build)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" || r.URL.Path == "/" || r.URL.Path == "/paperplane.png" || strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/webhooks/") {
				next.ServeHTTP(w, r)
				return
			}
			ok, errMsg := license.CheckLicense(r.Context())
			if !ok {
				http.Error(w, fmt.Sprintf(`{"error":"%s"}`, errMsg), http.StatusPaymentRequired)
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	// Standalone AWS VPC Dashboard & Session Endpoints (Blocked on ArcOps MT requests)
	r.Get("/", handleDashboardPage)
	r.Get("/paperplane.png", handleDashboardIcon)
	r.Get("/auth/session", handleDashboardSessionCheck)
	r.Post("/auth/session", handleDashboardSessionLogin)
	r.Post("/auth/logout", handleDashboardLogout)

	// Pure OTP Endpoints (Email, SMS, WhatsApp)
	r.Post("/send", handleOTPSend)
	r.Post("/verify", handleOTPVerify)

	// Auth Provider Webhook Adapters (Supabase & Clerk)
	r.Post("/webhooks/supabase", handleSupabaseWebhook)
	r.Post("/webhooks/clerk", handleClerkWebhook)

	// Delivery Logs Endpoint for Dashboard & Status tracking
	r.Get("/logs", handleGetLogs)

	// Custom Domain & DKIM DNS Configuration Endpoints
	r.Post("/domain/verify", handleDomainVerify)
	r.Get("/domain/status", handleDomainStatus)

	// Health check
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok", "service":"paperlane-otp-ingest"}`))
	})

	return r
}

func main() {
	r := SetupRouter()

	port := os.Getenv("PORT")
	if port != "" || os.Getenv("AWS_LAMBDA_FUNCTION_NAME") == "" {
		if port == "" {
			port = "8080"
		}
		fmt.Printf("Paperplane Ingest listening on HTTP port :%s\n", port)
		if err := http.ListenAndServe(":"+port, r); err != nil {
			panic(err)
		}
		return
	}

	// Adapt Chi HTTP router to AWS Lambda API Gateway event format
	algnhsa.ListenAndServe(r, &algnhsa.Options{
		BinaryContentTypes: []string{"image/png"},
	})
}

func pushToSQS(ctx context.Context, payload types.MessagePayload) error {
	if sqsClient == nil || queueURL == "" {
		// Fallback: Direct delivery when running standalone or local without SQS queue
		if waProv != nil && (payload.Mode == types.ModeWhatsApp || payload.Mode == types.ModeSMS) {
			return waProv.SendWhatsApp(ctx, payload)
		}
		if sesProv != nil && payload.Mode == types.ModeEmail {
			return sesProv.SendEmail(ctx, payload)
		}
		return fmt.Errorf("SQS client not initialized or SQS_QUEUE_URL missing")
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	_, err = sqsClient.SendMessage(ctx, &sqs.SendMessageInput{
		QueueUrl:    aws.String(queueURL),
		MessageBody: aws.String(string(bodyBytes)),
	})
	return err
}

func extractTenantID(r *http.Request, explicitTenantID string) string {
	if explicitTenantID != "" {
		return explicitTenantID
	}
	if tid := r.Header.Get("X-Tenant-ID"); tid != "" {
		return tid
	}
	if tid := r.URL.Query().Get("tenant_id"); tid != "" {
		return tid
	}
	return ""
}

func handleOTPSend(w http.ResponseWriter, r *http.Request) {
	var req types.OTPSendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if req.To == "" {
		if req.MobileNumber != "" {
			req.To = req.MobileNumber
		} else if req.Phone != "" {
			req.To = req.Phone
		} else if req.Email != "" {
			req.To = req.Email
		}
	}
	if req.To == "" {
		http.Error(w, `{"error":"missing 'to' or 'mobile_number' field"}`, http.StatusBadRequest)
		return
	}

	tenantID := extractTenantID(r, req.TenantID)

	// Per-tenant, per-recipient OTP resend cooldown (skipped when unset/0 or TEST_MODE=true)
	if !strings.EqualFold(os.Getenv("TEST_MODE"), "true") {
		if raw := strings.TrimSpace(os.Getenv("OTP_COOLDOWN_SECONDS")); raw != "" {
			if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
				allowed, retryAfter, _ := otpStore.CheckAndSetCooldown(r.Context(), req.To, tenantID, time.Duration(secs)*time.Second)
				if !allowed {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
					w.WriteHeader(http.StatusTooManyRequests)
					json.NewEncoder(w).Encode(map[string]interface{}{
						"error":       "Please wait before requesting another OTP",
						"retry_after": retryAfter,
					})
					return
				}
			}
		}
	}

	var code string
	if req.Code != "" {
		code = strings.TrimSpace(req.Code)
	} else if req.OTP != "" {
		code = strings.TrimSpace(req.OTP)
	}
	if code != "" {
		if !isNumericOTP(code) {
			http.Error(w, `{"error":"custom otp must be 4-8 numeric digits"}`, http.StatusBadRequest)
			return
		}
	} else {
		var err error
		code, err = otp.GenerateNumericOTP(6)
		if err != nil {
			http.Error(w, `{"error":"failed to generate OTP"}`, http.StatusInternalServerError)
			return
		}
	}

	expirySecs := req.ExpirySeconds
	if expirySecs <= 0 {
		expirySecs = 300
	} else if expirySecs < 60 {
		expirySecs = 60
	} else if expirySecs > 3600 {
		expirySecs = 3600
	}
	expiry := time.Duration(expirySecs) * time.Second

	token, err := otp.SignToken(secretKey, req.To, code, expiry)
	if err != nil {
		http.Error(w, `{"error":"failed to sign OTP token"}`, http.StatusInternalServerError)
		return
	}

	// Auto-detect channel if omitted by caller, with SMS_DISABLED redirection
	smsDisabled := strings.EqualFold(os.Getenv("SMS_DISABLED"), "true") || os.Getenv("SMS_DISABLED") == "1"

	channel := req.Channel
	if channel == "" {
		if strings.Contains(req.To, "@") {
			channel = types.ModeEmail
		} else {
			defaultPhoneChannel := os.Getenv("DEFAULT_PHONE_CHANNEL")
			if !smsDisabled && strings.EqualFold(defaultPhoneChannel, "sms") {
				channel = types.ModeSMS
			} else {
				channel = types.ModeWhatsApp // Default for phone numbers is WhatsApp
			}
		}
	} else if smsDisabled && channel == types.ModeSMS {
		// When SMS is disabled, redirect all explicit SMS requests to WhatsApp
		channel = types.ModeWhatsApp
	}

	// Store token in multi-token cache (preserves both WhatsApp and SMS tokens so verifying either succeeds)
	// Passes optional tenantID for Multi-Tenant isolation
	otpStore.SaveWithChannel(r.Context(), req.To, token, string(channel), expiry, tenantID)

	fromAddr := strings.TrimSpace(req.From)
	if fromAddr == "" {
		fromAddr = defaultSender
	}

	msgID := fmt.Sprintf("msg_otp_%d", time.Now().UnixNano())
	appName := strings.TrimSpace(req.AppName)
	if appName == "" && req.From != "" {
		appName = req.From
	}

	templateName := req.TemplateName
	if templateName == "" {
		templateName = os.Getenv("WHATSAPP_TEMPLATE_NAME")
	}
	if templateName == "" {
		templateName = "self"
	}

	emailSubject := req.Subject
	if emailSubject == "" {
		if appName != "" {
			emailSubject = fmt.Sprintf("%s : OTP for %s", code, appName)
		} else {
			emailSubject = fmt.Sprintf("%s : Your OTP", code)
		}
	}

	expiryMins := int(expiry.Minutes())
	if expiryMins < 1 {
		expiryMins = 1
	}
	emailBody := fmt.Sprintf("Your verification code is %s. Valid for %d minutes.", code, expiryMins)
	if appName != "" {
		emailBody = fmt.Sprintf("Your verification code for %s is %s. Valid for %d minutes.", appName, code, expiryMins)
	}

	if err := enqueueDelivery(r.Context(), msgID, tenantID, channel, fromAddr, req.To, emailSubject, emailBody, code, appName, templateName); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to enqueue message: %v"}`, err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	respData := map[string]interface{}{
		"id":         msgID,
		"status":     "queued",
		"to":         req.To,
		"channel":    channel,
		"expires_in": int(expiry.Seconds()),
	}
	if tenantID != "" {
		respData["tenant_id"] = tenantID
	}
	if os.Getenv("TEST_MODE") == "true" {
		respData["debug_code"] = code
	}
	json.NewEncoder(w).Encode(respData)
}

func handleOTPVerify(w http.ResponseWriter, r *http.Request) {
	var req types.OTPVerifyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
		return
	}
	if req.To == "" && req.Token == "" {
		http.Error(w, `{"error":"missing 'to' recipient field"}`, http.StatusBadRequest)
		return
	}
	if req.OTP == "" {
		http.Error(w, `{"error":"missing 'otp' field"}`, http.StatusBadRequest)
		return
	}

	tenantID := extractTenantID(r, req.TenantID)
	verified := false
	var verifiedRecipient string
	var lastErr error

	// 1. If recipient 'to' is provided, check against all active tokens (WhatsApp, SMS, Email)
	if req.To != "" {
		tokens := otpStore.GetTokens(r.Context(), req.To, tenantID)
		for _, tok := range tokens {
			recip, err := otp.VerifyToken(secretKey, tok, req.OTP)
			if err == nil {
				verified = true
				verifiedRecipient = recip
				break
			}
			lastErr = err
		}
	}

	// 2. If not verified yet and a direct signed token was passed in the request
	if !verified && req.Token != "" {
		recip, err := otp.VerifyToken(secretKey, req.Token, req.OTP)
		if err == nil {
			verified = true
			verifiedRecipient = recip
		} else {
			lastErr = err
		}
	}

	if !verified {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		errMsg := "invalid code or token expired"
		if lastErr != nil {
			errMsg = lastErr.Error()
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"verified": false,
			"error":    errMsg,
		})
		return
	}

	// 3. Delete all active tokens for this recipient once verified so codes cannot be re-used
	if req.To != "" {
		otpStore.Delete(r.Context(), req.To, tenantID)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]interface{}{
		"verified":  true,
		"recipient": verifiedRecipient,
	})
}

func handleGetLogs(w http.ResponseWriter, r *http.Request) {
	dateStr := strings.TrimSpace(r.URL.Query().Get("date"))
	limitStr := r.URL.Query().Get("limit")
	offsetStr := r.URL.Query().Get("offset")

	limit := 50
	if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 100 {
		limit = l
	}
	offset := 0
	if o, err := strconv.Atoi(offsetStr); err == nil && o > 0 {
		offset = o
	}

	if logStore == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"logs":[],"has_more":false}`))
		return
	}

	tenantID := extractTenantID(r, "")
	logs, hasMore, err := logStore.QueryLogsWindow(r.Context(), dateStr, limit, offset, tenantID)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to query logs: %v"}`, err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	resp := map[string]interface{}{
		"date":     dateStr,
		"count":    len(logs),
		"offset":   offset,
		"has_more": hasMore,
		"logs":     logs,
	}
	if tenantID != "" {
		resp["tenant_id"] = tenantID
	}
	json.NewEncoder(w).Encode(resp)
}

type DomainVerifyRequest struct {
	Domain string `json:"domain"`
}

func handleDomainVerify(w http.ResponseWriter, r *http.Request) {
	if sesProv == nil {
		var err error
		sesProv, err = provider.NewSESProvider(r.Context())
		if err != nil {
			http.Error(w, `{"error":"SES provider unavailable"}`, http.StatusInternalServerError)
			return
		}
	}

	var req DomainVerifyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Domain) == "" {
		http.Error(w, `{"error":"missing or invalid 'domain' in request body"}`, http.StatusBadRequest)
		return
	}

	resp, err := sesProv.CreateDomainIdentity(r.Context(), strings.TrimSpace(req.Domain))
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to create domain identity: %v"}`, err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

func handleDomainStatus(w http.ResponseWriter, r *http.Request) {
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	if domain == "" {
		http.Error(w, `{"error":"missing 'domain' query parameter"}`, http.StatusBadRequest)
		return
	}

	if sesProv == nil {
		var err error
		sesProv, err = provider.NewSESProvider(r.Context())
		if err != nil {
			http.Error(w, `{"error":"SES provider unavailable"}`, http.StatusInternalServerError)
			return
		}
	}

	resp, err := sesProv.GetDomainIdentity(r.Context(), domain)
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to get domain status: %v"}`, err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(resp)
}

func isNumericOTP(s string) bool {
	if len(s) < 4 || len(s) > 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func enqueueDelivery(ctx context.Context, msgID, tenantID string, mode types.DeliveryMode, fromAddr, to, subject, body, code, appName, templateName string) error {
	var logDate, logSK string
	if logStore != nil {
		logDate, logSK, _ = logStore.LogQueued(ctx, msgID, to, string(mode), tenantID)
	}
	payload := types.MessagePayload{
		ID:           msgID,
		TenantID:     tenantID,
		Mode:         mode,
		From:         fromAddr,
		To:           to,
		Subject:      subject,
		Body:         body,
		Parameters:   []string{code, appName},
		TemplateName: templateName,
		LogDate:      logDate,
		LogSK:        logSK,
		CreatedAt:    time.Now(),
	}
	return pushToSQS(ctx, payload)
}

func verifyStandardWebhook(msgID, ts, sigHeader string, body []byte, secret string) bool {
	if msgID == "" || ts == "" || sigHeader == "" || secret == "" {
		return false
	}
	tsInt, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || math.Abs(float64(time.Now().Unix()-tsInt)) > 300 {
		return false
	}
	rawSecret := strings.TrimPrefix(strings.TrimSpace(secret), "v1,")
	rawSecret = strings.TrimPrefix(rawSecret, "whsec_")
	key, err := base64.StdEncoding.DecodeString(rawSecret)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(msgID + "." + ts + "." + string(body)))
	expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	for _, part := range strings.Fields(sigHeader) {
		if strings.HasPrefix(part, "v1,") {
			sig := strings.TrimPrefix(part, "v1,")
			if hmac.Equal([]byte(sig), []byte(expected)) {
				return true
			}
		}
	}
	return false
}

func phoneDeliveryMode() types.DeliveryMode {
	smsDisabled := strings.EqualFold(os.Getenv("SMS_DISABLED"), "true") || os.Getenv("SMS_DISABLED") == "1"
	if !smsDisabled && strings.EqualFold(os.Getenv("DEFAULT_PHONE_CHANNEL"), "sms") {
		return types.ModeSMS
	}
	return types.ModeWhatsApp
}

type supabaseHookPayload struct {
	User struct {
		Email string `json:"email"`
		Phone string `json:"phone"`
	} `json:"user"`
	EmailData *struct {
		Token string `json:"token"`
	} `json:"email_data"`
	SMS *struct {
		OTP string `json:"otp"`
	} `json:"sms"`
}

func handleSupabaseWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	hookSecret := strings.TrimSpace(os.Getenv("SUPABASE_WEBHOOK_SECRET"))
	if !verifyStandardWebhook(r.Header.Get("webhook-id"), r.Header.Get("webhook-timestamp"), r.Header.Get("webhook-signature"), body, hookSecret) {
		http.Error(w, `{"error":"unauthorized: invalid webhook signature"}`, http.StatusUnauthorized)
		return
	}

	var hook supabaseHookPayload
	if err := json.Unmarshal(body, &hook); err != nil {
		http.Error(w, `{"error":"invalid JSON payload"}`, http.StatusBadRequest)
		return
	}

	var to, code string
	var mode types.DeliveryMode
	if hook.EmailData != nil && strings.TrimSpace(hook.User.Email) != "" {
		to = strings.TrimSpace(hook.User.Email)
		code = strings.TrimSpace(hook.EmailData.Token)
		mode = types.ModeEmail
	} else if hook.SMS != nil && strings.TrimSpace(hook.User.Phone) != "" {
		to = strings.TrimSpace(hook.User.Phone)
		code = strings.TrimSpace(hook.SMS.OTP)
		mode = phoneDeliveryMode()
	} else {
		http.Error(w, `{"error":"missing email or phone payload"}`, http.StatusBadRequest)
		return
	}

	if !isNumericOTP(code) {
		http.Error(w, `{"error":"otp must be 4-8 numeric digits"}`, http.StatusBadRequest)
		return
	}

	msgID := fmt.Sprintf("msg_sb_%d", time.Now().UnixNano())
	tenantID := extractTenantID(r, "")
	if err := enqueueDelivery(r.Context(), msgID, tenantID, mode, defaultSender, to, fmt.Sprintf("%s : Your OTP", code), fmt.Sprintf("Your verification code is %s.", code), code, "", "self"); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to enqueue message: %v"}`, err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{}`))
}

type clerkHookPayload struct {
	Type string `json:"type"`
	Data struct {
		ToEmailAddress string `json:"to_email_address"`
		Recipient      string `json:"recipient"`
		ToPhoneNumber  string `json:"to_phone_number"`
		PhoneNumber    string `json:"phone_number"`
		Data           struct {
			OTPCode string `json:"otp_code"`
		} `json:"data"`
	} `json:"data"`
}

func handleClerkWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
		return
	}
	hookSecret := strings.TrimSpace(os.Getenv("CLERK_WEBHOOK_SECRET"))
	if !verifyStandardWebhook(r.Header.Get("svix-id"), r.Header.Get("svix-timestamp"), r.Header.Get("svix-signature"), body, hookSecret) {
		http.Error(w, `{"error":"unauthorized: invalid webhook signature"}`, http.StatusUnauthorized)
		return
	}

	var hook clerkHookPayload
	if err := json.Unmarshal(body, &hook); err != nil {
		http.Error(w, `{"error":"invalid JSON payload"}`, http.StatusBadRequest)
		return
	}

	code := strings.TrimSpace(hook.Data.Data.OTPCode)
	var to string
	var mode types.DeliveryMode

	switch hook.Type {
	case "email.created":
		to = strings.TrimSpace(hook.Data.ToEmailAddress)
		if to == "" {
			to = strings.TrimSpace(hook.Data.Recipient)
		}
		mode = types.ModeEmail
	case "sms.created":
		to = strings.TrimSpace(hook.Data.ToPhoneNumber)
		if to == "" {
			to = strings.TrimSpace(hook.Data.PhoneNumber)
		}
		mode = phoneDeliveryMode()
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ignored":true}`))
		return
	}

	if to == "" || !isNumericOTP(code) {
		http.Error(w, `{"error":"missing recipient or non-numeric otp (4-8 digits required)"}`, http.StatusBadRequest)
		return
	}

	msgID := fmt.Sprintf("msg_ck_%d", time.Now().UnixNano())
	tenantID := extractTenantID(r, "")
	if err := enqueueDelivery(r.Context(), msgID, tenantID, mode, defaultSender, to, fmt.Sprintf("%s : Your OTP", code), fmt.Sprintf("Your verification code is %s.", code), code, "", "self"); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":"failed to enqueue message: %v"}`, err), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{}`))
}


