package provider

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"paperplane/pkg/types"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	sesTypes "github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"
)

const (
	defaultPrimaryTimeout = 3 * time.Second
	defaultAlertTimeout   = 2 * time.Second
	defaultBurstCooldown  = 2 * time.Second
)

type sesErrorKind int

const (
	sesErrPermanent sesErrorKind = iota
	sesErrBurst
	sesErrDailyQuota
	sesErrUnexpected
)

type sesEmailAPI interface {
	SendEmail(ctx context.Context, params *sesv2.SendEmailInput, optFns ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error)
}

type SESProvider struct {
	client         *sesv2.Client
	primaryAPI     sesEmailAPI
	fallbackAPI    sesEmailAPI
	primaryRegion  string
	fallbackRegion string
	reportEmail    string
	defaultSender  string

	primaryTimeout time.Duration
	alertTimeout   time.Duration
	burstCooldown  time.Duration
	nowFn          func() time.Time

	mu                        sync.RWMutex
	primaryBurstCooldownUntil time.Time
	primaryDayPausedUntil     time.Time
	lastAlertKey              string
}

func NewSESProvider(ctx context.Context) (*SESProvider, error) {
	primaryRegion := strings.TrimSpace(os.Getenv("SES_REGION"))
	fallbackRegion := strings.TrimSpace(os.Getenv("SES_FALLBACK_REGION"))
	reportEmail := strings.TrimSpace(os.Getenv("REPORT_EMAIL"))
	defaultSender := strings.TrimSpace(os.Getenv("DEFAULT_SENDER"))

	primaryOpts := []func(*config.LoadOptions) error{}
	if primaryRegion != "" {
		primaryOpts = append(primaryOpts, config.WithRegion(primaryRegion))
	}
	cfg, err := config.LoadDefaultConfig(ctx, primaryOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config for SES: %w", err)
	}
	if primaryRegion == "" {
		primaryRegion = cfg.Region
	}
	primaryClient := sesv2.NewFromConfig(cfg)

	var fallbackAPI sesEmailAPI
	if fallbackRegion != "" && fallbackRegion != primaryRegion {
		fbCfg, fbErr := config.LoadDefaultConfig(ctx, config.WithRegion(fallbackRegion))
		if fbErr != nil {
			log.Printf("[ses] Warning: failed to initialize fallback region %s: %v", fallbackRegion, fbErr)
		} else {
			fallbackAPI = sesv2.NewFromConfig(fbCfg)
			log.Printf("[ses] Initialized primary=%s fallback=%s report_email=%v", primaryRegion, fallbackRegion, reportEmail != "")
		}
	}

	return &SESProvider{
		client:         primaryClient,
		primaryAPI:     primaryClient,
		fallbackAPI:    fallbackAPI,
		primaryRegion:  primaryRegion,
		fallbackRegion: fallbackRegion,
		reportEmail:    reportEmail,
		defaultSender:  defaultSender,
		primaryTimeout: defaultPrimaryTimeout,
		alertTimeout:   defaultAlertTimeout,
		burstCooldown:  defaultBurstCooldown,
		nowFn:          time.Now,
	}, nil
}

func (p *SESProvider) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func (p *SESProvider) sendOnce(ctx context.Context, api sesEmailAPI, msg types.MessagePayload) error {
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

	_, err := api.SendEmail(ctx, input)
	return err
}

func nextUTCMidnight(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
}

