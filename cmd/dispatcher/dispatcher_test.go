package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"paperplane/pkg/logger"
	"paperplane/pkg/provider"
	"paperplane/pkg/types"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamoTypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
)

func setupDispatcherTestEnvironment(t *testing.T) (*sqs.Client, string, *dynamodb.Client) {
	flociEndpoint := "http://localhost:4566"
	testQ := "paperplane-dispatcher-test-queue"
	testTable := "paperplane_logs"

	os.Setenv("AWS_REGION", "us-east-1")
	os.Setenv("AWS_ACCESS_KEY_ID", "test")
	os.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	os.Setenv("AWS_ENDPOINT_URL", flociEndpoint)
	os.Setenv("LOGS_TABLE_NAME", testTable)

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

	// 1. Setup SQS
	sqsClient := sqs.NewFromConfig(cfg)
	qOut, err := sqsClient.CreateQueue(ctx, &sqs.CreateQueueInput{
		QueueName: aws.String(testQ),
	})
	qURL := ""
	if err == nil {
		qURL = *qOut.QueueUrl
	} else {
		gOut, _ := sqsClient.GetQueueUrl(ctx, &sqs.GetQueueUrlInput{QueueName: aws.String(testQ)})
		if gOut != nil {
			qURL = *gOut.QueueUrl
		}
	}
	os.Setenv("SQS_QUEUE_URL", qURL)

	// 2. Setup DynamoDB table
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

	// 3. Setup SES Identity
	sesClient := sesv2.NewFromConfig(cfg)
	_, _ = sesClient.CreateEmailIdentity(ctx, &sesv2.CreateEmailIdentityInput{
		EmailIdentity: aws.String("noreply@arcopscloud.in"),
	})

	// Inject providers initialized with Floci
	sesProv, _ = provider.NewSESProvider(ctx)
	snsProv, _ = provider.NewSNSProvider(ctx)
	waProv = provider.NewWhatsAppProvider()
	logStore = logger.NewLogStoreWithClient(dynamoClient, testTable)

	return sqsClient, qURL, dynamoClient
}

func TestDispatcher_ProcessEmail_EndToEnd(t *testing.T) {
	_, _, _ = setupDispatcherTestEnvironment(t)
	ctx := context.Background()

	msgID := fmt.Sprintf("disp_test_%d", time.Now().UnixNano())
	recipient := "client@startup.io"

	dateStr, sk, err := logStore.LogQueued(ctx, msgID, recipient, "email")
	if err != nil {
		t.Fatalf("LogQueued failed: %v", err)
	}

	payload := types.MessagePayload{
		ID:        msgID,
		Mode:      types.ModeEmail,
		From:      "noreply@arcopscloud.in",
		To:        recipient,
		Subject:   "Your ArcOps Activation Code",
		Body:      "Your code is 888999",
		LogDate:   dateStr,
		LogSK:     sk,
		CreatedAt: time.Now(),
	}

	err = ProcessMessagePayload(ctx, payload, "test-receipt-handle")
	if err != nil {
		t.Fatalf("ProcessMessagePayload failed for email: %v", err)
	}

	// Verify DynamoDB log was updated to DELIVERED
	logs, err := logStore.QueryLogsByDate(ctx, dateStr, 20)
	if err != nil {
		t.Fatalf("QueryLogsByDate failed: %v", err)
	}

	delivered := false
	for _, l := range logs {
		if l.MessageID == msgID && l.Status == "DELIVERED" {
			delivered = true
			break
		}
	}
	if !delivered {
		t.Fatalf("Expected message %s to have DELIVERED status in DynamoDB logs", msgID)
	}
}

func TestDispatcher_ProcessSMS_EndToEnd(t *testing.T) {
	_, _, _ = setupDispatcherTestEnvironment(t)
	ctx := context.Background()

	msgID := fmt.Sprintf("disp_sms_%d", time.Now().UnixNano())
	recipient := "+919999988888"

	dateStr, sk, _ := logStore.LogQueued(ctx, msgID, recipient, "sms")

	payload := types.MessagePayload{
		ID:        msgID,
		Mode:      types.ModeSMS,
		To:        recipient,
		Body:      "Your ArcOps OTP is 554433",
		LogDate:   dateStr,
		LogSK:     sk,
		CreatedAt: time.Now(),
	}

	err := ProcessMessagePayload(ctx, payload, "test-receipt-sms")
	if err != nil {
		t.Fatalf("ProcessMessagePayload failed for SMS: %v", err)
	}
}

func TestDispatcher_SQSHandler_BatchEvent(t *testing.T) {
	_, _, _ = setupDispatcherTestEnvironment(t)
	ctx := context.Background()

	payload := types.MessagePayload{
		ID:        "msg_batch_1",
		Mode:      types.ModeSMS,
		To:        "+919876543210",
		Body:      "OTP: 123456",
		CreatedAt: time.Now(),
	}
	b, _ := json.Marshal(payload)

	sqsEvent := events.SQSEvent{
		Records: []events.SQSMessage{
			{
				MessageId:     "sqs-rec-1",
				ReceiptHandle: "handle-1",
				Body:          string(b),
			},
		},
	}

	resp, err := SQSHandler(ctx, sqsEvent)
	if err != nil {
		t.Fatalf("SQSHandler returned error: %v", err)
	}

	if len(resp.BatchItemFailures) != 0 {
		t.Fatalf("Expected 0 batch failures, got: %d", len(resp.BatchItemFailures))
	}
}
