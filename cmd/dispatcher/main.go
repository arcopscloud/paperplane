package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"paperplane/pkg/logger"
	"paperplane/pkg/provider"
	"paperplane/pkg/types"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

var (
	sesProv  *provider.SESProvider
	snsProv  *provider.SNSProvider
	waProv   *provider.WhatsAppProvider
	logStore *logger.LogStore
)

func init() {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t.MaxIdleConns = 2000
		t.MaxIdleConnsPerHost = 2000
		t.IdleConnTimeout = 90 * time.Second
	}

	ctx := context.Background()
	var err error

	sesProv, err = provider.NewSESProvider(ctx)
	if err != nil {
		log.Printf("Warning: SES provider init error: %v", err)
	}

	snsProv, err = provider.NewSNSProvider(ctx)
	if err != nil {
		log.Printf("Warning: SNS provider init error: %v", err)
	}

	waProv = provider.NewWhatsAppProvider()
	logStore = logger.InitLogStore(ctx)
}

func SQSHandler(ctx context.Context, sqsEvent events.SQSEvent) (events.SQSEventResponse, error) {
	limiter := provider.GetLimiter()
	var batchFailures []events.SQSBatchItemFailure

	for _, record := range sqsEvent.Records {
		var msg types.MessagePayload
		if err := json.Unmarshal([]byte(record.Body), &msg); err != nil {
			log.Printf("Failed to unmarshal SQS message body (ID %s): %v", record.MessageId, err)
			continue
		}

		log.Printf("[paperlane-dispatcher] Processing message ID: %s, mode: %s, to: %s", msg.ID, msg.Mode, msg.To)

		// 1. If this specific provider is currently paused in this warm container, wait out the 1s pause window
		if limiter.IsPaused(msg.Mode) {
			log.Printf("[paperlane-dispatcher] Provider '%s' is in pause window, waiting before processing ID %s...", msg.Mode, msg.ID)
			limiter.WaitIfPaused(ctx, msg.Mode)
		}

		var dispatchErr error
		switch msg.Mode {
		case types.ModeEmail:
			if sesProv != nil {
				dispatchErr = sesProv.SendEmail(ctx, msg)
			} else {
				dispatchErr = fmt.Errorf("SES provider not initialized")
			}
		case types.ModeSMS:
			smsDisabled := strings.EqualFold(os.Getenv("SMS_DISABLED"), "true") || os.Getenv("SMS_DISABLED") == "1"
			if smsDisabled {
				log.Printf("[paperplane-dispatcher] SMS is disabled (SMS_DISABLED=true). Redirecting message %s to WhatsApp", msg.ID)
				if waProv != nil {
					dispatchErr = waProv.SendWhatsApp(ctx, msg)
				} else {
					dispatchErr = fmt.Errorf("WhatsApp provider not initialized (fallback from disabled SMS)")
				}
			} else if snsProv != nil {
				dispatchErr = snsProv.SendSMS(ctx, msg)
			} else {
				dispatchErr = fmt.Errorf("SNS provider not initialized")
			}
		case types.ModeWhatsApp:
			if waProv != nil {
				dispatchErr = waProv.SendWhatsApp(ctx, msg)
			} else {
				dispatchErr = fmt.Errorf("WhatsApp provider not initialized")
			}
		default:
			log.Printf("Unknown delivery mode: %s for message ID: %s", msg.Mode, msg.ID)
		}

		// 2. Error handling: do NOT mark as delivered, send back to SQS for retry
		if dispatchErr != nil {
			log.Printf("FAILED to dispatch message ID %s (mode: %s): %v. Re-queueing in SQS.", msg.ID, msg.Mode, dispatchErr)

			// Check if error is a 429 / Rate Limit error
			if provider.IsRateLimitError(dispatchErr) {
				log.Printf("⚠️ 429 Rate Limit detected for provider '%s'! Pausing locally & setting SQS 1s VisibilityTimeout...", msg.Mode)
				limiter.PauseProvider(ctx, msg.Mode, record.ReceiptHandle, 1*time.Second)
			}

			// Update DynamoDB delivery log status so failures/throttles are tracked
			if logStore != nil && msg.LogDate != "" && msg.LogSK != "" {
				status := "FAILED"
				if provider.IsRateLimitError(dispatchErr) {
					status = "THROTTLED"
				}
				_ = logStore.LogStatusUpdate(ctx, msg.LogDate, msg.LogSK, status, string(msg.Mode), dispatchErr.Error())
			}

			// Add to SQS BatchItemFailures so SQS automatically re-queues this specific record
			batchFailures = append(batchFailures, events.SQSBatchItemFailure{
				ItemIdentifier: record.MessageId,
			})
			break // Stop processing subsequent items in this batch to respect backoff
		}

		// 3. Success: Update DynamoDB status to DELIVERED
		if logStore != nil && msg.LogDate != "" && msg.LogSK != "" {
			_ = logStore.LogStatusUpdate(ctx, msg.LogDate, msg.LogSK, "DELIVERED", string(msg.Mode), "")
		}

		log.Printf("SUCCESSFULLY dispatched message ID: %s to %s", msg.ID, msg.To)
	}

	return events.SQSEventResponse{
		BatchItemFailures: batchFailures,
	}, nil
}

