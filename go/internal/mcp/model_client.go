package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

const (
	DefaultEmbedModel  = "BAAI/bge-m3"
	DefaultRerankModel = "BAAI/bge-reranker-v2-m3"

	defaultModelConnectTimeout = 2 * time.Second
	defaultEmbedTimeout        = 5 * time.Second
	defaultRerankTimeout       = 15 * time.Second
	defaultCircuitCooldown     = 60 * time.Second
)

var defaultQueryTasks = map[string]string{
	"Qwen/Qwen3-Embedding-0.6B": "Given a question, retrieve personal knowledge-base notes that answer it",
}

// QueryPrompt returns the query instruction prefix matching kg/retrieval/models.py::query_prompt.
func QueryPrompt(model string) string {
	if env, ok := os.LookupEnv("KG_QUERY_INSTRUCT"); ok {
		if env == "" {
			return ""
		}
		return "Instruct: " + env + "\nQuery:"
	}
	if task, ok := defaultQueryTasks[model]; ok && task != "" {
		return "Instruct: " + task + "\nQuery:"
	}
	return ""
}

// ResolveModelServerURL resolves the configured remote model server URL
// (`KG_MODEL_SERVER` env overrides `<vault>/config.yaml` `agent.model_server`).
func ResolveModelServerURL(vault string) string {
	if env, ok := os.LookupEnv("KG_MODEL_SERVER"); ok {
		return strings.TrimRight(strings.TrimSpace(env), "/")
	}
	if strings.TrimSpace(vault) == "" {
		return ""
	}
	cfg, err := core.LoadProjectConfig(vault)
	if err != nil || cfg == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(cfg.Agent.ModelServer), "/")
}

// ModelClient is a fast, proxy-bypassing HTTP client for `kg models serve`
// (e.g. mac-air:8790) with a 60s circuit-breaker cooldown so offline/sleeping
// model servers immediately fall back to local FTS5 BM25 without stalling MCP.
type ModelClient struct {
	baseURL       string
	httpClient    *http.Client
	embedTimeout  time.Duration
	rerankTimeout time.Duration
	cooldown      time.Duration

	mu        sync.Mutex
	downUntil time.Time
	nowFn     func() time.Time
}

// NewModelClient creates a ModelClient targeting baseURL (empty disables remote calls).
func NewModelClient(baseURL string) *ModelClient {
	dialer := &net.Dialer{Timeout: defaultModelConnectTimeout}
	transport := &http.Transport{
		Proxy:                 nil, // trust_env=False: never route tailnet/loopback traffic through system proxy
		DialContext:           dialer.DialContext,
		MaxIdleConns:          8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   defaultModelConnectTimeout,
		ResponseHeaderTimeout: defaultRerankTimeout,
	}
	return &ModelClient{
		baseURL:       strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		httpClient:    &http.Client{Transport: transport},
		embedTimeout:  defaultEmbedTimeout,
		rerankTimeout: defaultRerankTimeout,
		cooldown:      defaultCircuitCooldown,
		nowFn:         time.Now,
	}
}

// Enabled reports whether a model server URL is configured.
func (c *ModelClient) Enabled() bool {
	return c != nil && c.baseURL != ""
}

func (c *ModelClient) isCircuitOpen() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nowFn().Before(c.downUntil)
}

func (c *ModelClient) tripCircuit() {
	c.mu.Lock()
	c.downUntil = c.nowFn().Add(c.cooldown)
	c.mu.Unlock()
}

// EmbedQuery calls POST /embed for a single query text and returns the normalized float32 vector.
func (c *ModelClient) EmbedQuery(ctx context.Context, model, query string) ([]float32, error) {
	if !c.Enabled() {
		return nil, errors.New("model server not configured")
	}
	if model == "" {
		model = DefaultEmbedModel
	}
	vecs, err := c.Embed(ctx, model, []string{query}, QueryPrompt(model), 1024, 16)
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, errors.New("model server returned empty embedding")
	}
	return vecs[0], nil
}

