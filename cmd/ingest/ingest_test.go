package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"paperplane/pkg/logger"
	"paperplane/pkg/otp"
	"paperplane/pkg/types"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamoTypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

func setupTestEnvironment(t *testing.T) {
	flociEndpoint := "http://localhost:4566"
	testQ := "paperplane-ingest-test-queue"
	testTable := "paperplane_logs"

	os.Setenv("AWS_REGION", "us-east-1")
	os.Setenv("AWS_ACCESS_KEY_ID", "test")
	os.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	os.Setenv("AWS_ENDPOINT_URL", flociEndpoint)
	os.Setenv("HMAC_SECRET_KEY", "test-secret-key-12345")
	os.Setenv("LOGS_TABLE_NAME", testTable)
	os.Setenv("DEFAULT_SENDER_EMAIL", "noreply@arcopscloud.in")

	ctx := context.Background()
	customResolver := aws.EndpointResolverWithOptionsFunc(func(service, region string, options ...interface{}) (aws.Endpoint, error) {
		return aws.Endpoint{
			PartitionID:       "aws",
			URL:               flociEndpoint,
			SigningRegion:     "us-east-1",
			HostnameImmutable: true,
		}, nil
	})

	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRegion("us-east-1"),
		config.WithEndpointResolverWithOptions(customResolver),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("test", "test", "")),
	)
	if err != nil {
		t.Fatalf("Failed to load AWS config for Floci: %v", err)
	}

	sqsClient = sqs.NewFromConfig(cfg)
	qOut, err := sqsClient.CreateQueue(ctx, &sqs.CreateQueueInput{
		QueueName: aws.String(testQ),
	})
	if err != nil {
		t.Logf("Queue might already exist: %v", err)
	} else {
		queueURL = *qOut.QueueUrl
	}
	os.Setenv("SQS_QUEUE_URL", queueURL)

	// Ensure DynamoDB table exists
	dynamoClient := dynamodb.NewFromConfig(cfg)
	_, _ = dynamoClient.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName: aws.String(testTable),
		KeySchema: []dynamoTypes.KeySchemaElement{
			{AttributeName: aws.String("PK"), KeyType: dynamoTypes.KeyTypeHash},
			{AttributeName: aws.String("SK"), KeyType: dynamoTypes.KeyTypeRange},
		},
		AttributeDefinitions: []dynamoTypes.AttributeDefinition{
			{AttributeName: aws.String("PK"), AttributeType: dynamoTypes.ScalarAttributeTypeS},
			{AttributeName: aws.String("SK"), AttributeType: dynamoTypes.ScalarAttributeTypeS},
		},
		BillingMode: dynamoTypes.BillingModePayPerRequest,
	})

	secretKey = "test-secret-key-12345"
	defaultSender = "noreply@arcopscloud.in"
	otpStore = otp.GetStore()
	logStore = logger.NewLogStoreWithClient(dynamoClient, testTable)
}

func TestIngest_HealthCheck(t *testing.T) {
	setupTestEnvironment(t)
	r := SetupRouter()

	req, _ := http.NewRequest("GET", "/health", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Expected 200 OK, got: %d", w.Code)
	}
}