// ProcessMessagePayload processes a single message payload directly
func ProcessMessagePayload(ctx context.Context, msg types.MessagePayload, receiptHandle string) error {
	limiter := provider.GetLimiter()

	if limiter.IsPaused(msg.Mode) {
		log.Printf("[paperlane-dispatcher] Provider '%s' is in pause window, waiting before processing ID %s...", msg.Mode, msg.ID)
		limiter.WaitIfPaused(ctx, msg.Mode)
	}

	var dispatchErr error
	switch msg.Mode {
	case types.ModeEmail:
		if sesProv != nil {
			dispatchErr = sesProv.SendEmail(ctx, msg)
		} else {
			dispatchErr = fmt.Errorf("SES provider not initialized")
		}
	case types.ModeSMS:
		if snsProv != nil {
			dispatchErr = snsProv.SendSMS(ctx, msg)
		} else {
			dispatchErr = fmt.Errorf("SNS provider not initialized")
		}
	case types.ModeWhatsApp:
		if waProv != nil {
			dispatchErr = waProv.SendWhatsApp(ctx, msg)
		} else {
			dispatchErr = fmt.Errorf("WhatsApp provider not initialized")
		}
	default:
		log.Printf("Unknown delivery mode: %s for message ID: %s", msg.Mode, msg.ID)
	}

	if dispatchErr != nil {
		if provider.IsRateLimitError(dispatchErr) {
			log.Printf("⚠️ 429 Rate Limit detected for provider '%s'! Pausing locally...", msg.Mode)
			limiter.PauseProvider(ctx, msg.Mode, receiptHandle, 1*time.Second)
		}
		return dispatchErr
	}

	if logStore != nil && msg.LogDate != "" && msg.LogSK != "" {
		_ = logStore.LogStatusUpdate(ctx, msg.LogDate, msg.LogSK, "DELIVERED", string(msg.Mode), "")
	}

	return nil
}

// RunPoller runs a continuous SQS long-poll loop for local/standalone mode.
// In AWS Lambda, SQS invokes SQSHandler directly — this is only for local test harness.
func RunPoller(ctx context.Context, sqsClient *sqs.Client, queueURL string) {
	log.Printf("[paperlane-dispatcher] SQS poller started on queue: %s", queueURL)
	for {
		select {
		case <-ctx.Done():
			log.Println("[paperlane-dispatcher] Poller shutting down.")
			return
		default:
		}

		out, err := sqsClient.ReceiveMessage(ctx, &sqs.ReceiveMessageInput{
			QueueUrl:            aws.String(queueURL),
			MaxNumberOfMessages: 10,
			WaitTimeSeconds:     2, // long poll
		})
		if err != nil {
			log.Printf("[paperlane-dispatcher] ReceiveMessage error: %v", err)
			time.Sleep(1 * time.Second)
			continue
		}
		if len(out.Messages) == 0 {
			continue
		}

		// Translate raw SQS messages into Lambda event format and reuse handler
		var records []events.SQSMessage
		for _, m := range out.Messages {
			records = append(records, events.SQSMessage{
				MessageId:     *m.MessageId,
				ReceiptHandle: *m.ReceiptHandle,
				Body:          *m.Body,
			})
		}

		resp, _ := SQSHandler(ctx, events.SQSEvent{Records: records})

		// Build failure set for fast lookup
		failed := make(map[string]bool)
		for _, f := range resp.BatchItemFailures {
			failed[f.ItemIdentifier] = true
		}

		// Delete only successfully processed messages
		for _, m := range out.Messages {
			if !failed[*m.MessageId] {
				_, _ = sqsClient.DeleteMessage(ctx, &sqs.DeleteMessageInput{
					QueueUrl:      aws.String(queueURL),
					ReceiptHandle: m.ReceiptHandle,
				})
			}
		}
	}
}

func main() {
	if os.Getenv("AWS_LAMBDA_FUNCTION_NAME") == "" {
		log.Println("[paperlane-dispatcher] Standalone mode — starting SQS poller...")
		queueURL := os.Getenv("SQS_QUEUE_URL")
		if queueURL == "" {
			log.Fatal("[paperlane-dispatcher] SQS_QUEUE_URL must be set in standalone mode")
		}
		httpClient := &http.Client{
			Transport: &http.Transport{
				MaxIdleConns:        2000,
				MaxIdleConnsPerHost: 2000,
				IdleConnTimeout:     90 * time.Second,
			},
			Timeout: 30 * time.Second,
		}
		cfg, err := config.LoadDefaultConfig(context.Background(), config.WithHTTPClient(httpClient))
		if err != nil {
			log.Fatalf("[paperlane-dispatcher] Failed to load AWS config: %v", err)
		}
		sqsClient := sqs.NewFromConfig(cfg)
		RunPoller(context.Background(), sqsClient, queueURL)
		return
	}
	lambda.Start(SQSHandler)
}