func classifySESError(err error) sesErrorKind {
	if err == nil {
		return sesErrPermanent
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return sesErrUnexpected
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return sesErrUnexpected
	}

	msg := strings.ToLower(err.Error())

	// Daily quota exhausted -> shift to fallback for the rest of the UTC day
	if strings.Contains(msg, "daily message quota exceeded") ||
		strings.Contains(msg, "daily quota") ||
		strings.Contains(msg, "maximum sending quota") {
		return sesErrDailyQuota
	}

	// Permanent caller/payload errors -> never fail over
	if strings.Contains(msg, "messagerejected") ||
		strings.Contains(msg, "email address is not verified") ||
		strings.Contains(msg, "identity is not verified") ||
		strings.Contains(msg, "invalid email") ||
		strings.Contains(msg, "badrequestexception") ||
		strings.Contains(msg, "mailfromdomainnotverified") {
		return sesErrPermanent
	}

	// Per-second burst limit -> bypass straight to fallback without SQS lock
	if strings.Contains(msg, "maximum sending rate exceeded") ||
		strings.Contains(msg, "throttling") ||
		strings.Contains(msg, "toomanyrequests") ||
		strings.Contains(msg, "too many requests") ||
		strings.Contains(msg, "rate exceeded") ||
		strings.Contains(msg, "429") {
		return sesErrBurst
	}

	// Unexpected AWS / network / 5xx failures
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := strings.ToLower(apiErr.ErrorCode())
		switch {
		case strings.Contains(code, "limitexceeded"):
			return sesErrDailyQuota
		case strings.Contains(code, "throttling"), strings.Contains(code, "toomanyrequests"), strings.Contains(code, "requestlimit"):
			return sesErrBurst
		case strings.Contains(code, "messagerejected"), strings.Contains(code, "badrequest"), strings.Contains(code, "notfound"):
			return sesErrPermanent
		case strings.Contains(code, "internalfailure"), strings.Contains(code, "serviceunavailable"), strings.Contains(code, "servererror"):
			return sesErrUnexpected
		}
	}

	if strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "i/o timeout") ||
		strings.Contains(msg, "service unavailable") ||
		strings.Contains(msg, "internal error") ||
		strings.Contains(msg, "status code: 5") ||
		strings.Contains(msg, "timeout") {
		return sesErrUnexpected
	}

	return sesErrPermanent
}

func (p *SESProvider) shouldSkipPrimary(now time.Time) (bool, string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if now.Before(p.primaryDayPausedUntil) {
		return true, "day_paused"
	}
	if now.Before(p.primaryBurstCooldownUntil) {
		return true, "burst_cooldown"
	}
	return false, ""
}

func (p *SESProvider) setBurstCooldown(now time.Time) {
	dur := p.burstCooldown
	if dur <= 0 {
		dur = defaultBurstCooldown
	}
	p.mu.Lock()
	p.primaryBurstCooldownUntil = now.Add(dur)
	p.mu.Unlock()
}

func (p *SESProvider) setDayPause(now time.Time) {
	p.mu.Lock()
	p.primaryDayPausedUntil = nextUTCMidnight(now)
	p.mu.Unlock()
}

func (p *SESProvider) sendFailoverAlert(ctx context.Context, fallbackFrom, reason string, origErr error) {
	if p.fallbackAPI == nil || p.reportEmail == "" {
		return
	}

	now := p.now().UTC()
	alertKey := now.Format("2006-01-02") + "#" + reason

	p.mu.Lock()
	if p.lastAlertKey == alertKey {
		p.mu.Unlock()
		return
	}
	p.lastAlertKey = alertKey
	p.mu.Unlock()

	from := p.defaultSender
	if from == "" {
		from = fallbackFrom
	}
	if from == "" {
		return
	}

	errText := ""
	if origErr != nil {
		errText = origErr.Error()
		if len(errText) > 500 {
			errText = errText[:500] + "..."
		}
	}

	ist := time.FixedZone("IST", 5*3600+30*60)
	subject := fmt.Sprintf("[Paperplane Alert] SES failover: %s -> %s (%s)", p.primaryRegion, p.fallbackRegion, reason)
	body := fmt.Sprintf(
		"<p><strong>Paperplane SES failover triggered.</strong></p>"+
			"<ul>"+
			"<li><strong>Primary Region:</strong> %s (paused until %s)</li>"+
			"<li><strong>Fallback Region:</strong> %s</li>"+
			"<li><strong>Reason:</strong> %s</li>"+
			"<li><strong>Time (UTC):</strong> %s</li>"+
			"<li><strong>Time (IST):</strong> %s</li>"+
			"<li><strong>Error:</strong> <code>%s</code></li>"+
			"</ul>",
		p.primaryRegion,
		nextUTCMidnight(now).Format(time.RFC3339),
		p.fallbackRegion,
		reason,
		now.Format(time.RFC3339),
		now.In(ist).Format(time.RFC3339),
		errText,
	)

	timeout := p.alertTimeout
	if timeout <= 0 {
		timeout = defaultAlertTimeout
	}
	alertCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := p.sendOnce(alertCtx, p.fallbackAPI, types.MessagePayload{
		From:    from,
		To:      p.reportEmail,
		Subject: subject,
		Body:    body,
	}); err != nil {
		log.Printf("[ses] Warning: failed to send failover alert to %s via %s: %v", p.reportEmail, p.fallbackRegion, err)
		return
	}
	log.Printf("[ses] Failover alert sent to %s via %s (reason=%s)", p.reportEmail, p.fallbackRegion, reason)
}

