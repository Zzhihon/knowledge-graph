package ask

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

const (
	ProviderAnthropic = "anthropic"
	ProviderOpenAI    = "openai"

	DefaultMaxTokens        = 8192
	DefaultMaxContinuations = 5
	ContinuationPrompt      = "请继续。"

	anthropicAPIVersion = "2023-06-01"
	defaultAnthropicURL = "https://api.anthropic.com"
	defaultOpenAIURL    = "https://api.openai.com"
)

// Message is one chat turn sent to Anthropic or OpenAI streaming endpoints.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// LLMConfig configures the streaming LLM client.
type LLMConfig struct {
	BaseURL          string
	Model            string
	APIKey           string
	Provider         string // "anthropic" | "openai" (auto-detected when empty)
	MaxTokens        int
	MaxContinuations int
	HTTPClient       *http.Client
}

// IsLoopbackBaseURL reports whether rawURL targets a local loopback host
// (`127.0.0.1`, `localhost`, `::1`).
func IsLoopbackBaseURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// IsOpenAIModel reports whether model should use OpenAI-compatible Chat Completions.
func IsOpenAIModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(m, "gpt-") ||
		strings.HasPrefix(m, "o1") ||
		strings.HasPrefix(m, "o3") ||
		strings.HasPrefix(m, "o4")
}

// NewTransportForBaseURL returns an *http.Transport that explicitly sets
// Proxy: nil for loopback URLs (bypassing HTTP_PROXY/HTTPS_PROXY without ever
// mutating os.Environ) and http.ProxyFromEnvironment for external hosts.
func NewTransportForBaseURL(rawURL string) *http.Transport {
	proxyFn := http.ProxyFromEnvironment
	if IsLoopbackBaseURL(rawURL) {
		proxyFn = nil
	}
	return &http.Transport{
		Proxy: proxyFn,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: 180 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
}

// ResolveLLMConfig extracts the LLM endpoint and credentials for `kg ask` from config.yaml
// (`agent.ask` takes priority, matching agents/api_client.py::get_ask_client).
func ResolveLLMConfig(cfg *core.ProjectConfig, fallbackKeyIndex int) (LLMConfig, error) {
	if cfg == nil {
		return LLMConfig{}, errors.New("project config is nil")
	}
	if cfg.Agent.Ask != nil {
		key := strings.TrimSpace(cfg.Agent.Ask.Key)
		if key == "" {
			key = "local"
		}
		return LLMConfig{
			BaseURL:   strings.TrimSpace(cfg.Agent.Ask.BaseURL),
			Model:     strings.TrimSpace(cfg.Agent.Ask.Model),
			APIKey:    key,
			MaxTokens: DefaultMaxTokens,
		}, nil
	}
	if fallbackKeyIndex >= 0 && fallbackKeyIndex < len(cfg.Agent.APIKeys) {
		kc := cfg.Agent.APIKeys[fallbackKeyIndex]
		return LLMConfig{
			BaseURL:   strings.TrimSpace(cfg.Agent.BaseURL),
			Model:     strings.TrimSpace(kc.Model),
			APIKey:    strings.TrimSpace(kc.Key),
			MaxTokens: DefaultMaxTokens,
		}, nil
	}
	for _, kc := range cfg.Agent.APIKeys {
		if kc.Weight > 0 {
			return LLMConfig{
				BaseURL:   strings.TrimSpace(cfg.Agent.BaseURL),
				Model:     strings.TrimSpace(kc.Model),
				APIKey:    strings.TrimSpace(kc.Key),
				MaxTokens: DefaultMaxTokens,
			}, nil
		}
	}
	model := strings.TrimSpace(cfg.Agent.Model)
	if model == "" {
		model = "claude-sonnet-4-20250514"
	}
	key := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	if IsOpenAIModel(model) {
		if k := strings.TrimSpace(os.Getenv("OPENAI_API_KEY")); k != "" {
			key = k
		}
	}
	return LLMConfig{
		BaseURL:   strings.TrimSpace(cfg.Agent.BaseURL),
		Model:     model,
		APIKey:    key,
		MaxTokens: DefaultMaxTokens,
	}, nil
}

// StreamClient streams answers from Anthropic Messages API or OpenAI-compatible Chat Completions.
type StreamClient struct {
	cfg       LLMConfig
	provider  string
	baseURL   string
	client    *http.Client
	transport *http.Transport
}

// NewStreamClient creates a thread-safe SSE streaming LLM client with loopback proxy bypass.
func NewStreamClient(cfg LLMConfig) *StreamClient {
	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		if strings.HasSuffix(strings.TrimRight(cfg.BaseURL, "/"), "/chat/completions") || IsOpenAIModel(cfg.Model) {
			provider = ProviderOpenAI
		} else {
			provider = ProviderAnthropic
		}
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		if provider == ProviderOpenAI {
			baseURL = defaultOpenAIURL
		} else {
			baseURL = defaultAnthropicURL
		}
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = DefaultMaxTokens
	}
	if cfg.MaxContinuations <= 0 {
		cfg.MaxContinuations = DefaultMaxContinuations
	}

	var transport *http.Transport
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		transport = NewTransportForBaseURL(baseURL)
		httpClient = &http.Client{
			Transport: transport,
			// No total Client.Timeout so long streaming responses are governed by context + ResponseHeaderTimeout.
		}
	} else if tr, ok := httpClient.Transport.(*http.Transport); ok {
		transport = tr
	}

	return &StreamClient{
		cfg:       cfg,
		provider:  provider,
		baseURL:   baseURL,
		client:    httpClient,
		transport: transport,
	}
}

