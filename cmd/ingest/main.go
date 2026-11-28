package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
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

	defaultSender = os.Getenv("DEFAULT_SENDER_EMAIL")
	if defaultSender == "" {
		defaultSender = "noreply@arcopscloud.in"
	}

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
			if r.URL.Path == "/health" || r.URL.Path == "/" || r.URL.Path == "/paperplane.png" || strings.HasPrefix(r.URL.Path, "/auth/") {
				next.ServeHTTP(w, r)
				return
			}

			expectedSecret := os.Getenv("PAPERPLANE_SECRET_KEY")
			if expectedSecret != "" {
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
			if r.URL.Path == "/health" || r.URL.Path == "/" || r.URL.Path == "/paperplane.png" || strings.HasPrefix(r.URL.Path, "/auth/") {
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

	var code string
	if req.Code != "" {
		code = req.Code
	} else if req.OTP != "" {
		code = req.OTP
	} else {
		var err error
		code, err = otp.GenerateNumericOTP(6)
		if err != nil {
			http.Error(w, `{"error":"failed to generate OTP"}`, http.StatusInternalServerError)
			return
		}
	}

	expiry := time.Duration(req.ExpirySeconds) * time.Second
	if req.ExpirySeconds <= 0 {
		expiry = 5 * time.Minute
	}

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

	fromAddr := req.From
	if fromAddr == "" {
		fromAddr = defaultSender
	}

	msgID := fmt.Sprintf("msg_otp_%d", time.Now().UnixNano())

	// 1. Write initial status = "QUEUED" to DynamoDB paperplane_logs
	var logDate, logSK string
	if logStore != nil {
		logDate, logSK, _ = logStore.LogQueued(r.Context(), msgID, req.To, string(channel), tenantID)
	}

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

	// Short, notification-friendly Subject: "{{code}} : OTP for {{company}}" OR "{{code}} : Your OTP"
	emailSubject := req.Subject
	if emailSubject == "" {
		if appName != "" {
			emailSubject = fmt.Sprintf("%s : OTP for %s", code, appName)
		} else {
			emailSubject = fmt.Sprintf("%s : Your OTP", code)
		}
	}

	// Dynamic clean body
	emailBody := fmt.Sprintf("Your verification code is %s. Valid for 5 minutes.", code)
	if appName != "" {
		emailBody = fmt.Sprintf("Your verification code for %s is %s. Valid for 5 minutes.", appName, code)
	}

	payload := types.MessagePayload{
		ID:           msgID,
		TenantID:     tenantID,
		Mode:         channel,
		From:         fromAddr,
		To:           req.To,
		Subject:      emailSubject,
		Body:         emailBody,
		Parameters:   []string{code, appName},
		TemplateName: templateName,
		LogDate:      logDate,
		LogSK:        logSK,
		CreatedAt:    time.Now(),
	}

	// 2. Push message to SQS queue for worker dispatch
	if err := pushToSQS(r.Context(), payload); err != nil {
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

