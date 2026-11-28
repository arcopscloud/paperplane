package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"paperplane/pkg/types"
)

type WhatsAppProvider struct {
	accessToken   string
	phoneNumberID string
	httpClient    *http.Client
}

func NewWhatsAppProvider() *WhatsAppProvider {
	return &WhatsAppProvider{
		accessToken:   os.Getenv("META_WHATSAPP_TOKEN"),
		phoneNumberID: os.Getenv("META_PHONE_NUMBER_ID"),
		httpClient:    &http.Client{},
	}
}

type metaComponent struct {
	Type       string               `json:"type"`
	SubType    string               `json:"sub_type,omitempty"`
	Index      string               `json:"index,omitempty"`
	Parameters []metaComponentParam `json:"parameters"`
}

type metaComponentParam struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type metaPayload struct {
	MessagingProduct string `json:"messaging_product"`
	To               string `json:"to"`
	Type             string `json:"type"`
	Template         struct {
		Name     string `json:"name"`
		Language struct {
			Code string `json:"code"`
		} `json:"language"`
		Components []metaComponent `json:"components,omitempty"`
	} `json:"template"`
}

func (p *WhatsAppProvider) SendWhatsApp(ctx context.Context, msg types.MessagePayload) error {
	if p.accessToken == "" || p.phoneNumberID == "" {
		return fmt.Errorf("missing META_WHATSAPP_TOKEN or META_PHONE_NUMBER_ID env vars")
	}

	// Meta Cloud API requires E.164 phone numbers with digits only (no '+' or spaces)
	cleanTo := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, msg.To)

	if cleanTo == "" {
		return fmt.Errorf("invalid recipient phone number: %s", msg.To)
	}

	templateName := msg.TemplateName
	if templateName == "" {
		templateName = os.Getenv("WHATSAPP_TEMPLATE_NAME")
	}
	if templateName == "" {
		templateName = "self"
	}

	payload := metaPayload{
		MessagingProduct: "whatsapp",
		To:               cleanTo,
		Type:             "template",
	}
	payload.Template.Name = templateName
	payload.Template.Language.Code = "en_US"

	if len(msg.Parameters) > 0 {
		var bodyParams []metaComponentParam
		if templateName == "self" {
			// Template "self" has only 1 body parameter: *{{1}}* is your verification code.
			bodyParams = []metaComponentParam{
				{
					Type: "text",
					Text: msg.Parameters[0],
				},
			}
		} else {
			bodyParams = make([]metaComponentParam, len(msg.Parameters))
			for i, param := range msg.Parameters {
				bodyParams[i] = metaComponentParam{
					Type: "text",
					Text: param,
				}
			}
		}

		components := []metaComponent{
			{
				Type:       "body",
				Parameters: bodyParams,
			},
		}

		// For Authentication templates with a Copy Code button (e.g. "self", "paperplane"),
		// Meta Cloud API requires the OTP code passed into the button component (sub_type: url, index: 0).
		if (templateName == "self" || templateName == "paperplane") && len(msg.Parameters) > 0 {
			otpCode := msg.Parameters[0]
			components = append(components, metaComponent{
				Type:    "button",
				SubType: "url",
				Index:   "0",
				Parameters: []metaComponentParam{
					{
						Type: "text",
						Text: otpCode,
					},
				},
			})
		}

		payload.Template.Components = components
	}

	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal whatsapp payload: %w", err)
	}

	apiVersion := os.Getenv("META_API_VERSION")
	if apiVersion == "" {
		apiVersion = "v25.0"
	}
	url := fmt.Sprintf("https://graph.facebook.com/%s/%s/messages", apiVersion, p.phoneNumberID)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(jsonBytes))
	if err != nil {
		return fmt.Errorf("failed to create http request for whatsapp: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.accessToken)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("whatsapp HTTP call failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("meta whatsapp API error (%d): %s", resp.StatusCode, string(bodyBytes))
	}

	return nil
}
