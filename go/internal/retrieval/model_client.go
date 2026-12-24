package retrieval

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
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

const (
	// DefaultEmbedModel matches kg/retrieval/models.py::DEFAULT_EMBED_MODEL.
	DefaultEmbedModel = "BAAI/bge-m3"
	// DefaultRerankModel matches kg/retrieval/models.py::DEFAULT_RERANK_MODEL.
	DefaultRerankModel = "BAAI/bge-reranker-v2-m3"

	defaultConnectTimeout  = 2 * time.Second
	defaultRequestTimeout  = 120 * time.Second
	defaultHealthTimeout   = 3 * time.Second
	defaultCircuitCooldown = 60 * time.Second
	defaultEmbedBatchSize  = 16
	defaultEmbedMaxTokens  = 1024
	defaultRerankMaxTokens = 512
)

var (
	// ErrModelServerUnconfigured is returned when no model server URL is set.
	ErrModelServerUnconfigured = errors.New("model server not configured")
	// ErrCircuitOpen is returned when the model server circuit breaker is cooling down.
	ErrCircuitOpen = errors.New("model server circuit open")
)

var queryTasks = map[string]string{
	"Qwen/Qwen3-Embedding-0.6B": "Given a question, retrieve personal knowledge-base notes that answer it",
}

// EffectiveEmbedModel returns KG_EMBED_MODEL if set, otherwise DefaultEmbedModel.
func EffectiveEmbedModel() string {
	if env := strings.TrimSpace(os.Getenv("KG_EMBED_MODEL")); env != "" {
		return env
	}
	return DefaultEmbedModel
}

// EffectiveRerankModel returns KG_RERANK_MODEL if set, otherwise DefaultRerankModel.
func EffectiveRerankModel() string {
	if env := strings.TrimSpace(os.Getenv("KG_RERANK_MODEL")); env != "" {
		return env
	}
	return DefaultRerankModel
}

// QueryPrompt returns the query-side instruction prefix for the given embedding model,
// matching kg/retrieval/models.py::query_prompt.
func QueryPrompt(model string) string {
	if task, ok := os.LookupEnv("KG_QUERY_INSTRUCT"); ok {
		if task == "" {
			return ""
		}
		return "Instruct: " + task + "\nQuery:"
	}
	if task, ok := queryTasks[model]; ok && task != "" {
		return "Instruct: " + task + "\nQuery:"
	}
	return ""
}

// ModelServerURL resolves the configured `kg models serve` endpoint URL from
// KG_MODEL_SERVER (takes precedence even when empty) or `<vault>/config.yaml`.
func ModelServerURL(vault string) string {
	if raw, ok := os.LookupEnv("KG_MODEL_SERVER"); ok {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	if strings.TrimSpace(vault) == "" {
		return ""
	}
	cfg, err := core.LoadProjectConfig(vault)
	if err != nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(cfg.Agent.ModelServer), "/")
}

// ModelHealth is the JSON payload returned by `GET /health` on `kg models serve`.
type ModelHealth struct {
	OK     bool     `json:"ok"`
	Device string   `json:"device"`
	Loaded []string `json:"loaded"`
}

// ModelClientOptions configures a ModelClient.
type ModelClientOptions struct {
	BaseURL        string
	ConnectTimeout time.Duration
	RequestTimeout time.Duration
	Cooldown       time.Duration
	HTTPClient     *http.Client
	Now            func() time.Time
}

// ModelClient talks to the remote Python `kg models serve` HTTP service
// (typically mac-air:8790 bridged via 127.0.0.1:8790) with bounded timeouts
// and a 60s circuit-breaker cooldown so offline periods fall back immediately.
type ModelClient struct {
	baseURL  string
	client   *http.Client
	cooldown time.Duration
	nowFn    func() time.Time

	mu        sync.Mutex
	downUntil time.Time
	lastErr   string
}

