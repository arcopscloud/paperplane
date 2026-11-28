package types

import "time"

// DeliveryMode specifies the provider channel
type DeliveryMode string

const (
	ModeEmail    DeliveryMode = "email"
	ModeSMS      DeliveryMode = "sms"
	ModeWhatsApp DeliveryMode = "whatsapp"
)

// MessagePayload represents the standardized message enqueued in SQS
type MessagePayload struct {
	ID            string       `json:"id"`
	TenantID      string       `json:"tenant_id,omitempty"`
	Mode          DeliveryMode `json:"mode"`
	To            string       `json:"to"`
	From          string       `json:"from,omitempty"`
	Subject       string       `json:"subject,omitempty"`
	Body          string       `json:"body,omitempty"`
	TemplateName  string       `json:"template_name,omitempty"`
	Parameters    []string     `json:"parameters,omitempty"`
	DLTTemplateID string       `json:"dlt_template_id,omitempty"`
	LogDate       string       `json:"log_date,omitempty"`
	LogSK         string       `json:"log_sk,omitempty"`
	CreatedAt     time.Time    `json:"created_at"`
}

// OTPSendRequest represents request for managed OTP generation
type OTPSendRequest struct {
	TenantID      string       `json:"tenant_id,omitempty"` // Optional: multi-tenant identifier (falls back to X-Tenant-ID header)
	Channel       DeliveryMode `json:"channel,omitempty"`   // optional: defaults to email for '@', whatsapp for mobile; specify "sms" only when using SMS
	From          string       `json:"from,omitempty"`
	To            string       `json:"to"`
	MobileNumber  string       `json:"mobile_number,omitempty"`
	Phone         string       `json:"phone,omitempty"`
	Email         string       `json:"email,omitempty"`
	Code          string       `json:"code,omitempty"` // optional: if provided, uses caller's custom code; if omitted, auto-generates 6-digit code
	OTP           string       `json:"otp,omitempty"`
	ExpirySeconds int          `json:"expiry_seconds,omitempty"` // default 300s (5m)
	Subject       string       `json:"subject,omitempty"`
	AppName       string       `json:"app_name,omitempty"`
	TemplateName  string       `json:"template_name,omitempty"`
}

// OTPVerifyRequest represents request for OTP verification
type OTPVerifyRequest struct {
	TenantID string `json:"tenant_id,omitempty"` // Optional: multi-tenant identifier (falls back to X-Tenant-ID header)
	To       string `json:"to"`
	OTP      string `json:"otp"`
	Token    string `json:"token,omitempty"`
}