func (p *SESProvider) SendEmail(ctx context.Context, msg types.MessagePayload) error {
	if msg.From == "" {
		return fmt.Errorf("missing 'from' sender email address in payload")
	}
	if msg.To == "" {
		return fmt.Errorf("missing 'to' recipient email address in payload")
	}

	primaryAPI := p.primaryAPI
	if primaryAPI == nil && p.client != nil {
		primaryAPI = p.client
	}
	if primaryAPI == nil {
		return fmt.Errorf("SES primary client not initialized")
	}

	now := p.now()
	if p.fallbackAPI != nil {
		if skip, reason := p.shouldSkipPrimary(now); skip {
			log.Printf("[ses] routing directly to fallback=%s (primary=%s reason=%s)", p.fallbackRegion, p.primaryRegion, reason)
			if err := p.sendOnce(ctx, p.fallbackAPI, msg); err != nil {
				return fmt.Errorf("SES SendEmail failed on fallback %s (%s): %w", p.fallbackRegion, reason, err)
			}
			return nil
		}
	}

	primaryCtx := ctx
	var cancel context.CancelFunc
	if p.fallbackAPI != nil && p.primaryTimeout > 0 {
		primaryCtx, cancel = context.WithTimeout(ctx, p.primaryTimeout)
		defer cancel()
	}

	err := p.sendOnce(primaryCtx, primaryAPI, msg)
	if err == nil {
		return nil
	}

	if p.fallbackAPI == nil {
		return fmt.Errorf("SES SendEmail failed: %w", err)
	}

	kind := classifySESError(err)
	switch kind {
	case sesErrBurst:
		p.setBurstCooldown(now)
		log.Printf("[ses] failover %s -> %s reason=burst_limit err=%v", p.primaryRegion, p.fallbackRegion, err)
		if fbErr := p.sendOnce(ctx, p.fallbackAPI, msg); fbErr != nil {
			return fmt.Errorf("SES SendEmail failed on primary %s (%v) and fallback %s: %w", p.primaryRegion, err, p.fallbackRegion, fbErr)
		}
		return nil

	case sesErrDailyQuota, sesErrUnexpected:
		reason := "unexpected_outage"
		if kind == sesErrDailyQuota {
			reason = "daily_quota_exceeded"
		}
		p.setDayPause(now)
		log.Printf("[ses] failover %s -> %s reason=%s err=%v", p.primaryRegion, p.fallbackRegion, reason, err)
		fbErr := p.sendOnce(ctx, p.fallbackAPI, msg)
		p.sendFailoverAlert(ctx, msg.From, reason, err)
		if fbErr != nil {
			return fmt.Errorf("SES SendEmail failed on primary %s (%v) and fallback %s: %w", p.primaryRegion, err, p.fallbackRegion, fbErr)
		}
		return nil

	default:
		return fmt.Errorf("SES SendEmail failed: %w", err)
	}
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
