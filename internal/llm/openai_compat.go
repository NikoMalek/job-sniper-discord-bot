package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// openAICompatProvider calls any OpenAI-compatible /chat/completions endpoint.
type openAICompatProvider struct {
	config     ProviderConfig
	httpClient *http.Client
	maxBody    int64
}

func newOpenAICompatProvider(config ProviderConfig, httpClient *http.Client, maxBody int64) *openAICompatProvider {
	return &openAICompatProvider{config: config, httpClient: httpClient, maxBody: maxBody}
}

func (p *openAICompatProvider) ID() string        { return p.config.ID }
func (p *openAICompatProvider) Model() string     { return p.config.Model }
func (p *openAICompatProvider) SupportsPDF() bool { return p.config.SupportsPDF }

type openAIChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIResponseType struct {
	Type string `json:"type"`
}

type openAIChatRequest struct {
	Model          string              `json:"model"`
	Messages       []openAIChatMessage `json:"messages"`
	MaxTokens      int                 `json:"max_tokens,omitempty"`
	Temperature    *float64            `json:"temperature,omitempty"`
	ResponseFormat *openAIResponseType `json:"response_format,omitempty"`
}

type openAIChatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

// Complete sends one chat completion request and extracts the first choice.
func (p *openAICompatProvider) Complete(ctx context.Context, req Request) (Response, error) {
	messages := make([]openAIChatMessage, 0, 2)
	if strings.TrimSpace(req.SystemPrompt) != "" {
		messages = append(messages, openAIChatMessage{Role: "system", Content: req.SystemPrompt})
	}
	messages = append(messages, openAIChatMessage{Role: "user", Content: req.UserPrompt})

	payload := openAIChatRequest{
		Model:     p.config.Model,
		Messages:  messages,
		MaxTokens: req.MaxTokens,
	}
	if req.Temperature > 0 {
		temperature := req.Temperature
		payload.Temperature = &temperature
	}
	if req.JSONMode {
		payload.ResponseFormat = &openAIResponseType{Type: "json_object"}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, p.failure(0, "", fmt.Errorf("marshal request: %w", err), 0)
	}

	headers := make(map[string]string, 1)
	if p.config.APIKey != "" {
		// The key travels only in the Authorization header, never in a URL.
		headers["Authorization"] = "Bearer " + p.config.APIKey
	}

	endpoint := strings.TrimRight(p.config.BaseURL, "/") + "/chat/completions"
	raw, err := doPost(ctx, p.httpClient, endpoint, headers, body, p.maxBody)
	if err != nil {
		return Response{}, wrapTransportFailure(p.config.ID, p.config.Model, err)
	}
	if raw.status < 200 || raw.status > 299 {
		return Response{}, p.failure(raw.status, string(raw.body), nil, parseRetryAfterSeconds(raw.header))
	}

	var parsed openAIChatResponse
	if err := json.Unmarshal(raw.body, &parsed); err != nil {
		return Response{}, p.failure(raw.status, string(raw.body), invalidResponseCause(err), 0)
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return Response{}, p.failure(raw.status, string(raw.body), invalidResponseCause(nil), 0)
	}
	return Response{
		Text:     parsed.Choices[0].Message.Content,
		Provider: p.config.ID,
		Model:    p.config.Model,
	}, nil
}

func (p *openAICompatProvider) failure(status int, body string, cause error, retryAfter time.Duration) error {
	retryable, dailyQuota := classifyStatus(status, body)
	return &ProviderError{
		Provider:   p.config.ID,
		Model:      p.config.Model,
		Status:     status,
		Body:       truncateRunes(strings.TrimSpace(body), errorBodySnippet),
		Retryable:  retryable,
		DailyQuota: dailyQuota,
		RetryAfter: retryAfter,
		Err:        cause,
	}
}

func invalidResponseCause(err error) error {
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidResponse, err)
	}
	return fmt.Errorf("%w: response has no completion text", ErrInvalidResponse)
}
