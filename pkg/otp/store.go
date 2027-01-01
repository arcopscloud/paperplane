package otp

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamoTypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// TokenRecord holds an individual channel token (e.g. WhatsApp or SMS)
type TokenRecord struct {
	Token     string `json:"token" dynamodbav:"token"`
	Channel   string `json:"channel,omitempty" dynamodbav:"channel,omitempty"`
	ExpiresAt int64  `json:"expires_at" dynamodbav:"expires_at"` // Epoch in seconds for DynamoDB TTL
}

// DynamoOTPItem represents the record stored in DynamoDB table paperplane_otps
type DynamoOTPItem struct {
	Identifier string        `json:"identifier" dynamodbav:"identifier"`                   // Email or mobile phone (or tenant_id#mobile in MT) (HASH key)
	TenantID   string        `json:"tenant_id,omitempty" dynamodbav:"tenant_id,omitempty"` // Optional: multi-tenant identifier
	Tokens     []TokenRecord `json:"tokens" dynamodbav:"tokens"`                           // Holds WhatsApp + SMS active tokens
	ExpiresAt  int64         `json:"expires_at" dynamodbav:"expires_at"`                   // Top-level DynamoDB TTL in seconds
	UpdatedAt  int64         `json:"updated_at" dynamodbav:"updated_at"`
}

