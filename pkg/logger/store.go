package logger

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamoTypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// DeliveryLog represents the record stored in DynamoDB paperplane_logs
type DeliveryLog struct {
	PK              string `json:"pk" dynamodbav:"PK"`                             // DATE#YYYY-MM-DD
	SK              string `json:"sk" dynamodbav:"SK"`                             // TIMESTAMP#RECIPIENT#MSG_ID
	TenantID        string `json:"tenant_id,omitempty" dynamodbav:"tenant_id,omitempty"` // Optional: multi-tenant identifier
	MessageID       string `json:"message_id" dynamodbav:"message_id"`
	Recipient       string `json:"recipient" dynamodbav:"recipient"`               // mobile or email
	Channel         string `json:"channel" dynamodbav:"channel"`                   // email, sms, whatsapp
	Status          string `json:"status" dynamodbav:"status"`                     // QUEUED, DELIVERED, FAILED
	CarrierResponse string `json:"carrier_response,omitempty" dynamodbav:"carrier_response,omitempty"`
	Error           string `json:"error,omitempty" dynamodbav:"error,omitempty"`
	CreatedAt       int64  `json:"created_at" dynamodbav:"created_at"`
	UpdatedAt       int64  `json:"updated_at" dynamodbav:"updated_at"`
	ExpiresAt       int64  `json:"expires_at" dynamodbav:"expires_at"`             // 7-day TTL auto-cleanup
}

type LogStore struct {
	client    *dynamodb.Client
	tableName string
}

var defaultLogStore *LogStore

// NewLogStoreWithClient initializes a LogStore with a specific DynamoDB client
func NewLogStoreWithClient(client *dynamodb.Client, tableName string) *LogStore {
	if tableName == "" {
		tableName = os.Getenv("LOGS_TABLE_NAME")
		if tableName == "" {
			tableName = "paperplane_logs"
		}
	}
	defaultLogStore = &LogStore{
		client:    client,
		tableName: tableName,
	}
	return defaultLogStore
}

func InitLogStore(ctx context.Context) *LogStore {
	if defaultLogStore != nil {
		return defaultLogStore
	}

	tableName := os.Getenv("LOGS_TABLE_NAME")
	if tableName == "" {
		tableName = "paperplane_logs"
	}

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Printf("Warning: failed to load AWS config for DynamoDB LogStore: %v", err)
		return nil
	}

	defaultLogStore = &LogStore{
		client:    dynamodb.NewFromConfig(cfg),
		tableName: tableName,
	}
	return defaultLogStore
}

// LogQueued is called by Ingest Lambda to record initial QUEUED status
func (s *LogStore) LogQueued(ctx context.Context, msgID, recipient, channel string, tenantID ...string) (string, string, error) {
	now := time.Now()
	dateStr := now.Format("2006-01-02")
	sk := fmt.Sprintf("%d#%s#%s", now.UnixNano(), recipient, msgID)
	ttl := now.Add(30 * 24 * time.Hour).Unix() // 30-day auto-TTL in DynamoDB for monthly reconciliation

	if s == nil || s.client == nil {
		return dateStr, sk, nil // Gracefully skip DynamoDB write in local testing
	}

	var tid string
	if len(tenantID) > 0 {
		tid = tenantID[0]
	}

	logEntry := DeliveryLog{
		PK:        "DATE#" + dateStr,
		SK:        sk,
		TenantID:  tid,
		MessageID: msgID,
		Recipient: recipient,
		Channel:   channel,
		Status:    "QUEUED",
		CreatedAt: now.Unix(),
		UpdatedAt: now.Unix(),
		ExpiresAt: ttl,
	}

	av, err := attributevalue.MarshalMap(logEntry)
	if err != nil {
		return dateStr, sk, fmt.Errorf("failed to marshal log item: %w", err)
	}

	_, err = s.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.tableName),
		Item:      av,
	})
	if err != nil {
		log.Printf("DynamoDB LogQueued error: %v", err)
		return dateStr, sk, err
	}
	return dateStr, sk, nil
}

