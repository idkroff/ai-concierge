// Package llm implements the memory service's AI Studio adapters.
// Inputs and provider responses may contain personal data. Errors must not include them.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tg_bot/internal/usecase"
)

type Config struct {
	APIKey, FolderID, BaseURL, ModelURI, EmbModelURI string
	MemoryModelURI                                   string
	Timeout                                          time.Duration
}

type Client struct {
	cfg          Config
	http         *http.Client
	embeddingURL string
	budget       *allowance
	interactive  chan struct{}
	background   chan struct{}
}

var _ usecase.Model = (*Client)(nil)
var errInvalid = errors.New("invalid AI response")
var ErrLimit = errors.New("AI request allowance exhausted")

// The pilot runs one replica (Recreate strategy). Reserve each outbound
// request before sending, including failed attempts. Restarting cannot reset it.
type allowance struct {
	mu        sync.Mutex
	path      string
	used, max int
}

func newAllowance() (*allowance, error) {
	raw := os.Getenv("LLM_TOTAL_LIMIT")
	if raw == "" {
		return nil, nil
	}
	max, err := strconv.Atoi(raw)
	dir := os.Getenv("LLM_STATE_DIR")
	if err != nil || max < 0 || !filepath.IsAbs(dir) {
		return nil, errors.New("invalid LLM allowance configuration")
	}
	a := &allowance{path: filepath.Join(dir, "ai-requests"), max: max}
	data, err := os.ReadFile(a.path)
	if errors.Is(err, os.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return nil, err
	}
	a.used, err = strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || a.used < 0 {
		return nil, errors.New("invalid AI usage counter")
	}
	return a, nil
}
func (a *allowance) reserve() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.used >= a.max {
		return ErrLimit
	}
	tmp := a.path + ".new"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(a.used+1)), 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, a.path); err != nil {
		return err
	}
	a.used++
	return nil
}

func NewClient(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.APIKey) == "" || strings.TrimSpace(cfg.FolderID) == "" {
		return nil, errors.New("missing AI credentials")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://ai.api.cloud.yandex.net/v1"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.User != nil || base.Hostname() == "" || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("invalid AI endpoint")
	}
	if base.Scheme != "https" && !(base.Scheme == "http" && (base.Hostname() == "localhost" || base.Hostname() == "127.0.0.1" || base.Hostname() == "::1")) {
		return nil, errors.New("AI endpoint requires TLS")
	}
	if cfg.ModelURI == "" {
		cfg.ModelURI = "gpt://" + cfg.FolderID + "/qwen3.6-35b-a3b"
	}
	if cfg.MemoryModelURI == "" {
		cfg.MemoryModelURI = os.Getenv("LLM_MEMORY_MODEL_URI")
	}
	if cfg.MemoryModelURI == "" {
		cfg.MemoryModelURI = cfg.ModelURI
	}
	if cfg.EmbModelURI == "" {
		cfg.EmbModelURI = "emb://" + cfg.FolderID + "/text-embeddings-v2-doc"
	}
	budget, err := newAllowance()
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // Telegram's proxy is never used for model inputs.
	tr.MaxIdleConnsPerHost = 16
	h := &http.Client{Timeout: cfg.Timeout, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Client{cfg: cfg, http: h, embeddingURL: "https://llm.api.cloud.yandex.net/foundationModels/v1/textEmbedding", budget: budget,
		interactive: make(chan struct{}, 4), background: make(chan struct{}, 1)}, nil
}

type object = map[string]any

func (c *Client) post(ctx context.Context, endpoint, scheme string, payload object, out any) error {
	data, err := json.Marshal(payload)
	if err != nil || len(data) > 64<<10 {
		return errors.New("invalid or oversized AI request")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid AI request")
	}
	req.Header.Set("Authorization", scheme+" "+c.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-folder-id", c.cfg.FolderID)
	req.Header.Set("x-data-logging-enabled", "false")
	if err := c.budget.reserve(); err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("AI service unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("AI HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(body) > 1<<20 || json.Unmarshal(body, out) != nil {
		return errInvalid
	}
	return nil
}

func (c *Client) chat(ctx context.Context, name, system string, input any, schema object, result any) error {
	// Keep the background queue from starving confirmation prompts. Waiting is
	// part of the caller's deadline. Never retry a memory request.
	slots := c.interactive
	if name == "preferences" {
		slots = c.background
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	model := c.cfg.ModelURI
	if name == "preferences" {
		model = c.cfg.MemoryModelURI
	}
	req := object{
		"model": model, "temperature": 0, "max_tokens": 400,
		"messages":        []object{{"role": "system", "content": system}, {"role": "user", "content": string(data)}},
		"response_format": object{"type": "json_schema", "json_schema": object{"name": name, "schema": schema}},
	}
	// With the 400-token interactive ceiling, long reasoning responses may
	// be truncated before the structured payload is emitted.
	for _, family := range []string{"qwen3.6-35b-a3b", "deepseek-v4.1-flash", "glm-5.4"} {
		if strings.TrimSuffix(model, "/latest") == "gpt://"+c.cfg.FolderID+"/"+family {
			effort := "none"
			if family == "glm-5.4" {
				effort = "low"
			}
			req["reasoning_effort"] = effort
		}
	}
	var resp struct {
		Choices []struct {
			Message      struct{ Content string }
			FinishReason string `json:"finish_reason"`
		}
	}
	if err = c.post(ctx, c.cfg.BaseURL+"/chat/completions", "Bearer", req, &resp); err != nil {
		return err
	}
	if len(resp.Choices) != 1 || resp.Choices[0].FinishReason != "stop" {
		return errInvalid
	}
	raw := resp.Choices[0].Message.Content
	var values map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &values) != nil {
		return errInvalid
	}
	for _, key := range schema["required"].([]string) {
		if v, ok := values[key]; !ok || string(v) == "null" {
			return errInvalid
		}
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(result) != nil {
		return errInvalid
	}
	return nil
}

func (c *Client) Embed(ctx context.Context, text string) ([]float32, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("empty embedding input")
	}
	var res struct{ Embedding []float32 }
	err := c.post(ctx, c.embeddingURL, "Api-Key", object{"modelUri": c.cfg.EmbModelURI, "text": text}, &res)
	if err != nil {
		return nil, err
	}
	if len(res.Embedding) != 256 || usecase.Cosine(res.Embedding, res.Embedding) < 0.99 {
		return nil, errInvalid
	}
	return res.Embedding, nil
}