// OTPRecord provides backwards compatibility
type OTPRecord struct {
	Recipient string    `json:"recipient,omitempty"`
	Token     string    `json:"token"`
	Channel   string    `json:"channel,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// MemoryOTPStore provides fast, concurrent-safe in-memory cache
type MemoryCache struct {
	mu        sync.RWMutex
	items     map[string][]TokenRecord
	cooldowns map[string]int64
}

func newMemoryCache() *MemoryCache {
	return &MemoryCache{
		items:     make(map[string][]TokenRecord),
		cooldowns: make(map[string]int64),
	}
}

// Store coordinates DynamoDB persistent multi-container storage with local memory caching
type Store struct {
	client    *dynamodb.Client
	tableName string
	mem       *MemoryCache
}

// MemoryOTPStore alias for backwards compatibility
type MemoryOTPStore = Store

var (
	defaultStore *Store
	storeOnce    sync.Once
)

// NewStoreWithClient initializes a Store with a specific DynamoDB client and table name
func NewStoreWithClient(client *dynamodb.Client, tableName string) *Store {
	if tableName == "" {
		tableName = os.Getenv("OTPS_TABLE_NAME")
		if tableName == "" {
			tableName = "paperplane_otps"
		}
	}
	s := &Store{
		client:    client,
		tableName: tableName,
		mem:       newMemoryCache(),
	}
	defaultStore = s
	return s
}

// InitOTPStore initializes Store with default AWS config
func InitOTPStore(ctx context.Context) *Store {
	if defaultStore != nil {
		return defaultStore
	}

	tableName := os.Getenv("OTPS_TABLE_NAME")
	if tableName == "" {
		tableName = "paperplane_otps"
	}

	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Printf("[paperplane-otp] Warning: failed to load AWS config for DynamoDB OTP store: %v. Using in-memory store.", err)
		return GetStore()
	}

	client := dynamodb.NewFromConfig(cfg)
	return NewStoreWithClient(client, tableName)
}

// GetStore returns the singleton Store (defaults to in-memory if not initialized with DynamoDB)
func GetStore() *Store {
	storeOnce.Do(func() {
		if defaultStore == nil {
			tableName := os.Getenv("OTPS_TABLE_NAME")
			if tableName == "" {
				tableName = "paperplane_otps"
			}
			defaultStore = &Store{
				tableName: tableName,
				mem:       newMemoryCache(),
			}
		}
	})
	return defaultStore
}

// makeKey returns recipient or tenant_id#recipient for MT isolation
func makeKey(recipient string, tenantID string) string {
	if tenantID == "" {
		return recipient
	}
	return tenantID + "#" + recipient
}

// Save stores the token for the recipient (email or mobile) along with optional channel and tenantID
func (s *Store) Save(ctx context.Context, recipient, token string, expiry time.Duration, tenantID ...string) {
	var tid string
	if len(tenantID) > 0 {
		tid = tenantID[0]
	}
	s.SaveWithChannel(ctx, recipient, token, "", expiry, tid)
}

// SaveWithChannel stores the token in DynamoDB (and memory cache), preserving existing unexpired tokens
// so that both WhatsApp and SMS tokens remain active and can be verified across all Lambda containers.
// If tenantID is provided, it isolates the record per tenant (MT mode).
func (s *Store) SaveWithChannel(ctx context.Context, recipient, token, channel string, expiry time.Duration, tenantID ...string) {
	nowUnix := time.Now().Unix()
	newExpiresAt := nowUnix + int64(expiry.Seconds())

	var tid string
	if len(tenantID) > 0 {
		tid = tenantID[0]
	}
	key := makeKey(recipient, tid)

	newToken := TokenRecord{
		Token:     token,
		Channel:   channel,
		ExpiresAt: newExpiresAt,
	}

	// 1. Update in-memory cache
	s.mem.mu.Lock()
	var memActive []TokenRecord
	for _, rec := range s.mem.items[key] {
		// Keep other active channels; if same channel, replace with newer token
		if rec.ExpiresAt > nowUnix && (channel == "" || rec.Channel != channel) {
			memActive = append(memActive, rec)
		}
	}
	memActive = append(memActive, newToken)
	s.mem.items[key] = memActive
	s.mem.mu.Unlock()

	// 2. If DynamoDB client is configured, persist to DynamoDB table
	if s.client != nil {
		var activeTokens []TokenRecord

		// Retrieve existing record to retain any active multi-channel tokens (e.g. WhatsApp when adding SMS)
		out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
			TableName: aws.String(s.tableName),
			Key: map[string]dynamoTypes.AttributeValue{
				"identifier": &dynamoTypes.AttributeValueMemberS{Value: key},
			},
			ConsistentRead: aws.Bool(true),
		})
		if err == nil && out.Item != nil {
			var existing DynamoOTPItem
			if err := attributevalue.UnmarshalMap(out.Item, &existing); err == nil {
				for _, rec := range existing.Tokens {
					// Retain unexpired token for other channels; replace if same channel
					if rec.ExpiresAt > nowUnix && (channel == "" || rec.Channel != channel) {
						activeTokens = append(activeTokens, rec)
					}
				}
			}
		}

		activeTokens = append(activeTokens, newToken)

		// Top-level TTL is the latest expiry among all active tokens
		var maxExpiresAt int64 = newExpiresAt
		for _, rec := range activeTokens {
			if rec.ExpiresAt > maxExpiresAt {
				maxExpiresAt = rec.ExpiresAt
			}
		}

		item := DynamoOTPItem{
			Identifier: key,
			TenantID:   tid,
			Tokens:     activeTokens,
			ExpiresAt:  maxExpiresAt,
			UpdatedAt:  nowUnix,
		}

		av, err := attributevalue.MarshalMap(item)
		if err == nil {
			_, putErr := s.client.PutItem(ctx, &dynamodb.PutItemInput{
				TableName: aws.String(s.tableName),
				Item:      av,
			})
			if putErr != nil {
				log.Printf("[paperplane-otp] Error saving OTP to DynamoDB %s: %v", s.tableName, putErr)
			}
		}
	}
}

// GetTokens retrieves all active, unexpired tokens for a recipient (SMS, WhatsApp, Email).
// It queries DynamoDB first for multi-container accuracy, falling back to local memory cache.
// If tenantID is provided, it retrieves tenant-isolated tokens.
func (s *Store) GetTokens(ctx context.Context, recipient string, tenantID ...string) []string {
	nowUnix := time.Now().Unix()

	var tid string
	if len(tenantID) > 0 {
		tid = tenantID[0]
	}
	key := makeKey(recipient, tid)

	// 1. Try reading from DynamoDB if client is available
	if s.client != nil {
		out, err := s.client.GetItem(ctx, &dynamodb.GetItemInput{
			TableName: aws.String(s.tableName),
			Key: map[string]dynamoTypes.AttributeValue{
				"identifier": &dynamoTypes.AttributeValueMemberS{Value: key},
			},
			ConsistentRead: aws.Bool(true),
		})
		if err == nil && out.Item != nil {
			var item DynamoOTPItem
			if err := attributevalue.UnmarshalMap(out.Item, &item); err == nil {
				var tokens []string
				for _, rec := range item.Tokens {
					if rec.ExpiresAt > nowUnix {
						tokens = append(tokens, rec.Token)
					}
				}
				if len(tokens) > 0 {
					return tokens
				}
			}
		}
	}

	// 2. Fall back to in-memory cache
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()

	records, found := s.mem.items[key]
	if !found || len(records) == 0 {
		return nil
	}

	var tokens []string
	for _, rec := range records {
		if rec.ExpiresAt > nowUnix {
			tokens = append(tokens, rec.Token)
		}
	}

	return tokens
}

// Get retrieves the latest active token for recipient (optionally tenant-isolated)
func (s *Store) Get(ctx context.Context, recipient string, tenantID ...string) (string, bool) {
	tokens := s.GetTokens(ctx, recipient, tenantID...)
	if len(tokens) == 0 {
		return "", false
	}
	return tokens[len(tokens)-1], true
}

// Delete removes the active token record from DynamoDB and memory cache once verified (optionally tenant-isolated)
func (s *Store) Delete(ctx context.Context, recipient string, tenantID ...string) {
	var tid string
	if len(tenantID) > 0 {
		tid = tenantID[0]
	}
	key := makeKey(recipient, tid)

	// Delete from DynamoDB
	if s.client != nil {
		_, err := s.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{
			TableName: aws.String(s.tableName),
			Key: map[string]dynamoTypes.AttributeValue{
				"identifier": &dynamoTypes.AttributeValueMemberS{Value: key},
			},
		})
		if err != nil {
			log.Printf("[paperplane-otp] Error deleting OTP from DynamoDB: %v", err)
		}
	}

	// Delete from memory cache
	s.mem.mu.Lock()
	defer s.mem.mu.Unlock()
	delete(s.mem.items, key)
}

func makeCooldownKey(recipient, tenantID string) string {
	norm := strings.ToLower(strings.TrimSpace(recipient))
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		return "COOLDOWN#" + norm
	}
	return "COOLDOWN#" + tid + "#" + norm
}

// CheckAndSetCooldown enforces a per-tenant, per-recipient OTP send cooldown using the
// existing paperplane_otps DynamoDB table (with TTL cleanup). Fails open on unexpected DB errors.
func (s *Store) CheckAndSetCooldown(ctx context.Context, recipient, tenantID string, cooldown time.Duration) (allowed bool, retryAfter int, err error) {
	if cooldown <= 0 {
		return true, 0, nil
	}

	nowUnix := time.Now().Unix()
	expiresAt := nowUnix + int64(cooldown.Seconds())
	key := makeCooldownKey(recipient, tenantID)

	if s.client != nil {
		item := map[string]dynamoTypes.AttributeValue{
			"identifier": &dynamoTypes.AttributeValueMemberS{Value: key},
			"expires_at": &dynamoTypes.AttributeValueMemberN{Value: timeInt64ToString(expiresAt)},
			"updated_at": &dynamoTypes.AttributeValueMemberN{Value: timeInt64ToString(nowUnix)},
		}
		if tid := strings.TrimSpace(tenantID); tid != "" {
			item["tenant_id"] = &dynamoTypes.AttributeValueMemberS{Value: tid}
		}

		_, putErr := s.client.PutItem(ctx, &dynamodb.PutItemInput{
			TableName:           aws.String(s.tableName),
			Item:                item,
			ConditionExpression: aws.String("attribute_not_exists(identifier) OR expires_at <= :now"),
			ExpressionAttributeValues: map[string]dynamoTypes.AttributeValue{
				":now": &dynamoTypes.AttributeValueMemberN{Value: timeInt64ToString(nowUnix)},
			},
		})
		if putErr == nil {
			return true, 0, nil
		}

		var condErr *dynamoTypes.ConditionalCheckFailedException
		if errors.As(putErr, &condErr) {
			out, getErr := s.client.GetItem(ctx, &dynamodb.GetItemInput{
				TableName: aws.String(s.tableName),
				Key: map[string]dynamoTypes.AttributeValue{
					"identifier": &dynamoTypes.AttributeValueMemberS{Value: key},
				},
				ConsistentRead: aws.Bool(true),
			})
			if getErr == nil && out.Item != nil {
				var existing struct {
					ExpiresAt int64 `dynamodbav:"expires_at"`
				}
				if uErr := attributevalue.UnmarshalMap(out.Item, &existing); uErr == nil && existing.ExpiresAt > nowUnix {
					return false, int(existing.ExpiresAt - nowUnix), nil
				}
			}
			return false, int(cooldown.Seconds()), nil
		}

		// Fail open on unexpected DynamoDB errors so real logins aren't blocked
		log.Printf("[paperplane-otp] Warning: cooldown DynamoDB check failed (failing open): %v", putErr)
		return true, 0, putErr
	}

	// In-memory fallback (local mode / unit tests)
	s.mem.mu.Lock()
	defer s.mem.mu.Unlock()
	if s.mem.cooldowns == nil {
		s.mem.cooldowns = make(map[string]int64)
	}
	if exp, ok := s.mem.cooldowns[key]; ok && exp > nowUnix {
		return false, int(exp - nowUnix), nil
	}
	s.mem.cooldowns[key] = expiresAt
	return true, 0, nil
}

func timeInt64ToString(v int64) string {
	// Fast, zero-dep int64 -> decimal string conversion
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
