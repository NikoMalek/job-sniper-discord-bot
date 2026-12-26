package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// AnthropicProvider calls the native Messages API. PDFs are sent as a base64
// document content block placed before the text (per platform.claude.com PDF
// guidance). Extended thinking is opt-in on this API: the request simply never
// carries a "thinking" field, so no reasoning tokens are generated.
type AnthropicProvider struct {
	name        string
	baseURL     string
	model       string
	apiKey      string
	supportsPDF bool
	extraBody   map[string]any
	client      *http.Client
}

// AnthropicConfig wires one anthropic alias.
type AnthropicConfig struct {
	Name        string
	BaseURL     string
	Model       string
	APIKey      string
	SupportsPDF bool
	ExtraBody   map[string]any
	Timeout     time.Duration
}

// NewAnthropic validates the minimum configuration and returns the adapter.
func NewAnthropic(cfg AnthropicConfig) (*AnthropicProvider, error) {
	name := strings.TrimSpace(cfg.Name)
	model := strings.TrimSpace(cfg.Model)
	if name == "" || model == "" {
		return nil, fmt.Errorf("anthropic %q: name and model are required", name)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultAnthropicBaseURL
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("anthropic %q: api key is required", name)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = requestTimeout
	}
	return &AnthropicProvider{
		name:        name,
		baseURL:     baseURL,
		model:       model,
		apiKey:      cfg.APIKey,
		supportsPDF: cfg.SupportsPDF,
		extraBody:   cfg.ExtraBody,
		client:      &http.Client{Timeout: timeout},
	}, nil
}

func (p *AnthropicProvider) Name() string      { return p.name }
func (p *AnthropicProvider) Kind() string      { return KindAnthropic }
func (p *AnthropicProvider) SupportsPDF() bool { return p.supportsPDF }

// Complete sends one Messages API call. The key travels in the x-api-key
// header only and never reaches logs or errors.
func (p *AnthropicProvider) Complete(ctx context.Context, req CompleteRequest) (CompleteResponse, error) {
	if err := ctx.Err(); err != nil {
		return CompleteResponse{}, err
	}
	if len(req.PDF) > 0 && !p.supportsPDF {
		return CompleteResponse{}, fmt.Errorf(
			"anthropic %q: PDF not enabled; set LLM_%s_SUPPORTS_PDF=true or use text extraction", p.name, envAliasKey(p.name))
	}

	payload, err := p.buildBody(req)
	if err != nil {
		return CompleteResponse{}, fmt.Errorf("anthropic %s: encode request: %w", p.name, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(payload))
	if err != nil {
		return CompleteResponse{}, fmt.Errorf("anthropic %s: build request: %w", p.name, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", p.apiKey)
	httpReq.Header.Set("anthropic-version", AnthropicVersion)

	httpResp, err := p.client.Do(httpReq)
	if err != nil {
		return CompleteResponse{}, p.wrapTransportError(ctx, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, httpResp.Body)
		_ = httpResp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, maxResponseBytes))
	if err != nil {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("read response: %w", err),
		}
	}
	if httpResp.StatusCode != http.StatusOK {
		return CompleteResponse{}, newProviderError(
			p.name, httpResp.StatusCode, string(raw), p.apiKey,
			parseRetryAfter(httpResp.Header.Get("Retry-After"), time.Now()))
	}
	return p.parseResponse(raw)
}

func (p *AnthropicProvider) buildBody(req CompleteRequest) ([]byte, error) {
	content := make([]map[string]any, 0, 2)
	if len(req.PDF) > 0 {
		content = append(content, map[string]any{
			"type": "document",
			"source": map[string]string{
				"type":       "base64",
				"media_type": "application/pdf",
				"data":       base64.StdEncoding.EncodeToString(req.PDF),
			},
		})
	}
	content = append(content, map[string]any{"type": "text", "text": req.User})

	body := map[string]any{
		"model":      p.model,
		"max_tokens": req.MaxOutTokens,
		"messages": []map[string]any{
			{"role": "user", "content": content},
		},
	}
	if req.System != "" {
		body["system"] = req.System
	}
	for key, value := range p.extraBody {
		body[key] = value
	}
	return json.Marshal(body)
}

// wrapTransportError mirrors the openai_compat classification: caller
// cancellation passes through, the provider client timeout becomes ErrTimeout.
func (p *AnthropicProvider) wrapTransportError(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) || (errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &ProviderError{Provider: p.name, Err: fmt.Errorf("%w: %v", ErrTimeout, err)}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &ProviderError{Provider: p.name, Err: fmt.Errorf("%w: %v", ErrTimeout, err)}
	}
	return &ProviderError{Provider: p.name, Err: fmt.Errorf("transport: %w", err)}
}

func (p *AnthropicProvider) parseResponse(raw []byte) (CompleteResponse, error) {
	var payload struct {
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens              int `json:"input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			OutputTokens             int `json:"output_tokens"`
		} `json:"usage"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("%w: decode response: %v", ErrBadOutput, err),
		}
	}
	var textBuilder strings.Builder
	for _, block := range payload.Content {
		if block.Type == "text" {
			textBuilder.WriteString(block.Text)
		}
	}
	text := textBuilder.String()
	if strings.TrimSpace(text) == "" {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("%w: no text blocks (stop_reason=%s)", ErrBadOutput, payload.StopReason),
		}
	}
	model := payload.Model
	if model == "" {
		model = p.model
	}
	return CompleteResponse{
		Text:           text,
		TokensIn:       payload.Usage.InputTokens,
		TokensCachedIn: payload.Usage.CacheReadInputTokens,
		TokensOut:      payload.Usage.OutputTokens,
		Model:          model,
	}, nil
}