// NewModelClient creates a ModelClient with explicit Proxy: nil transport
// (matching Python httpx `trust_env=False`) and a 60s circuit breaker.
func NewModelClient(opts ModelClientOptions) *ModelClient {
	connectTimeout := opts.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = defaultConnectTimeout
	}
	reqTimeout := opts.RequestTimeout
	if reqTimeout <= 0 {
		reqTimeout = defaultRequestTimeout
	}
	cooldown := opts.Cooldown
	if cooldown <= 0 {
		cooldown = defaultCircuitCooldown
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		transport := &http.Transport{
			Proxy: nil, // Never route loopback/tailnet model requests through system proxy.
			DialContext: (&net.Dialer{
				Timeout:   connectTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ResponseHeaderTimeout: reqTimeout,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   4,
		}
		httpClient = &http.Client{
			Transport: transport,
			Timeout:   reqTimeout,
		}
	}

	return &ModelClient{
		baseURL:  strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/"),
		client:   httpClient,
		cooldown: cooldown,
		nowFn:    nowFn,
	}
}

// BaseURL returns the configured model server URL.
func (c *ModelClient) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

// IsConfigured reports whether a model server URL is set.
func (c *ModelClient) IsConfigured() bool {
	return c != nil && c.baseURL != ""
}

// IsAvailable reports whether the client is configured and not in circuit-breaker cooldown.
func (c *ModelClient) IsAvailable() bool {
	if !c.IsConfigured() {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.nowFn().Before(c.downUntil)
}

// CircuitState returns whether the circuit breaker is open, when cooldown ends, and the last error.
func (c *ModelClient) CircuitState() (open bool, downUntil time.Time, lastErr string) {
	if c == nil {
		return true, time.Time{}, "nil client"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	open = c.nowFn().Before(c.downUntil)
	return open, c.downUntil, c.lastErr
}

// ResetCircuit clears any active circuit-breaker cooldown.
func (c *ModelClient) ResetCircuit() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.downUntil = time.Time{}
	c.lastErr = ""
	c.mu.Unlock()
}

func (c *ModelClient) checkCircuit() error {
	if !c.IsConfigured() {
		return ErrModelServerUnconfigured
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nowFn().Before(c.downUntil) {
		return fmt.Errorf("%w: cooldown until %s (%s)", ErrCircuitOpen, c.downUntil.Format(time.RFC3339), c.lastErr)
	}
	return nil
}

func (c *ModelClient) tripCircuit(err error) {
	if c == nil || err == nil {
		return
	}
	// Do not trip the circuit on caller-side cancellation.
	if errors.Is(err, context.Canceled) {
		return
	}
	c.mu.Lock()
	c.downUntil = c.nowFn().Add(c.cooldown)
	c.lastErr = err.Error()
	c.mu.Unlock()
}

func (c *ModelClient) markHealthy() {
	c.mu.Lock()
	c.downUntil = time.Time{}
	c.lastErr = ""
	c.mu.Unlock()
}

// Health calls `GET /health` with a short bounded timeout.
func (c *ModelClient) Health(ctx context.Context) (*ModelHealth, error) {
	if !c.IsConfigured() {
		return nil, ErrModelServerUnconfigured
	}
	hCtx, cancel := context.WithTimeout(ctx, defaultHealthTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(hCtx, http.MethodGet, c.baseURL+"/health", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		c.tripCircuit(err)
		return nil, fmt.Errorf("model server health check failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		c.tripCircuit(err)
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err = fmt.Errorf("model server /health returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		c.tripCircuit(err)
		return nil, err
	}
	var out ModelHealth
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode model server /health: %w", err)
	}
	c.markHealthy()
	return &out, nil
}

type embedRequest struct {
	Model     string   `json:"model"`
	Texts     []string `json:"texts"`
	Prompt    string   `json:"prompt"`
	MaxTokens int      `json:"max_tokens"`
	BatchSize int      `json:"batch_size"`
}

type encodedArrayPayload struct {
	Shape []int  `json:"shape"`
	Data  string `json:"data"`
}

// Embed calls `POST /embed` and decodes the `{shape, data}` little-endian float32 base64 matrix.
func (c *ModelClient) Embed(
	ctx context.Context,
	model string,
	texts []string,
	prompt string,
	maxTokens int,
	batchSize int,
) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if err := c.checkCircuit(); err != nil {
		return nil, err
	}
	if model == "" {
		model = EffectiveEmbedModel()
	}
	if maxTokens <= 0 {
		maxTokens = defaultEmbedMaxTokens
	}
	if batchSize <= 0 {
		batchSize = defaultEmbedBatchSize
	}

	payload := embedRequest{
		Model:     model,
		Texts:     texts,
		Prompt:    prompt,
		MaxTokens: maxTokens,
		BatchSize: batchSize,
	}
	var resp encodedArrayPayload
	if err := c.postJSON(ctx, "/embed", payload, &resp); err != nil {
		return nil, err
	}
	vecs, err := decodeFloat32Matrix(resp)
	if err != nil {
		return nil, fmt.Errorf("decode /embed response: %w", err)
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("embed row count mismatch: got %d, want %d", len(vecs), len(texts))
	}
	return vecs, nil
}

// EmbedDocuments embeds document texts in bounded batches (no query prompt).
func (c *ModelClient) EmbedDocuments(ctx context.Context, model string, texts []string, batchSize int) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if batchSize <= 0 {
		batchSize = defaultEmbedBatchSize
	}
	chunkSize := batchSize * 4
	if chunkSize < 32 {
		chunkSize = 32
	}
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += chunkSize {
		end := i + chunkSize
		if end > len(texts) {
			end = len(texts)
		}
		part, err := c.Embed(ctx, model, texts[i:end], "", defaultEmbedMaxTokens, batchSize)
		if err != nil {
			return nil, err
		}
		for _, v := range part {
			core.NormalizeInPlace(v)
			out = append(out, v)
		}
	}
	return out, nil
}

// EmbedQuery embeds a single search query with the model's query instruction prompt.
func (c *ModelClient) EmbedQuery(ctx context.Context, model, query string) ([]float32, error) {
	if model == "" {
		model = EffectiveEmbedModel()
	}
	vecs, err := c.Embed(ctx, model, []string{query}, QueryPrompt(model), defaultEmbedMaxTokens, 1)
	if err != nil {
		return nil, err
	}
	if len(vecs) == 0 {
		return nil, errors.New("empty embedding returned for query")
	}
	core.NormalizeInPlace(vecs[0])
	return vecs[0], nil
}

type rerankRequest struct {
	Model     string   `json:"model"`
	Query     string   `json:"query"`
	Passages  []string `json:"passages"`
	MaxTokens int      `json:"max_tokens"`
}

type rerankResponse struct {
	Scores []float64 `json:"scores"`
}

// Rerank calls `POST /rerank` to score (query, passage) pairs with the cross-encoder.
func (c *ModelClient) Rerank(
	ctx context.Context,
	model string,
	query string,
	passages []string,
	maxTokens int,
) ([]float64, error) {
	if len(passages) == 0 {
		return nil, nil
	}
	if err := c.checkCircuit(); err != nil {
		return nil, err
	}
	if model == "" {
		model = EffectiveRerankModel()
	}
	if maxTokens <= 0 {
		maxTokens = defaultRerankMaxTokens
	}
	var resp rerankResponse
	err := c.postJSON(ctx, "/rerank", rerankRequest{
		Model:     model,
		Query:     query,
		Passages:  passages,
		MaxTokens: maxTokens,
	}, &resp)
	if err != nil {
		return nil, err
	}
	if len(resp.Scores) != len(passages) {
		return nil, fmt.Errorf("rerank score count mismatch: got %d, want %d", len(resp.Scores), len(passages))
	}
	return resp.Scores, nil
}

func (c *ModelClient) postJSON(ctx context.Context, path string, body any, target any) error {
	rawReq, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(rawReq))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		c.tripCircuit(err)
		return fmt.Errorf("model server POST %s failed: %w", path, err)
	}
	defer resp.Body.Close()

	// Allow large embedding responses (e.g. 64 chunks * 1024 dims * 4 bytes * base64 overhead).
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		c.tripCircuit(err)
		return fmt.Errorf("read model server %s response: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err = fmt.Errorf("model server POST %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(rawResp)))
		c.tripCircuit(err)
		return err
	}
	if err := json.Unmarshal(rawResp, target); err != nil {
		return fmt.Errorf("decode model server %s JSON: %w", path, err)
	}
	c.markHealthy()
	return nil
}

func decodeFloat32Matrix(payload encodedArrayPayload) ([][]float32, error) {
	raw, err := base64.StdEncoding.DecodeString(payload.Data)
	if err != nil {
		return nil, fmt.Errorf("decode base64: %w", err)
	}
	flat, err := core.DecodeVector(raw)
	if err != nil {
		return nil, err
	}
	switch len(payload.Shape) {
	case 1:
		dim := payload.Shape[0]
		if dim <= 0 || len(flat) != dim {
			return nil, fmt.Errorf("invalid 1D vector shape %v for %d floats", payload.Shape, len(flat))
		}
		return [][]float32{flat}, nil
	case 2:
		rows, cols := payload.Shape[0], payload.Shape[1]
		if rows < 0 || cols <= 0 || rows*cols != len(flat) {
			return nil, fmt.Errorf("invalid 2D vector shape %v for %d floats", payload.Shape, len(flat))
		}
		out := make([][]float32, rows)
		for i := range rows {
			row := make([]float32, cols)
			copy(row, flat[i*cols:(i+1)*cols])
			out[i] = row
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported vector shape %v", payload.Shape)
	}
}
