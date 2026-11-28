package provider

import (
	"context"
	"fmt"

	"paperplane/pkg/types"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	snsTypes "github.com/aws/aws-sdk-go-v2/service/sns/types"
)

type SNSProvider struct {
	client *sns.Client
}

func NewSNSProvider(ctx context.Context) (*SNSProvider, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config for SNS: %w", err)
	}
	return &SNSProvider{
		client: sns.NewFromConfig(cfg),
	}, nil
}

func (p *SNSProvider) SendSMS(ctx context.Context, msg types.MessagePayload) error {
	if msg.To == "" {
		return fmt.Errorf("missing 'to' recipient phone number in payload")
	}

	messageAttributes := make(map[string]snsTypes.MessageAttributeValue)

	// Set Transactional SMS Type for high priority OTP delivery
	messageAttributes["AWS.SNS.SMS.SMSType"] = snsTypes.MessageAttributeValue{
		DataType:    strPtr("String"),
		StringValue: strPtr("Transactional"),
	}

	// Set caller-provided Sender ID if present
	if msg.From != "" {
		messageAttributes["AWS.SNS.SMS.SenderID"] = snsTypes.MessageAttributeValue{
			DataType:    strPtr("String"),
			StringValue: strPtr(msg.From),
		}
	}

	// Set optional India DLT Entity / Template ID if present
	if msg.DLTTemplateID != "" {
		messageAttributes["AWS.MM.SMS.TemplateId"] = snsTypes.MessageAttributeValue{
			DataType:    strPtr("String"),
			StringValue: strPtr(msg.DLTTemplateID),
		}
	}

	input := &sns.PublishInput{
		PhoneNumber:       &msg.To,
		Message:           &msg.Body,
		MessageAttributes: messageAttributes,
	}

	_, err := p.client.Publish(ctx, input)
	if err != nil {
		return fmt.Errorf("SNS Publish SMS failed: %w", err)
	}
	return nil
}

func strPtr(s string) *string {
	return &s
}