func TestIngest_OTPSendAndVerify_EndToEnd(t *testing.T) {
	setupTestEnvironment(t)
	r := SetupRouter()

	recipient := "+919876543210"

	// Purge queue before test to ensure clean state
	_, _ = sqsClient.PurgeQueue(context.Background(), &sqs.PurgeQueueInput{
		QueueUrl: aws.String(queueURL),
	})

	// 1. Send OTP
	sendReq := types.OTPSendRequest{
		To:            recipient,
		Channel:       types.ModeSMS,
		ExpirySeconds: 300,
	}
	b, _ := json.Marshal(sendReq)
	req, _ := http.NewRequest("POST", "/send", bytes.NewBuffer(b))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("Expected 202 Accepted, got: %d, body: %s", w.Code, w.Body.String())
	}

	var sendResp map[string]interface{}
	json.Unmarshal(w.Body.Bytes(), &sendResp)

	if sendResp["status"] != "queued" {
		t.Fatalf("Expected status queued, got: %v", sendResp["status"])
	}

	// Read message from SQS to get the OTP code generated for this exact recipient
	var payload types.MessagePayload
	var targetReceiptHandle *string

	for attempt := 0; attempt < 5; attempt++ {
		sqsOut, err := sqsClient.ReceiveMessage(context.Background(), &sqs.ReceiveMessageInput{
			QueueUrl:            aws.String(queueURL),
			MaxNumberOfMessages: 10,
			WaitTimeSeconds:     1,
		})
		if err == nil {
			for _, m := range sqsOut.Messages {
				var p types.MessagePayload
				if json.Unmarshal([]byte(*m.Body), &p) == nil && p.To == recipient {
					payload = p
					targetReceiptHandle = m.ReceiptHandle
					break
				}
			}
		}
		if targetReceiptHandle != nil {
			break
		}
	}

	if targetReceiptHandle == nil {
		t.Fatalf("Failed to find message for recipient %s in Floci SQS", recipient)
	}

	// Clean up message from queue
	_, _ = sqsClient.DeleteMessage(context.Background(), &sqs.DeleteMessageInput{
		QueueUrl:      aws.String(queueURL),
		ReceiptHandle: targetReceiptHandle,
	})

	// Extract 6-digit code from body ("Your verification code is XXXXXX...")
	var code string
	fmt.Sscanf(payload.Body, "Your verification code is %s", &code)
	code = code[:6] // Strip any trailing period

	// 2. Verify OTP with Wrong Code -> Must Fail
	verifyWrong := types.OTPVerifyRequest{
		To:  recipient,
		OTP: "000000",
	}
	bWrong, _ := json.Marshal(verifyWrong)
	reqWrong, _ := http.NewRequest("POST", "/verify", bytes.NewBuffer(bWrong))
	reqWrong.Header.Set("Content-Type", "application/json")
	wWrong := httptest.NewRecorder()
	r.ServeHTTP(wWrong, reqWrong)

	if wWrong.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400 Bad Request on wrong code, got: %d", wWrong.Code)
	}

	// 3. Verify OTP with Correct Code -> Must Succeed (200 OK)
	verifyGood := types.OTPVerifyRequest{
		To:  recipient,
		OTP: code,
	}
	bGood, _ := json.Marshal(verifyGood)
	reqGood, _ := http.NewRequest("POST", "/verify", bytes.NewBuffer(bGood))
	reqGood.Header.Set("Content-Type", "application/json")
	wGood := httptest.NewRecorder()
	r.ServeHTTP(wGood, reqGood)

	if wGood.Code != http.StatusOK {
		t.Fatalf("Expected 200 OK on correct code, got: %d, body: %s", wGood.Code, wGood.Body.String())
	}

	var verifyResp map[string]interface{}
	json.Unmarshal(wGood.Body.Bytes(), &verifyResp)

	if verifyResp["verified"] != true {
		t.Fatalf("Expected verified: true, got: %v", verifyResp)
	}
}

func TestIngest_ConcurrentBlast_RaceDetection(t *testing.T) {
	setupTestEnvironment(t)
	r := SetupRouter()

	concurrency := 50
	var wg sync.WaitGroup
	errCh := make(chan error, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			body := types.OTPSendRequest{
				To:            fmt.Sprintf("+91911111%04d", idx),
				Channel:       types.ModeSMS,
				ExpirySeconds: 60,
			}
			b, _ := json.Marshal(body)
			req, _ := http.NewRequest("POST", "/send", bytes.NewBuffer(b))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusAccepted {
				errCh <- fmt.Errorf("concurrent request %d failed with code %d", idx, w.Code)
			}
		}(i)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
}

