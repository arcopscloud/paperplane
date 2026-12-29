package provider

import (
	"context"
	"fmt"
	"os"

	"paperplane/pkg/types"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	sesTypes "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
)

type SESProvider struct {
	client *sesv2.Client
}

func NewSESProvider(ctx context.Context) (*SESProvider, error) {
	opts := []func(*config.LoadOptions) error{}
	if region := os.Getenv("SES_REGION"); region != "" {
		opts = append(opts, config.WithRegion(region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config for SES: %w", err)
	}
	return &SESProvider{
		client: sesv2.NewFromConfig(cfg),
	}, nil
}

func (p *SESProvider) SendEmail(ctx context.Context, msg types.MessagePayload) error {
	if msg.From == "" {
		return fmt.Errorf("missing 'from' sender email address in payload")
	}
	if msg.To == "" {
		return fmt.Errorf("missing 'to' recipient email address in payload")
	}

	input := &sesv2.SendEmailInput{
		FromEmailAddress: &msg.From,
		Destination: &sesTypes.Destination{
			ToAddresses: []string{msg.To},
		},
		Content: &sesTypes.EmailContent{
			Simple: &sesTypes.Message{
				Subject: &sesTypes.Content{
					Data: &msg.Subject,
				},
				Body: &sesTypes.Body{
					Html: &sesTypes.Content{
						Data: &msg.Body,
					},
				},
			},
		},
	}

	_, err := p.client.SendEmail(ctx, input)
	if err != nil {
		return fmt.Errorf("SES SendEmail failed: %w", err)
	}
	return nil
}

type DKIMRecord struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Type  string `json:"type"`
}

type DomainIdentityResponse struct {
	Domain      string       `json:"domain"`
	Verified    bool         `json:"verified"`
	Status      string       `json:"status"`
	DKIMRecords []DKIMRecord `json:"dkim_records"`
}

func (p *SESProvider) CreateDomainIdentity(ctx context.Context, domain string) (*DomainIdentityResponse, error) {
	input := &sesv2.CreateEmailIdentityInput{
		EmailIdentity: &domain,
	}

	out, err := p.client.CreateEmailIdentity(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to create domain identity in SES: %w", err)
	}

	var dkimRecords []DKIMRecord
	if out.DkimAttributes != nil {
		for _, token := range out.DkimAttributes.Tokens {
			dkimRecords = append(dkimRecords, DKIMRecord{
				Name:  fmt.Sprintf("%s._domainkey.%s", token, domain),
				Value: fmt.Sprintf("%s.dkim.amazonses.com", token),
				Type:  "CNAME",
			})
		}
	}

	status := "PENDING"
	if out.DkimAttributes != nil && out.DkimAttributes.Status == sesTypes.DkimStatusSuccess {
		status = "VERIFIED"
	}

	return &DomainIdentityResponse{
		Domain:      domain,
		Verified:    status == "VERIFIED",
		Status:      status,
		DKIMRecords: dkimRecords,
	}, nil
}

func (p *SESProvider) GetDomainIdentity(ctx context.Context, domain string) (*DomainIdentityResponse, error) {
	input := &sesv2.GetEmailIdentityInput{
		EmailIdentity: &domain,
	}

	out, err := p.client.GetEmailIdentity(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to get domain identity from SES: %w", err)
	}

	var dkimRecords []DKIMRecord
	if out.DkimAttributes != nil {
		for _, token := range out.DkimAttributes.Tokens {
			dkimRecords = append(dkimRecords, DKIMRecord{
				Name:  fmt.Sprintf("%s._domainkey.%s", token, domain),
				Value: fmt.Sprintf("%s.dkim.amazonses.com", token),
				Type:  "CNAME",
			})
		}
	}

	status := "PENDING"
	if out.DkimAttributes != nil && out.DkimAttributes.Status == sesTypes.DkimStatusSuccess {
		status = "VERIFIED"
	}

	return &DomainIdentityResponse{
		Domain:      domain,
		Verified:    status == "VERIFIED",
		Status:      status,
		DKIMRecords: dkimRecords,
	}, nil
}
