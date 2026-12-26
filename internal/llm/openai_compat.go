package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// OpenAICompatProvider talks to any OpenAI-compatible /chat/completions
// endpoint: Mistral, Cerebras, DeepSeek, OpenAI and BYOK custom endpoints.
// Streaming is always off, JSON mode uses response_format when requested, and
// reasoning/thinking parameters are only sent when the alias configuration
// says so (providers disagree on the field name; extraBody covers the rest).
type OpenAICompatProvider struct {
	name            string
	baseURL         string
	model           string
	apiKey          string
	supportsPDF     bool
	disableThinking bool
	extraBody       map[string]any
	maxContext      int
	client          *http.Client
}

// OpenAICompatConfig wires one openai_compat alias.
type OpenAICompatConfig struct {
	Name            string
	BaseURL         string
	Model           string
	APIKey          string
	SupportsPDF     bool
	DisableThinking bool
	ExtraBody       map[string]any
	MaxContext      int
	Timeout         time.Duration
}

// NewOpenAICompat validates the minimum configuration and returns the adapter.
func NewOpenAICompat(cfg OpenAICompatConfig) (*OpenAICompatProvider, error) {
	name := strings.TrimSpace(cfg.Name)
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	model := strings.TrimSpace(cfg.Model)
	if name == "" || baseURL == "" || model == "" {
		return nil, fmt.Errorf("openai_compat %q: name, base url and model are required", name)
	}
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("openai_compat %q: api key is required", name)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = requestTimeout
	}
	return &OpenAICompatProvider{
		name:            name,
		baseURL:         baseURL,
		model:           model,
		apiKey:          cfg.APIKey,
		supportsPDF:     cfg.SupportsPDF,
		disableThinking: cfg.DisableThinking,
		extraBody:       cfg.ExtraBody,
		maxContext:      cfg.MaxContext,
		client:          &http.Client{Timeout: timeout},
	}, nil
}

func (p *OpenAICompatProvider) Name() string      { return p.name }
func (p *OpenAICompatProvider) Kind() string      { return KindOpenAICompat }
func (p *OpenAICompatProvider) SupportsPDF() bool { return p.supportsPDF }

// Complete sends one non-streaming chat completion. The API key travels only
// in the Authorization header; it is never logged, never embedded in errors
// and never echoed in body snippets.
func (p *OpenAICompatProvider) Complete(ctx context.Context, req CompleteRequest) (CompleteResponse, error) {
	if err := ctx.Err(); err != nil {
		return CompleteResponse{}, err
	}
	if len(req.PDF) > 0 {
		// No OpenAI-compatible PDF route has been implemented and validated
		// here; offering PDFs through this adapter would silently drop the
		// document. Configure gemini/anthropic aliases for the CV chain.
		return CompleteResponse{}, fmt.Errorf(
			"openai_compat %q: no validated PDF support; disable LLM_%s_SUPPORTS_PDF or use text extraction", p.name, envAliasKey(p.name))
	}

	body := p.buildBody(req)
	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	if err := encoder.Encode(body); err != nil {
		return CompleteResponse{}, fmt.Errorf("openai_compat %s: encode request: %w", p.name, err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", buffer)
	if err != nil {
		return CompleteResponse{}, fmt.Errorf("openai_compat %s: build request: %w", p.name, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)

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

// buildBody assembles the request payload: fixed defaults first, then the
// optional thinking switch, then the user's extra body (which always wins).
func (p *OpenAICompatProvider) buildBody(req CompleteRequest) map[string]any {
	messages := make([]map[string]string, 0, 2)
	if req.System != "" {
		messages = append(messages, map[string]string{"role": "system", "content": req.System})
	}
	messages = append(messages, map[string]string{"role": "user", "content": req.User})

	body := map[string]any{
		"model":    p.model,
		"messages": messages,
		"stream":   false,
	}
	if req.MaxOutTokens > 0 {
		body["max_tokens"] = req.MaxOutTokens
	}
	if req.JSONMode {
		body["response_format"] = map[string]string{"type": "json_object"}
	}
	if p.disableThinking {
		// DeepSeek (OpenAI format, verified 2026-12): thinking mode is enabled
		// by default and switched off with {"thinking":{"type":"disabled"}}.
		// TODO(verificar): other OpenAI-compatible vendors use different
		// fields (e.g. Qwen enable_thinking); prefer ExtraBody for them.
		body["thinking"] = map[string]string{"type": "disabled"}
	}
	for key, value := range p.extraBody {
		body[key] = value
	}
	return body
}

// wrapTransportError classifies transport failures. Caller-driven
// cancellation (Canceled or the caller's own deadline) is returned bare so the
// chain can abort; the per-provider client timeout becomes ErrTimeout.
func (p *OpenAICompatProvider) wrapTransportError(ctx context.Context, err error) error {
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

func (p *OpenAICompatProvider) parseResponse(raw []byte) (CompleteResponse, error) {
	var payload struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("%w: decode response: %v", ErrBadOutput, err),
		}
	}
	if len(payload.Choices) == 0 {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("%w: response has no choices", ErrBadOutput),
		}
	}
	text := payload.Choices[0].Message.Content
	if strings.TrimSpace(text) == "" {
		return CompleteResponse{}, &ProviderError{
			Provider: p.name,
			Err:      fmt.Errorf("%w: empty content (finish_reason=%s)", ErrBadOutput, payload.Choices[0].FinishReason),
		}
	}
	cached := 0
	if payload.Usage.PromptTokensDetails != nil {
		cached = payload.Usage.PromptTokensDetails.CachedTokens
	}
	if cached == 0 {
		cached = payload.Usage.PromptCacheHitTokens
	}
	model := payload.Model
	if model == "" {
		model = p.model
	}
	return CompleteResponse{
		Text:           text,
		TokensIn:       payload.Usage.PromptTokens,
		TokensCachedIn: cached,
		TokensOut:      payload.Usage.CompletionTokens,
		Model:          model,
	}, nil
}

// envAliasKey renders an alias as the uppercased prefix used in env vars.
func envAliasKey(alias string) string {
	return strings.ToUpper(alias)
}