func TestIngest_PaperplaneSecretKey_Auth(t *testing.T) {
	setupTestEnvironment(t)
	const testSecret = "pp_sec_test_secret_998877"
	os.Setenv("PAPERPLANE_SECRET_KEY", testSecret)
	defer os.Unsetenv("PAPERPLANE_SECRET_KEY")

	r := SetupRouter()

	// 1. Health endpoint should always remain publicly accessible without secret
	reqHealth, _ := http.NewRequest("GET", "/health", nil)
	wHealth := httptest.NewRecorder()
	r.ServeHTTP(wHealth, reqHealth)
	if wHealth.Code != http.StatusOK {
		t.Fatalf("Expected 200 for /health, got: %d", wHealth.Code)
	}

	// 2. Request without secret should be rejected with 401 Unauthorized
	reqNoAuth, _ := http.NewRequest("POST", "/send", bytes.NewBufferString(`{"to":"+919876543210","channel":"sms"}`))
	reqNoAuth.Header.Set("Content-Type", "application/json")
	wNoAuth := httptest.NewRecorder()
	r.ServeHTTP(wNoAuth, reqNoAuth)
	if wNoAuth.Code != http.StatusUnauthorized {
		t.Fatalf("Expected 401 Unauthorized without secret, got: %d", wNoAuth.Code)
	}

	// 3. Request with wrong secret should be rejected with 401 Unauthorized
	reqWrongAuth, _ := http.NewRequest("POST", "/send", bytes.NewBufferString(`{"to":"+919876543210","channel":"sms"}`))
	reqWrongAuth.Header.Set("Content-Type", "application/json")
	reqWrongAuth.Header.Set("Authorization", "Bearer wrong_secret")
	wWrongAuth := httptest.NewRecorder()
	r.ServeHTTP(wWrongAuth, reqWrongAuth)
	if wWrongAuth.Code != http.StatusUnauthorized {
		t.Fatalf("Expected 401 Unauthorized with wrong secret, got: %d", wWrongAuth.Code)
	}

	// 4. Request with correct Authorization Bearer secret should be accepted (202)
	reqBearer, _ := http.NewRequest("POST", "/send", bytes.NewBufferString(`{"to":"+919876543210","channel":"sms"}`))
	reqBearer.Header.Set("Content-Type", "application/json")
	reqBearer.Header.Set("Authorization", "Bearer "+testSecret)
	wBearer := httptest.NewRecorder()
	r.ServeHTTP(wBearer, reqBearer)
	if wBearer.Code != http.StatusAccepted {
		t.Fatalf("Expected 202 Accepted with Bearer secret, got: %d, body: %s", wBearer.Code, wBearer.Body.String())
	}

	// 5. Request with X-Paperplane-Secret header should also be accepted (202)
	reqHeader, _ := http.NewRequest("POST", "/send", bytes.NewBufferString(`{"to":"+919876543210","channel":"sms"}`))
	reqHeader.Header.Set("Content-Type", "application/json")
	reqHeader.Header.Set("X-Paperplane-Secret", testSecret)
	wHeader := httptest.NewRecorder()
	r.ServeHTTP(wHeader, reqHeader)
	if wHeader.Code != http.StatusAccepted {
		t.Fatalf("Expected 202 Accepted with X-Paperplane-Secret, got: %d", wHeader.Code)
	}
}

func TestIngest_DomainVerification_Validation(t *testing.T) {
	setupTestEnvironment(t)
	r := SetupRouter()

	// 1. Missing domain in POST /domain/verify should return 400 Bad Request
	reqEmpty, _ := http.NewRequest("POST", "/domain/verify", bytes.NewBufferString(`{"domain":""}`))
	reqEmpty.Header.Set("Content-Type", "application/json")
	wEmpty := httptest.NewRecorder()
	r.ServeHTTP(wEmpty, reqEmpty)
	if wEmpty.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400 Bad Request for empty domain, got: %d", wEmpty.Code)
	}

	// 2. Missing domain in GET /domain/status query should return 400 Bad Request
	reqGetEmpty, _ := http.NewRequest("GET", "/domain/status", nil)
	wGetEmpty := httptest.NewRecorder()
	r.ServeHTTP(wGetEmpty, reqGetEmpty)
	if wGetEmpty.Code != http.StatusBadRequest {
		t.Fatalf("Expected 400 Bad Request for missing query param, got: %d", wGetEmpty.Code)
	}
}

func TestUnit_IsNumericOTP(t *testing.T) {
	valid := []string{"1234", "482910", "12345678"}
	for _, v := range valid {
		if !isNumericOTP(v) {
			t.Fatalf("expected %q to be valid 4-8 digit OTP", v)
		}
	}
	invalid := []string{"", "123", "123456789", "12a4", "https://evil.com", "12 34"}
	for _, v := range invalid {
		if isNumericOTP(v) {
			t.Fatalf("expected %q to be rejected", v)
		}
	}
}