// Provider returns the resolved provider ("anthropic" or "openai").
func (c *StreamClient) Provider() string { return c.provider }

// BaseURL returns the resolved API base URL.
func (c *StreamClient) BaseURL() string { return c.baseURL }

// Model returns the configured model name.
func (c *StreamClient) Model() string { return c.cfg.Model }

// Transport returns the underlying *http.Transport (nil if custom RoundTripper).
func (c *StreamClient) Transport() *http.Transport { return c.transport }

// StreamWithContinuation streams an answer and automatically continues on max_tokens / length.
func (c *StreamClient) StreamWithContinuation(
	ctx context.Context,
	systemPrompt string,
	userContent string,
	onToken func(string) error,
) (string, error) {
	messages := []Message{{Role: "user", Content: userContent}}
	var full strings.Builder
	continuations := 0

	for {
		stopReason, chunk, err := c.StreamOnce(ctx, systemPrompt, messages, onToken)
		if err != nil {
			return full.String(), err
		}
		full.WriteString(chunk)

		truncated := stopReason == "max_tokens" || stopReason == "length"
		if !truncated || continuations >= c.cfg.MaxContinuations {
			break
		}
		continuations++
		messages = []Message{
			{Role: "user", Content: userContent},
			{Role: "assistant", Content: full.String()},
			{Role: "user", Content: ContinuationPrompt},
		}
	}
	return full.String(), nil
}

// StreamOnce executes a single streaming turn against Anthropic or OpenAI.
func (c *StreamClient) StreamOnce(
	ctx context.Context,
	systemPrompt string,
	messages []Message,
	onToken func(string) error,
) (stopReason string, text string, err error) {
	if c.provider == ProviderOpenAI {
		return c.streamOpenAI(ctx, systemPrompt, messages, onToken)
	}
	return c.streamAnthropic(ctx, systemPrompt, messages, onToken)
}

func anthropicEndpoint(baseURL string) string {
	b := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(b, "/v1/messages") {
		return b
	}
	if strings.HasSuffix(b, "/v1") {
		return b + "/messages"
	}
	return b + "/v1/messages"
}

func openAIEndpoint(baseURL string) string {
	b := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(b, "/chat/completions") {
		return b
	}
	if strings.HasSuffix(b, "/v1") {
		return b + "/chat/completions"
	}
	return b + "/v1/chat/completions"
}