// Embed calls POST /embed and decodes the `{shape, data}` base64 float32 matrix.
func (c *ModelClient) Embed(
	ctx context.Context,
	model string,
	texts []string,
	prompt string,
	maxTokens, batchSize int,
) ([][]float32, error) {
	if !c.Enabled() {
		return nil, errors.New("model server not configured")
	}
	if len(texts) == 0 {
		return nil, nil
	}
	if c.isCircuitOpen() {
		return nil, errors.New("model server circuit breaker open")
	}
	if model == "" {
		model = DefaultEmbedModel
	}
	if maxTokens <= 0 {
		maxTokens = 1024
	}
	if batchSize <= 0 {
		batchSize = 16
	}

	reqBody := map[string]any{
		"model":      model,
		"texts":      texts,
		"prompt":     prompt,
		"max_tokens": maxTokens,
		"batch_size": batchSize,
	}
	var resp struct {
		Shape []int  `json:"shape"`
		Data  string `json:"data"`
	}
	if err := c.postJSON(ctx, "/embed", reqBody, c.embedTimeout, &resp); err != nil {
		return nil, err
	}

	rawBytes, err := base64.StdEncoding.DecodeString(resp.Data)
	if err != nil {
		return nil, fmt.Errorf("decode /embed base64: %w", err)
	}
	flat, err := core.DecodeVector(rawBytes)
	if err != nil {
		return nil, fmt.Errorf("decode /embed float32: %w", err)
	}

	if len(resp.Shape) == 1 {
		if len(flat) != resp.Shape[0] {
			return nil, fmt.Errorf("/embed shape mismatch: got %d floats for shape %v", len(flat), resp.Shape)
		}
		return [][]float32{flat}, nil
	}
	if len(resp.Shape) != 2 || resp.Shape[0] <= 0 || resp.Shape[1] <= 0 {
		return nil, fmt.Errorf("invalid /embed shape: %v", resp.Shape)
	}
	rows, dim := resp.Shape[0], resp.Shape[1]
	if rows*dim != len(flat) {
		return nil, fmt.Errorf("/embed size mismatch: shape %v vs %d floats", resp.Shape, len(flat))
	}
	out := make([][]float32, rows)
	for i := range rows {
		vec := make([]float32, dim)
		copy(vec, flat[i*dim:(i+1)*dim])
		out[i] = vec
	}
	return out, nil
}

// Rerank calls POST /rerank and returns cross-encoder relevance scores in input order.
func (c *ModelClient) Rerank(ctx context.Context, model, query string, passages []string, maxTokens int) ([]float64, error) {
	if !c.Enabled() {
		return nil, errors.New("model server not configured")
	}
	if len(passages) == 0 {
		return nil, nil
	}
	if c.isCircuitOpen() {
		return nil, errors.New("model server circuit breaker open")
	}
	if model == "" {
		if env := strings.TrimSpace(os.Getenv("KG_RERANK_MODEL")); env != "" {
			model = env
		} else {
			model = DefaultRerankModel
		}
	}
	if maxTokens <= 0 {
		maxTokens = 512
	}

	reqBody := map[string]any{
		"model":      model,
		"query":      query,
		"passages":   passages,
		"max_tokens": maxTokens,
	}
	var resp struct {
		Scores []float64 `json:"scores"`
	}
	if err := c.postJSON(ctx, "/rerank", reqBody, c.rerankTimeout, &resp); err != nil {
		return nil, err
	}
	if len(resp.Scores) != len(passages) {
		return nil, fmt.Errorf("/rerank returned %d scores for %d passages", len(resp.Scores), len(passages))
	}
	return resp.Scores, nil
}

func (c *ModelClient) postJSON(ctx context.Context, path string, payload any, timeout time.Duration, dst any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	res, err := c.httpClient.Do(req)
	if err != nil {
		c.tripCircuit()
		return err
	}
	defer res.Body.Close()

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		c.tripCircuit()
		return fmt.Errorf("model server %s returned HTTP %d", path, res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(dst); err != nil {
		return fmt.Errorf("decode %s response: %w", path, err)
	}
	return nil
}
