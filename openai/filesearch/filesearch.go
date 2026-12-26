// Package filesearch provides knowledge base Q&A using OpenAI's Responses API + file_search.
//
// Usage:
//
//	result, err := filesearch.Ask(ctx, "install", "怎么安装app")
//	result, err := filesearch.Ask(ctx, "install", "这是什么界面",
//	    filesearch.WithImage("https://s3.../screenshot.png"),
//	    filesearch.WithHistory(history),
//	)
//
// Stores are configured under openai.filesearch.stores.<name>.
package filesearch

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/spf13/viper"
)

// Message represents a conversation message (for history context).
type Message struct {
	Role    string   // "user" / "assistant"
	Content string   // Text content
	Images  []string // Optional image URLs (OpenAI downloads directly)
}

// Result is the return value of Ask().
type Result struct {
	Content   string     // AI answer text
	Score     float64    // Highest retrieval similarity (0-1), 0 if no match
	Citations []Citation // Source references
}

// Citation represents a source reference from the knowledge base.
type Citation struct {
	FileName string  // Source document name
	Score    float64 // Relevance score (0-1)
	Text     string  // Retrieved text chunk
}

// Option configures Ask() behavior.
type Option func(*askConfig)

type askConfig struct {
	history      []Message
	images       []string
	systemPrompt string
}

// WithHistory provides conversation context (preceding messages).
func WithHistory(messages []Message) Option {
	return func(c *askConfig) {
		c.history = messages
	}
}

// WithSystemPrompt inserts a system message at the beginning of the input.
func WithSystemPrompt(text string) Option {
	return func(c *askConfig) {
		c.systemPrompt = text
	}
}

// WithImage attaches an image URL to the current question.
// OpenAI downloads the image directly from the URL.
func WithImage(url string) Option {
	return func(c *askConfig) {
		c.images = append(c.images, url)
	}
}

var (
	baseURL    = "https://api.openai.com"
	httpClient = &http.Client{Timeout: 60 * time.Second}
)

type settings struct {
	apiKey        string
	vectorStoreID string
	model         string
	maxResults    int
}

// loadSettings reads what one question to a store needs.
func loadSettings(store string) (settings, error) {
	const module = "openai.filesearch."
	prefix := module + "stores." + store + "."
	s := settings{
		apiKey: cmp.Or(viper.GetString(module+"api_key"), viper.GetString("ai.providers.openai.api_key")),
		// The store's value, then the module's, then the default.
		model:      cmp.Or(viper.GetString(prefix+"model"), viper.GetString(module+"model"), "gpt-4o-mini"),
		maxResults: cmp.Or(max(viper.GetInt(prefix+"max_results"), 0), max(viper.GetInt(module+"max_results"), 0), 5),

		vectorStoreID: viper.GetString(prefix + "vector_store_id"),
	}
	if s.apiKey == "" {
		return s, fmt.Errorf("filesearch: %sapi_key is required", module)
	}
	if s.vectorStoreID == "" {
		return s, fmt.Errorf("filesearch: %svector_store_id is required", prefix)
	}
	return s, nil
}

// buildMessageContent builds the content field for a single message.
// Text-only → string. Text+images → multimodal array.
func buildMessageContent(text string, images []string) any {
	if len(images) == 0 {
		return text
	}
	var parts []map[string]any
	if text != "" {
		parts = append(parts, map[string]any{
			"type": "input_text",
			"text": text,
		})
	}
	for _, img := range images {
		parts = append(parts, map[string]any{
			"type":      "input_image",
			"image_url": img,
			"detail":    "low",
		})
	}
	return parts
}

// buildInput converts question + options into the OpenAI Responses API input array.
func buildInput(question string, cfg *askConfig) []map[string]any {
	var input []map[string]any

	// System prompt goes first (before history and user question).
	if cfg.systemPrompt != "" {
		input = append(input, map[string]any{
			"role":    "system",
			"content": cfg.systemPrompt,
		})
	}

	// Add history messages
	for _, m := range cfg.history {
		input = append(input, map[string]any{
			"role":    m.Role,
			"content": buildMessageContent(m.Content, m.Images),
		})
	}

	// Add current question (with optional images from WithImage)
	input = append(input, map[string]any{
		"role":    "user",
		"content": buildMessageContent(question, cfg.images),
	})

	return input
}

// response types for OpenAI Responses API
type apiResponse struct {
	Status string       `json:"status"`
	Output []outputItem `json:"output"`
}

type outputItem struct {
	Type    string         `json:"type"`
	Content []contentItem  `json:"content"`
	Role    string         `json:"role"`
	Results []searchResult `json:"results"`
}

type contentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type searchResult struct {
	FileName string  `json:"filename"`
	Score    float64 `json:"score"`
	Text     string  `json:"text"`
	FileID   string  `json:"file_id"`
}

// Ask queries the store configured under openai.filesearch.stores.<storeName>.
// An answer the model did not finish, or one without text, is an error.
func Ask(ctx context.Context, storeName string, question string, opts ...Option) (Result, error) {
	if question == "" {
		return Result{}, fmt.Errorf("filesearch: question is required")
	}

	cfg, err := loadSettings(storeName)
	if err != nil {
		return Result{}, err
	}

	ac := &askConfig{}
	for _, opt := range opts {
		opt(ac)
	}

	body, err := json.Marshal(map[string]any{
		"model": cfg.model,
		"input": buildInput(question, ac),
		"tools": []map[string]any{
			{
				"type":             "file_search",
				"vector_store_ids": []string{cfg.vectorStoreID},
				"max_num_results":  cfg.maxResults,
			},
		},
		"tool_choice": "required",
		"include":     []string{"file_search_call.results"},
	})
	if err != nil {
		return Result{}, fmt.Errorf("filesearch: marshal error: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/responses", bytes.NewReader(body))
	if err != nil {
		return Result{}, fmt.Errorf("filesearch: request error: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.apiKey)

	resp, err := httpClient.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("filesearch: request failed: %w", err)
	}
	defer resp.Body.Close()

	// The answer of a failed request can repeat the key or the question.
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("filesearch: status %d", resp.StatusCode)
	}

	var apiResp apiResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return Result{}, fmt.Errorf("filesearch: read response: %w", err)
	}
	if apiResp.Status != "completed" {
		return Result{}, fmt.Errorf("filesearch: unfinished answer (status %q)", apiResp.Status)
	}

	result := parseResponse(apiResp)
	if result.Content == "" {
		return Result{}, fmt.Errorf("filesearch: answer has no text")
	}
	return result, nil
}

// parseResponse takes Score and Citations from file_search_call.results (not
// from the message annotations) and joins the text parts of the messages.
func parseResponse(resp apiResponse) Result {
	var result Result

	for _, item := range resp.Output {
		switch item.Type {
		case "file_search_call":
			for _, sr := range item.Results {
				citation := Citation{
					FileName: sr.FileName,
					Score:    sr.Score,
					Text:     sr.Text,
				}
				result.Citations = append(result.Citations, citation)
				if sr.Score > result.Score {
					result.Score = sr.Score
				}
			}
		case "message":
			for _, c := range item.Content {
				if c.Type == "output_text" {
					result.Content += c.Text
				}
			}
		}
	}

	return result
}