func signTestWebhook(msgID, ts string, body []byte, rawKey []byte) string {
	mac := hmac.New(sha256.New, rawKey)
	mac.Write([]byte(msgID + "." + ts + "." + string(body)))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func TestUnit_CustomOTPValidationAndWebhooks(t *testing.T) {
	os.Setenv("PAPERPLANE_SECRET_KEY", "pp_test_secret")
	rawKey := []byte("0123456789abcdef0123456789abcdef")
	whsec := "v1,whsec_" + base64.StdEncoding.EncodeToString(rawKey)
	os.Setenv("SUPABASE_WEBHOOK_SECRET", whsec)
	os.Setenv("CLERK_WEBHOOK_SECRET", "whsec_"+base64.StdEncoding.EncodeToString(rawKey))
	defer func() {
		os.Unsetenv("PAPERPLANE_SECRET_KEY")
		os.Unsetenv("SUPABASE_WEBHOOK_SECRET")
		os.Unsetenv("CLERK_WEBHOOK_SECRET")
	}()

	r := SetupRouter()

	// 1. /send rejects non-numeric custom OTP
	reqBadOTP, _ := http.NewRequest("POST", "/send", bytes.NewBufferString(`{"to":"user@example.com","otp":"https://phish.test"}`))
	reqBadOTP.Header.Set("Content-Type", "application/json")
	reqBadOTP.Header.Set("Authorization", "Bearer pp_test_secret")
	wBadOTP := httptest.NewRecorder()
	r.ServeHTTP(wBadOTP, reqBadOTP)
	if wBadOTP.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-numeric OTP, got %d", wBadOTP.Code)
	}

	// 2. /webhooks/supabase rejects invalid signature
	reqSbBadSig, _ := http.NewRequest("POST", "/webhooks/supabase", bytes.NewBufferString(`{"user":{"email":"a@b.com"},"email_data":{"token":"123456"}}`))
	reqSbBadSig.Header.Set("webhook-id", "msg_1")
	reqSbBadSig.Header.Set("webhook-timestamp", strconv.FormatInt(time.Now().Unix(), 10))
	reqSbBadSig.Header.Set("webhook-signature", "v1,invalidsig")
	wSbBadSig := httptest.NewRecorder()
	r.ServeHTTP(wSbBadSig, reqSbBadSig)
	if wSbBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad supabase signature, got %d", wSbBadSig.Code)
	}

	// 3. /webhooks/supabase with valid signature rejects non-numeric token
	sbBody := []byte(`{"user":{"email":"a@b.com"},"email_data":{"token":"phish"}}`)
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	reqSbBadToken, _ := http.NewRequest("POST", "/webhooks/supabase", bytes.NewReader(sbBody))
	reqSbBadToken.Header.Set("webhook-id", "msg_2")
	reqSbBadToken.Header.Set("webhook-timestamp", ts)
	reqSbBadToken.Header.Set("webhook-signature", signTestWebhook("msg_2", ts, sbBody, rawKey))
	wSbBadToken := httptest.NewRecorder()
	r.ServeHTTP(wSbBadToken, reqSbBadToken)
	if wSbBadToken.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-numeric supabase token, got %d", wSbBadToken.Code)
	}

	// 4. /webhooks/clerk rejects invalid signature
	reqCkBadSig, _ := http.NewRequest("POST", "/webhooks/clerk", bytes.NewBufferString(`{"type":"email.created","data":{"to_email_address":"a@b.com","data":{"otp_code":"123456"}}}`))
	reqCkBadSig.Header.Set("svix-id", "msg_3")
	reqCkBadSig.Header.Set("svix-timestamp", ts)
	reqCkBadSig.Header.Set("svix-signature", "v1,bad")
	wCkBadSig := httptest.NewRecorder()
	r.ServeHTTP(wCkBadSig, reqCkBadSig)
	if wCkBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad clerk signature, got %d", wCkBadSig.Code)
	}

	// 5. /webhooks/clerk ignores unrelated event types cleanly when signed
	ckOther := []byte(`{"type":"user.created","data":{}}`)
	reqCkOther, _ := http.NewRequest("POST", "/webhooks/clerk", bytes.NewReader(ckOther))
	reqCkOther.Header.Set("svix-id", "msg_4")
	reqCkOther.Header.Set("svix-timestamp", ts)
	reqCkOther.Header.Set("svix-signature", signTestWebhook("msg_4", ts, ckOther, rawKey))
	wCkOther := httptest.NewRecorder()
	r.ServeHTTP(wCkOther, reqCkOther)
	if wCkOther.Code != http.StatusOK {
		t.Fatalf("expected 200 for ignored clerk event, got %d", wCkOther.Code)
	}
}


