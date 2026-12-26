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

// GeminiProvider calls the native generateContent API. PDFs travel inline as
// base64 parts (mime application/pdf, verified in the generateContent
// reference). Thinking is disabled per configuration: gemini-2.5 models take
// thinkingBudget 0, Gemini 3 models take thinkingLevel (Google recommends
// thinking_level there; budget 0 errors out on them).
type GeminiProvider struct {
	name           string
	baseURL        string
	model          string
	apiKey         string
	supportsPDF    bool
	serviceTier    string // "" | "flex" | "standard" | "priority"
	thinkingBudget *int   // gemini-2.5 style: 0 disables thinking
	thinkingLevel  string // gemini-3 style: "minimal" is near-off
	extraBody      map[string]any
	client         *http.Client
}

// GeminiConfig wires one gemini alias.
type GeminiConfig struct {
	Name           string
	BaseURL        string
	Model          string
	APIKey         string
	SupportsPDF    bool
	ServiceTier    string
	ThinkingBudget *int
	ThinkingLevel  string
	ExtraBody      map[string]any
	Timeout        time.Duration
}

// NewGemini validates the minimum configuration and returns the adapter.
func NewGemini(cfg GeminiConfig) (*GeminiProvider, error) {
	name := strings.TrimSpace(cfg.Name)
	model := strings.TrimSpace(cfg.Model)
	if name == "" || model == "" {
		return nil, fmt.Errorf("gemini %q: name and model are required", name)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultGeminiBaseURL
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("gemini %q: api key is required", name)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = requestTimeout
	}
	return &GeminiProvider{
		name:           name,
		baseURL:        baseURL,
		model:          model,
		apiKey:         cfg.APIKey,
		supportsPDF:    cfg.SupportsPDF,
		serviceTier:    strings.TrimSpace(cfg.ServiceTier),
		thinkingBudget: cfg.ThinkingBudget,
		thinkingLevel:  strings.TrimSpace(cfg.ThinkingLevel),
		extraBody:      cfg.ExtraBody,
		client:         &http.Client{Timeout: timeout},
	}, nil
}

func (p *GeminiProvider) Name() string      { return p.name }
func (p *GeminiProvider) Kind() string      { return KindGemini }
func (p *GeminiProvider) SupportsPDF() bool { return p.supportsPDF }

// Complete sends one generateContent call. The key goes in the x-goog-api-key
// header only; it is never logged and never part of an error.
func (p *GeminiProvider) Complete(ctx context.Context, req CompleteRequest) (CompleteResponse, error) {
	if err := ctx.Err(); err != nil {
		return CompleteResponse{}, err
	}
	if len(req.PDF) > 0 && !p.supportsPDF {
		return CompleteResponse{}, fmt.Errorf(
			"gemini %q: PDF not enabled; set LLM_%s_SUPPORTS_PDF=true or use text extraction", p.name, envAliasKey(p.name))
	}

	endpoint := fmt.Sprintf("%s/v1beta/models/%s:generateContent", p.baseURL, p.model)
	payload, err := p.buildBody(req)
	if err != nil {
		return CompleteResponse{}, fmt.Errorf("gemini %s: encode request: %w", p.name, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return CompleteResponse{}, fmt.Errorf("gemini %s: build request: %w", p.name, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", p.apiKey)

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

func (p *GeminiProvider) buildBody(req CompleteRequest) ([]byte, error) {
	userParts := []map[string]any{{"text": req.User}}
	if len(req.PDF) > 0 {
		userParts = append([]map[string]any{{
			"inlineData": map[string]string{
				"mimeType": "application/pdf",
				"data":     base64.StdEncoding.EncodeToString(req.PDF),
			},
		}}, userParts...)
	}

	contents := []map[string]any{{"role": "user", "parts": userParts}}
	body := map[string]any{
		"contents": contents,
		"generationConfig": map[string]any{
			"maxOutputTokens": req.MaxOutTokens,
		},
	}
	if req.System != "" {
		body["systemInstruction"] = map[string]any{
			"parts": []map[string]string{{"text": req.System}},
		}
	}
	if req.JSONMode {
		body["generationConfig"].(map[string]any)["responseMimeType"] = "application/json"
	}

	// TODO(verificar): Google documents the Flex tier as service_tier (50%
	// discount, sheddable, 503/429 under congestion); the generateContent
	// reference only shows serviceTier as an output field, so the request-side
	// placement is configurable here and must be re-checked before relying on
	// it for billing-sensitive workloads.
	if p.serviceTier != "" {
		body["serviceTier"] = p.serviceTier
	}

	thinking := map[string]any{}
	if p.thinkingBudget != nil {
		thinking["thinkingBudget"] = *p.thinkingBudget
	}
	if p.thinkingLevel != "" {
		thinking["thinkingLevel"] = p.thinkingLevel
	}
	if len(thinking) > 0 {
		body["generationConfig"].(map[string]any)["thinkingConfig"] = thinking
	}
	for key, value := range p.extraBody {
		body[key] = value
	}
	return json.Marshal(body)
}

// wrapTransportError mirrors the openai_compat classification: caller
// cancellation passes through, the provider client timeout becomes ErrTimeout.
func (p *GeminiProvider) wrapTransportError(ctx context.Context, err error) error {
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

func (p *GeminiProvider) parseResponse(raw []byte) (CompleteResponse, error) {
	var payload struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount        int `json:"promptTokenCount"`
			CachedContentTokenCount int `json:"cachedContentTokenCount"`
			CandidatesTokenCount    int `json:"candidatesTokenCount"`
			ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("%w: decode response: %v", ErrBadOutput, err),
		}
	}
	if len(payload.Candidates) == 0 {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("%w: response has no candidates", ErrBadOutput),
		}
	}
	var textBuilder strings.Builder
	for _, part := range payload.Candidates[0].Content.Parts {
		textBuilder.WriteString(part.Text)
	}
	text := textBuilder.String()
	if strings.TrimSpace(text) == "" {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("%w: empty candidate text (finishReason=%s)", ErrBadOutput, payload.Candidates[0].FinishReason),
		}
	}
	return CompleteResponse{
		Text:           text,
		TokensIn:       payload.UsageMetadata.PromptTokenCount,
		TokensCachedIn: payload.UsageMetadata.CachedContentTokenCount,
		TokensOut:      payload.UsageMetadata.CandidatesTokenCount,
		Model:          p.model,
	}, nil
}
