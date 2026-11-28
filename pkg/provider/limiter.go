package provider

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"paperplane/pkg/types"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/smithy-go"
)

// ProviderLimiter manages both in-memory warm Lambda container pauses
// and global AWS SQS VisibilityTimeout delays (stateless across all Lambda instances).
type ProviderLimiter struct {
	mu          sync.RWMutex
	pausedUntil map[types.DeliveryMode]time.Time
	sqsClient   *sqs.Client
}

var globalLimiter *ProviderLimiter
var once sync.Once

// GetLimiter returns the singleton ProviderLimiter instance.
func GetLimiter() *ProviderLimiter {
	once.Do(func() {
		ctx := context.Background()
		var sqsClient *sqs.Client

		cfg, err := config.LoadDefaultConfig(ctx)
		if err == nil {
			sqsClient = sqs.NewFromConfig(cfg)
		} else {
			log.Printf("[rate-limiter] Warning: AWS SQS client failed to load in limiter: %v", err)
		}

		globalLimiter = &ProviderLimiter{
			pausedUntil: make(map[types.DeliveryMode]time.Time),
			sqsClient:   sqsClient,
		}
	})
	return globalLimiter
}

// IsPaused checks if the provider is currently paused in this warm Lambda execution environment.
func (l *ProviderLimiter) IsPaused(mode types.DeliveryMode) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()

	until, exists := l.pausedUntil[mode]
	if !exists {
		return false
	}
	return time.Now().Before(until)
}

// WaitIfPaused blocks the warm Lambda instance if the provider was recently paused by 429.
func (l *ProviderLimiter) WaitIfPaused(ctx context.Context, mode types.DeliveryMode) {
	for l.IsPaused(mode) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
			// Poll until warm container's 1s pause window elapses
		}
	}
}

// PauseProvider sets a local warm-container pause lock AND changes SQS VisibilityTimeout to 1s
// so SQS holds the message globally across ALL Lambda instances for 1 second.
func (l *ProviderLimiter) PauseProvider(ctx context.Context, mode types.DeliveryMode, receiptHandle string, duration time.Duration) {
	l.mu.Lock()
	until := time.Now().Add(duration)
	l.pausedUntil[mode] = until
	l.mu.Unlock()

	log.Printf("[rate-limiter] 🔒 PAUSED provider '%s' locally until %s due to 429 Rate Limit", mode, until.Format("15:04:05.000"))

	// 🌐 AWS Lambda Native Global Pause: Tell SQS to delay this message for 1s across ALL Lambda instances
	queueURL := os.Getenv("SQS_QUEUE_URL")
	if l.sqsClient != nil && receiptHandle != "" && queueURL != "" {
		delaySeconds := int32(duration.Seconds())
		if delaySeconds < 1 {
			delaySeconds = 1
		}

		_, err := l.sqsClient.ChangeMessageVisibility(ctx, &sqs.ChangeMessageVisibilityInput{
			QueueUrl:          &queueURL,
			ReceiptHandle:     &receiptHandle,
			VisibilityTimeout: delaySeconds, // Holds message in SQS globally for 1 second
		})

		if err != nil {
			log.Printf("[rate-limiter] Warning: ChangeMessageVisibility failed for SQS: %v", err)
		} else {
			log.Printf("[rate-limiter] 🌐 SQS VisibilityTimeout set to %ds for message receiptHandle (stateless across all Lambda instances)", delaySeconds)
		}
	}
}

// IsRateLimitError detects HTTP 429 status codes or AWS Throttling exceptions.
func IsRateLimitError(err error) bool {
	if err == nil {
		return false
	}

	errStr := strings.ToLower(err.Error())

	// Check HTTP 429 status strings, AWS Throttling, or Meta WhatsApp rate limit codes
	if strings.Contains(errStr, "429") || strings.Contains(errStr, "too many requests") || 
		strings.Contains(errStr, "rate limit") || strings.Contains(errStr, "130429") ||
		strings.Contains(errStr, "throttling") || strings.Contains(errStr, "rate exceeded") {
		return true
	}

	// Check AWS Smithy API Throttling errors
	var oe *smithy.GenericAPIError
	if errors.As(err, &oe) {
		code := strings.ToLower(oe.ErrorCode())
		if strings.Contains(code, "throttling") || strings.Contains(code, "limitexceeded") || strings.Contains(code, "requestlimitexceeded") {
			return true
		}
	}

	return false
}
