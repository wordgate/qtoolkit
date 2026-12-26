package filesearch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/viper"
)

const apiKey = "sk-secret-key-123"

type request struct {
	Path, Auth string
	Body       map[string]any
}

// fake configures the store "kb" and serves the Responses API locally.
func fake(t *testing.T, status int, answer string) *request {
	t.Helper()
	got := &request{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		got.Path, got.Auth = r.URL.Path, r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		got.Body = nil
		json.Unmarshal(raw, &got.Body)
		w.WriteHeader(status)
		io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	old := baseURL
	baseURL = server.URL
	t.Cleanup(func() { baseURL = old })

	configure(t, map[string]any{
		"openai.filesearch.api_key":                   apiKey,
		"openai.filesearch.stores.kb.vector_store_id": "vs_1",
	})
	return got
}

func configure(t *testing.T, settings map[string]any) {
	t.Helper()
	viper.Reset()
	t.Cleanup(viper.Reset)
	for k, v := range settings {
		viper.Set(k, v)
	}
}

func response(status string, output ...string) string {
	return `{"status":"` + status + `","output":[` + strings.Join(output, ",") + `]}`
}

func message(parts ...string) string {
	var content []string
	for _, p := range parts {
		content = append(content, `{"type":"output_text","text":"`+p+`"}`)
	}
	return `{"type":"message","role":"assistant","content":[` + strings.Join(content, ",") + `]}`
}

const searchCall = `{"type":"file_search_call","results":[
	{"filename":"guide.pdf","score":0.78,"text":"a"},
	{"filename":"faq.md","score":0.92,"text":"b"}]}`

func TestAsk(t *testing.T) {
	got := fake(t, 200, response("completed", searchCall, message("answer")))

	res, err := Ask(context.Background(), "kb", "how?",
		WithSystemPrompt("be brief"),
		WithHistory([]Message{{Role: "user", Content: "hi", Images: []string{"https://img/1"}}}),
		WithImage("https://img/2"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "answer" || res.Score != 0.92 || len(res.Citations) != 2 ||
		res.Citations[0] != (Citation{FileName: "guide.pdf", Score: 0.78, Text: "a"}) {
		t.Errorf("result = %+v", res)
	}
	if got.Path != "/v1/responses" || got.Auth != "Bearer "+apiKey || got.Body["model"] != "gpt-4o-mini" {
		t.Errorf("request = %+v", got)
	}
	input, _ := json.Marshal(got.Body["input"])
	want := `[{"content":"be brief","role":"system"},` +
		`{"content":[{"text":"hi","type":"input_text"},{"detail":"low","image_url":"https://img/1","type":"input_image"}],"role":"user"},` +
		`{"content":[{"text":"how?","type":"input_text"},{"detail":"low","image_url":"https://img/2","type":"input_image"}],"role":"user"}]`
	if string(input) != want {
		t.Errorf("input = %s", input)
	}
	tools, _ := json.Marshal(got.Body["tools"])
	if string(tools) != `[{"max_num_results":5,"type":"file_search","vector_store_ids":["vs_1"]}]` {
		t.Errorf("tools = %s", tools)
	}
}

func TestAsk_JoinsTextParts(t *testing.T) {
	fake(t, 200, response("completed", message("one, ", "two, "), searchCall, message("three")))

	res, err := Ask(context.Background(), "kb", "q")
	if err != nil || res.Content != "one, two, three" {
		t.Errorf("= %q, %v", res.Content, err)
	}
}

func TestAsk_UnfinishedAnswerIsAnError(t *testing.T) {
	cases := map[string]string{
		"no status": `{"output":[` + message("half") + `]}`,
		"no text":   response("completed", searchCall),
		"refusal":   response("completed", `{"type":"message","content":[{"type":"refusal","refusal":"no"}]}`),
	}
	for _, status := range []string{"incomplete", "failed", "in_progress", "cancelled", "queued"} {
		cases[status] = response(status, message("half"))
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			fake(t, 200, answer)
			res, err := Ask(context.Background(), "kb", "q")
			if err == nil || res.Content != "" {
				t.Errorf("= %q, %v; want an error and no text", res.Content, err)
			}
		})
	}
}

func TestAsk_ErrorsHideKeyAndAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		answer string
	}{
		"error status": {401, `{"error":{"message":"Incorrect API key provided: ` + apiKey + `"}}`},
		"not JSON":     {200, apiKey},
		"status":       {200, `{"status":"failed","error":{"message":"` + apiKey + `"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			fake(t, c.status, c.answer)
			_, err := Ask(context.Background(), "kb", "q")
			if err == nil || strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), "Incorrect") {
				t.Errorf("error = %v", err)
			}
		})
	}
	t.Run("key that cannot be a header", func(t *testing.T) {
		fake(t, 200, response("completed", message("x")))
		viper.Set("openai.filesearch.api_key", apiKey+"\n")
		if _, err := Ask(context.Background(), "kb", "q"); err == nil || strings.Contains(err.Error(), apiKey) {
			t.Errorf("error = %v", err)
		}
	})
}

func TestAsk_CancelledContext(t *testing.T) {
	fake(t, 200, response("completed", message("x")))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Ask(ctx, "kb", "q"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestAsk_Settings(t *testing.T) {
	got := fake(t, 200, response("completed", message("x")))
	ask := func() (model, max, auth any) {
		t.Helper()
		if _, err := Ask(context.Background(), "KB", "q"); err != nil {
			t.Fatal(err)
		}
		return got.Body["model"], got.Body["tools"].([]any)[0].(map[string]any)["max_num_results"], got.Auth
	}

	viper.Set("openai.filesearch.model", "module-model")
	viper.Set("openai.filesearch.max_results", 7)
	if model, max, _ := ask(); model != "module-model" || max != 7.0 {
		t.Errorf("module settings: %v %v", model, max)
	}
	viper.Set("openai.filesearch.stores.kb.model", "store-model")
	viper.Set("openai.filesearch.stores.kb.max_results", 9)
	if model, max, _ := ask(); model != "store-model" || max != 9.0 {
		t.Errorf("store settings: %v %v", model, max)
	}

	configure(t, map[string]any{
		"ai.providers.openai.api_key":                 "sk-shared",
		"openai.filesearch.stores.kb.vector_store_id": "vs_1",
	})
	if _, _, auth := ask(); auth != "Bearer sk-shared" {
		t.Errorf("fallback key: %v", auth)
	}
}

func TestAsk_MissingConfig(t *testing.T) {
	for name, c := range map[string]struct {
		set      map[string]any
		question string
		want     string
	}{
		"nothing":     {nil, "q", "openai.filesearch.api_key is required"},
		"no store":    {map[string]any{"openai.filesearch.api_key": apiKey}, "q", "openai.filesearch.stores.kb.vector_store_id is required"},
		"no question": {nil, "", "question is required"},
	} {
		t.Run(name, func(t *testing.T) {
			old := baseURL
			baseURL = "http://127.0.0.1:1" // nothing may be sent
			t.Cleanup(func() { baseURL = old })
			configure(t, c.set)
			_, err := Ask(context.Background(), "kb", c.question)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want %q", err, c.want)
			}
		})
	}
}

func TestAsk_Concurrent(t *testing.T) {
	fake(t, 200, response("completed", message("x")))
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if _, err := Ask(context.Background(), "kb", "q"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}