func (c *StreamClient) streamAnthropic(
	ctx context.Context,
	systemPrompt string,
	messages []Message,
	onToken func(string) error,
) (string, string, error) {
	bodyMap := map[string]any{
		"model":       c.cfg.Model,
		"max_tokens":  c.cfg.MaxTokens,
		"temperature": 0,
		"stream":      true,
		"messages":    messages,
	}
	if strings.TrimSpace(systemPrompt) != "" {
		bodyMap["system"] = systemPrompt
	}
	rawReq, err := json.Marshal(bodyMap)
	if err != nil {
		return "", "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, anthropicEndpoint(c.baseURL), bytes.NewReader(rawReq))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("anthropic-version", anthropicAPIVersion)
	if c.cfg.APIKey != "" {
		req.Header.Set("x-api-key", c.cfg.APIKey)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("anthropic stream request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", "", fmt.Errorf("anthropic API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var (
		full       strings.Builder
		stopReason = "end_turn"
	)

	err = consumeSSE(resp.Body, func(eventName, data string) error {
		if data == "" || data == "[DONE]" {
			return nil
		}
		var payload struct {
			Type  string `json:"type"`
			Delta struct {
				Type       string `json:"type"`
				Text       string `json:"text"`
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if jsonErr := json.Unmarshal([]byte(data), &payload); jsonErr != nil {
			return nil
		}
		evType := payload.Type
		if evType == "" {
			evType = eventName
		}
		switch evType {
		case "content_block_delta":
			if payload.Delta.Type == "text_delta" && payload.Delta.Text != "" {
				full.WriteString(payload.Delta.Text)
				if onToken != nil {
					if cbErr := onToken(payload.Delta.Text); cbErr != nil {
						return cbErr
					}
				}
			}
		case "message_delta":
			if payload.Delta.StopReason != "" {
				stopReason = payload.Delta.StopReason
			}
		case "error":
			msg := "anthropic stream error"
			if payload.Error != nil && payload.Error.Message != "" {
				msg = payload.Error.Message
			}
			return errors.New(msg)
		}
		return nil
	})
	return stopReason, full.String(), err
}

func (c *StreamClient) streamOpenAI(
	ctx context.Context,
	systemPrompt string,
	messages []Message,
	onToken func(string) error,
) (string, string, error) {
	allMsgs := make([]Message, 0, len(messages)+1)
	if strings.TrimSpace(systemPrompt) != "" {
		allMsgs = append(allMsgs, Message{Role: "system", Content: systemPrompt})
	}
	allMsgs = append(allMsgs, messages...)

	bodyMap := map[string]any{
		"model":       c.cfg.Model,
		"max_tokens":  c.cfg.MaxTokens,
		"temperature": 0,
		"stream":      true,
		"messages":    allMsgs,
	}
	rawReq, err := json.Marshal(bodyMap)
	if err != nil {
		return "", "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, openAIEndpoint(c.baseURL), bytes.NewReader(rawReq))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("openai stream request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", "", fmt.Errorf("openai API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}

	var (
		full         strings.Builder
		finishReason = "stop"
	)

	err = consumeSSE(resp.Body, func(_ string, data string) error {
		if data == "" || data == "[DONE]" {
			return nil
		}
		var payload struct {
			Type    string `json:"type"`
			Delta   string `json:"delta"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if jsonErr := json.Unmarshal([]byte(data), &payload); jsonErr != nil {
			return nil
		}
		if payload.Error != nil && payload.Error.Message != "" {
			return errors.New(payload.Error.Message)
		}
		// Support both Chat Completions and Responses API delta envelopes.
		if payload.Type == "response.output_text.delta" && payload.Delta != "" {
			full.WriteString(payload.Delta)
			if onToken != nil {
				return onToken(payload.Delta)
			}
			return nil
		}
		for _, ch := range payload.Choices {
			if ch.Delta.Content != "" {
				full.WriteString(ch.Delta.Content)
				if onToken != nil {
					if cbErr := onToken(ch.Delta.Content); cbErr != nil {
						return cbErr
					}
				}
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				finishReason = *ch.FinishReason
			}
		}
		return nil
	})
	return finishReason, full.String(), err
}

func consumeSSE(r io.Reader, onEvent func(eventName, data string) error) error {
	scanner := bufio.NewScanner(r)
	// Allow large SSE data lines (up to 4 MiB).
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var (
		eventName string
		dataLines []string
	)
	dispatch := func() error {
		if len(dataLines) == 0 {
			eventName = ""
			return nil
		}
		ev := eventName
		data := strings.Join(dataLines, "\n")
		eventName = ""
		dataLines = dataLines[:0]
		return onEvent(ev, data)
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, hasColon := strings.Cut(line, ":")
		if hasColon && strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		switch field {
		case "event":
			eventName = strings.TrimSpace(value)
		case "data":
			dataLines = append(dataLines, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return dispatch()
}
