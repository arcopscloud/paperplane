package logger

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamoTypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestLogStore_Floci_EndToEnd(t *testing.T) {
	flociEndpoint := "http://localhost:4566"
	testTable := "paperplane_logs_unit_test"

	os.Setenv("AWS_REGION", "us-east-1")
	os.Setenv("AWS_ACCESS_KEY_ID", "test")
	os.Setenv("AWS_SECRET_ACCESS_KEY", "test")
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

	dynamoClient := dynamodb.NewFromConfig(cfg)

	// Create test table in Floci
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

	store := &LogStore{
		client:    dynamoClient,
		tableName: testTable,
	}

	msgID := fmt.Sprintf("unit_log_%d", time.Now().UnixNano())
	recipient := "+919876543210"

	// 1. Log Queued
	dateStr, sk, err := store.LogQueued(ctx, msgID, recipient, "sms")
	if err != nil {
		t.Fatalf("LogQueued failed: %v", err)
	}

	// 2. Update to DELIVERED
	err = store.LogStatusUpdate(ctx, dateStr, sk, "DELIVERED", "HTTP 200 OK", "")
	if err != nil {
		t.Fatalf("LogStatusUpdate failed: %v", err)
	}

	// 3. Query logs back
	logs, err := store.QueryLogsByDate(ctx, dateStr, 20)
	if err != nil {
		t.Fatalf("QueryLogsByDate failed: %v", err)
	}

	found := false
	for _, l := range logs {
		if l.MessageID == msgID {
			found = true
			if l.Status != "DELIVERED" {
				t.Errorf("Expected status DELIVERED, got: %s", l.Status)
			}
			if l.CarrierResponse != "HTTP 200 OK" {
				t.Errorf("Expected carrier response 'HTTP 200 OK', got: %s", l.CarrierResponse)
			}
			break
		}
	}
	if !found {
		t.Fatalf("Logged message ID %s was not returned by DynamoDB query", msgID)
	}
}