// LogStatusUpdate is called by Worker/Dispatcher when carrier successfully sends the message
func (s *LogStore) LogStatusUpdate(ctx context.Context, dateStr, sk, status, carrierResp, errMsg string) error {
	if s == nil || s.client == nil {
		return nil
	}

	pk := dateStr
	if len(pk) == 10 { // "2006-01-02"
		pk = "DATE#" + pk
	}

	now := time.Now().Unix()
	updateExpr := "SET #status = :s, #updated = :u"
	exprAttrNames := map[string]string{
		"#status":  "status",
		"#updated": "updated_at",
	}
	exprAttrValues := map[string]dynamoTypes.AttributeValue{
		":s": &dynamoTypes.AttributeValueMemberS{Value: status},
		":u": &dynamoTypes.AttributeValueMemberN{Value: fmt.Sprintf("%d", now)},
	}

	if carrierResp != "" {
		updateExpr += ", #carrier = :c"
		exprAttrNames["#carrier"] = "carrier_response"
		exprAttrValues[":c"] = &dynamoTypes.AttributeValueMemberS{Value: carrierResp}
	}
	if errMsg != "" {
		updateExpr += ", #err = :e"
		exprAttrNames["#err"] = "error"
		exprAttrValues[":e"] = &dynamoTypes.AttributeValueMemberS{Value: errMsg}
	}

	_, err := s.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(s.tableName),
		Key: map[string]dynamoTypes.AttributeValue{
			"PK": &dynamoTypes.AttributeValueMemberS{Value: pk},
			"SK": &dynamoTypes.AttributeValueMemberS{Value: sk},
		},
		UpdateExpression:          aws.String(updateExpr),
		ExpressionAttributeNames:  exprAttrNames,
		ExpressionAttributeValues: exprAttrValues,
	})
	if err != nil {
		log.Printf("DynamoDB LogStatusUpdate error: %v", err)
		return err
	}
	return nil
}

// QueryLogsByDate returns bulk logs for the dashboard paginated (optionally filtered by tenant_id)
func (s *LogStore) QueryLogsByDate(ctx context.Context, dateStr string, limit int32, tenantID ...string) ([]DeliveryLog, error) {
	if s == nil || s.client == nil {
		return []DeliveryLog{}, nil
	}

	if dateStr == "" {
		dateStr = time.Now().Format("2006-01-02")
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var tid string
	if len(tenantID) > 0 {
		tid = tenantID[0]
	}

	logs, _, err := s.querySingleDate(ctx, dateStr, int(limit), 0, tid)
	return logs, err
}

// QueryLogsWindow returns paginated logs (up to limit per window) either for a specific date
// or across the last 30 days (newest first) when dateStr is empty.
func (s *LogStore) QueryLogsWindow(ctx context.Context, dateStr string, limit, offset int, tenantID ...string) ([]DeliveryLog, bool, error) {
	if s == nil || s.client == nil {
		return []DeliveryLog{}, false, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	var tid string
	if len(tenantID) > 0 {
		tid = tenantID[0]
	}

	if dateStr != "" {
		return s.querySingleDate(ctx, dateStr, limit, offset, tid)
	}

	need := offset + limit + 1
	collected := make([]DeliveryLog, 0, need)
	now := time.Now()
	for d := 0; d < 30 && len(collected) < need; d++ {
		day := now.AddDate(0, 0, -d).Format("2006-01-02")
		dayLogs, _, err := s.querySingleDate(ctx, day, need-len(collected), 0, tid)
		if err != nil {
			return nil, false, err
		}
		collected = append(collected, dayLogs...)
	}

	if offset >= len(collected) {
		return []DeliveryLog{}, false, nil
	}
	end := offset + limit
	hasMore := len(collected) > end
	if end > len(collected) {
		end = len(collected)
	}
	return collected[offset:end], hasMore, nil
}

func (s *LogStore) querySingleDate(ctx context.Context, dateStr string, limit, offset int, tid string) ([]DeliveryLog, bool, error) {
	pk := "DATE#" + dateStr
	need := offset + limit + 1
	var collected []DeliveryLog
	var lastKey map[string]dynamoTypes.AttributeValue

	for len(collected) < need {
		pageLimit := int32(need - len(collected))
		if tid != "" && pageLimit < 50 {
			pageLimit = 50
		}
		queryInput := &dynamodb.QueryInput{
			TableName:              aws.String(s.tableName),
			KeyConditionExpression: aws.String("PK = :pk"),
			ExpressionAttributeValues: map[string]dynamoTypes.AttributeValue{
				":pk": &dynamoTypes.AttributeValueMemberS{Value: pk},
			},
			ScanIndexForward:  aws.Bool(false),
			Limit:             aws.Int32(pageLimit),
			ExclusiveStartKey: lastKey,
		}
		if tid != "" {
			queryInput.FilterExpression = aws.String("tenant_id = :tid")
			queryInput.ExpressionAttributeValues[":tid"] = &dynamoTypes.AttributeValueMemberS{Value: tid}
		}

		out, err := s.client.Query(ctx, queryInput)
		if err != nil {
			return nil, false, fmt.Errorf("query logs failed: %w", err)
		}

		var batch []DeliveryLog
		if err := attributevalue.UnmarshalListOfMaps(out.Items, &batch); err != nil {
			return nil, false, fmt.Errorf("unmarshal logs failed: %w", err)
		}
		collected = append(collected, batch...)

		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		lastKey = out.LastEvaluatedKey
	}

	if offset >= len(collected) {
		return []DeliveryLog{}, false, nil
	}
	end := offset + limit
	hasMore := len(collected) > end
	if end > len(collected) {
		end = len(collected)
	}
	return collected[offset:end], hasMore, nil
}
