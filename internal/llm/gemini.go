package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// geminiProvider calls the Google Gemini generateContent endpoint. The API key
// is sent only in the x-goog-api-key header, never as a query parameter, so it
// cannot leak through URLs logged by proxies or error messages.
type geminiProvider struct {
	config     ProviderConfig
	httpClient *http.Client
	maxBody    int64
}

func newGeminiProvider(config ProviderConfig, httpClient *http.Client, maxBody int64) *geminiProvider {
	return &geminiProvider{config: config, httpClient: httpClient, maxBody: maxBody}
}

func (p *geminiProvider) ID() string        { return p.config.ID }
func (p *geminiProvider) Model() string     { return p.config.Model }
func (p *geminiProvider) SupportsPDF() bool { return p.config.SupportsPDF }

type geminiPart struct {
	Text string `json:"text"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiGenerationConfig struct {
	ResponseMIMEType string   `json:"responseMimeType,omitempty"`
	MaxOutputTokens  int      `json:"maxOutputTokens,omitempty"`
	Temperature      *float64 `json:"temperature,omitempty"`
}

type geminiGenerateRequest struct {
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiUsageMetadata struct {
	PromptTokenCount     int64 `json:"promptTokenCount"`
	CandidatesTokenCount int64 `json:"candidatesTokenCount"`
	TotalTokenCount      int64 `json:"totalTokenCount"`
}

type geminiGenerateResponse struct {
	Candidates []struct {
		Content struct {
			Parts []geminiPart `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	UsageMetadata *geminiUsageMetadata `json:"usageMetadata"`
}

// Complete sends one generateContent request and concatenates the candidate parts.
func (p *geminiProvider) Complete(ctx context.Context, req Request) (Response, error) {
	generate := geminiGenerateRequest{
		Contents: []geminiContent{{
			Role:  "user",
			Parts: []geminiPart{{Text: req.UserPrompt}},
		}},
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		generate.SystemInstruction = &geminiContent{
			Parts: []geminiPart{{Text: req.SystemPrompt}},
		}
	}
	if req.JSONMode || req.MaxTokens > 0 || req.Temperature > 0 {
		config := &geminiGenerationConfig{MaxOutputTokens: req.MaxTokens}
		if req.JSONMode {
			config.ResponseMIMEType = "application/json"
		}
		if req.Temperature > 0 {
			temperature := req.Temperature
			config.Temperature = &temperature
		}
		generate.GenerationConfig = config
	}

	body, err := json.Marshal(generate)
	if err != nil {
		return Response{}, p.failure(0, "", fmt.Errorf("marshal request: %w", err), 0)
	}

	headers := make(map[string]string, 1)
	if p.config.APIKey != "" {
		// Header, not query parameter: keeps the key out of any logged URL.
		headers["x-goog-api-key"] = p.config.APIKey
	}

	endpoint := strings.TrimRight(p.config.BaseURL, "/") +
		"/v1beta/models/" + p.config.Model + ":generateContent"
	raw, err := doPost(ctx, p.httpClient, endpoint, headers, body, p.maxBody)
	if err != nil {
		return Response{}, wrapTransportFailure(p.config.ID, p.config.Model, err)
	}
	if raw.status < 200 || raw.status > 299 {
		return Response{}, p.failure(raw.status, string(raw.body), nil, parseRetryAfterSeconds(raw.header))
	}

	var parsed geminiGenerateResponse
	if err := json.Unmarshal(raw.body, &parsed); err != nil {
		return Response{}, p.failure(raw.status, string(raw.body), invalidResponseCause(err), 0)
	}
	var text strings.Builder
	for _, candidate := range parsed.Candidates {
		for _, part := range candidate.Content.Parts {
			text.WriteString(part.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return Response{}, p.failure(raw.status, string(raw.body), invalidResponseCause(nil), 0)
	}
	usage := TokenUsage{}
	if metadata := parsed.UsageMetadata; metadata != nil &&
		metadata.PromptTokenCount >= 0 && metadata.CandidatesTokenCount >= 0 &&
		metadata.TotalTokenCount >= 0 {
		total := metadata.TotalTokenCount
		if total == 0 {
			total = metadata.PromptTokenCount + metadata.CandidatesTokenCount
		}
		usage = TokenUsage{
			PromptTokens:     metadata.PromptTokenCount,
			CompletionTokens: metadata.CandidatesTokenCount,
			TotalTokens:      total,
			Reported:         true,
		}
	}
	return Response{
		Text:     text.String(),
		Provider: p.config.ID,
		Model:    p.config.Model,
		Usage:    usage,
	}, nil
}

func (p *geminiProvider) failure(status int, body string, cause error, retryAfter time.Duration) error {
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
