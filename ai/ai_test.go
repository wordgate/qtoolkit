package ai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/spf13/viper"
)

const apiKey = "sk-secret-key-123"

type request struct {
	Path   string
	Header http.Header
	Body   struct {
		Model       string  `json:"model"`
		Temperature float64 `json:"temperature"`
		Messages    []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
}

// text returns the text of message i, however the client encoded it.
func (r *request) text(i int) string {
	if s, ok := r.Body.Messages[i].Content.(string); ok {
		return s
	}
	var b strings.Builder
	for _, part := range r.Body.Messages[i].Content.([]any) {
		b.WriteString(part.(map[string]any)["text"].(string))
	}
	return b.String()
}

var providers atomic.Int64

// fakeProvider configures a fresh default provider served by a local server.
// The base URL ends in /v1, without a slash, as in the config template.
func fakeProvider(t *testing.T, status int, contentType, answer string) (*request, string) {
	t.Helper()
	got := &request{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		got.Path, got.Header = r.URL.Path, r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &got.Body)
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("x-should-retry", "false")
		w.WriteHeader(status)
		io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(viper.Reset)

	// A name of its own for each test: nothing may be remembered from another.
	name := fmt.Sprintf("p%d", providers.Add(1))
	viper.Set("ai.default", name)
	viper.Set("ai.providers."+name+".api_key", apiKey)
	viper.Set("ai.providers."+name+".model", "test-model")
	viper.Set("ai.providers."+name+".base_url", server.URL+"/v1")
	return got, name
}

func completion(finishReason, content string) string {
	return `{"choices":[{"index":0,"finish_reason":` + finishReason + `,"message":{"role":"assistant","content":` + content + `}}]}`
}

func subject(t *testing.T, opts ...TranslateOption) (out string, err error) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("panic: %v", p)
		}
	}()
	return TranslateEmailSubject(context.Background(), "Your order", "zh", opts...)
}

func TestTranslateEmailSubject(t *testing.T) {
	got, _ := fakeProvider(t, 200, "application/json", completion(`"stop"`, `"订单"`))

	out, err := subject(t)
	if err != nil || out != "订单" {
		t.Fatalf("= %q, %v", out, err)
	}
	if got.Path != "/v1/chat/completions" || got.Header.Get("Authorization") != "Bearer "+apiKey {
		t.Errorf("request = %s %s", got.Path, got.Header.Get("Authorization"))
	}
	if got.Body.Model != "test-model" || got.Body.Temperature != 0.2 || len(got.Body.Messages) != 2 {
		t.Fatalf("body = %+v", got.Body)
	}
	want := "You are an expert content specialist. Your task is to translate to Simplified Chinese (简体中文).\n" +
		"\n\nSTYLE: Use formal, professional language suitable for business communication." +
		"\n\nCONTEXT: Email subject line. Keep it concise and professional." +
		"\n\nRespond with ONLY the processed text. No explanations, no quotes around the result."
	if got.text(0) != want {
		t.Errorf("system prompt = %q, want %q", got.text(0), want)
	}
	if got.text(1) != "Translate:\n\nYour order" {
		t.Errorf("user prompt = %q", got.text(1))
	}
}

func TestTranslateEmailBody(t *testing.T) {
	got, _ := fakeProvider(t, 200, "application/json", completion(`"stop"`, `"<p>订单</p>"`))

	out, err := TranslateEmailBody(context.Background(), "<p>Order</p>", "ja")
	if err != nil || out != "<p>订单</p>" {
		t.Fatalf("= %q, %v", out, err)
	}
	for _, part := range []string{
		"translate to Japanese (日本語)", "TEMPLATE PRESERVATION RULES", "{{.OrderID}}",
		"STYLE: Use professional language", "PURPOSE: Optimized for email",
		"CONTEXT: E-commerce email notification.",
	} {
		if !strings.Contains(got.text(0), part) {
			t.Errorf("system prompt lacks %q", part)
		}
	}
	if got.Body.Temperature != 0.3 {
		t.Errorf("temperature = %v, want 0.3", got.Body.Temperature)
	}
}

func TestTranslateWithStyle(t *testing.T) {
	got, _ := fakeProvider(t, 200, "application/json", completion(`"stop"`, `"x"`))

	if _, err := subject(t, TranslateWithStyle("casual")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.text(0), "casual, conversational") || strings.Contains(got.text(0), "formal") {
		t.Errorf("system prompt = %q", got.text(0))
	}
}

func TestIncompleteAnswerIsAnError(t *testing.T) {
	for name, answer := range map[string]string{
		"length":         completion(`"length"`, `"half"`),
		"content_filter": completion(`"content_filter"`, `"half"`),
		"tool_calls":     completion(`"tool_calls"`, `null`),
		"function_call":  completion(`"function_call"`, `null`),
		"no reason":      completion(`null`, `"half"`),
		"no choices":     `{"choices":[]}`,
		"empty content":  completion(`"stop"`, `""`),
		"refusal":        `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":null,"refusal":"no"}}]}`,
		// Content is one string in this API; a provider that sends parts
		// must not have some of them taken as the whole.
		"several parts": completion(`"stop"`, `[{"type":"text","text":"half"},{"type":"text","text":"rest"}]`),
		"not JSON":      `half`,
	} {
		t.Run(name, func(t *testing.T) {
			fakeProvider(t, 200, "application/json", answer)
			out, err := subject(t)
			if err == nil || out != "" {
				t.Errorf("= %q, %v; want an error and no text", out, err)
			}
		})
	}
}

func TestErrorsHideKeyAndAnswer(t *testing.T) {
	for name, c := range map[string]struct{ contentType, answer string }{
		"JSON": {"application/json", `{"error":{"message":"Incorrect API key provided: ` + apiKey + `","type":"x","code":"invalid_api_key"}}`},
		"HTML": {"text/html", `<html>bad key ` + apiKey + `</html>`},
	} {
		t.Run(name, func(t *testing.T) {
			fakeProvider(t, 401, c.contentType, c.answer)
			_, err := subject(t)
			if err == nil {
				t.Fatal("no error")
			}
			if s := err.Error(); strings.Contains(s, apiKey) || strings.Contains(s, "bad key") || strings.Contains(s, "Incorrect") {
				t.Errorf("error carries the answer: %v", s)
			}
			if !strings.Contains(err.Error(), "401") {
				t.Errorf("error = %v, want the status", err)
			}
		})
	}

	t.Run("key that cannot be a header", func(t *testing.T) {
		_, name := fakeProvider(t, 200, "application/json", completion(`"stop"`, `"x"`))
		viper.Set("ai.providers."+name+".api_key", apiKey+"\n")
		_, err := subject(t)
		if err == nil || strings.Contains(err.Error(), apiKey) {
			t.Errorf("error = %v", err)
		}
	})
}

func TestCancelledContext(t *testing.T) {
	fakeProvider(t, 200, "application/json", completion(`"stop"`, `"x"`))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := TranslateEmailBody(ctx, "a", "zh"); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestMissingConfig(t *testing.T) {
	for name, c := range map[string]struct {
		set  map[string]string
		want string
	}{
		"nothing":       {nil, "ai.providers.openai.api_key is required"},
		"no model":      {map[string]string{"ai.providers.openai.api_key": apiKey}, "ai.providers.openai.model is required"},
		"other default": {map[string]string{"ai.default": "deepseek"}, "ai.providers.deepseek.api_key is required"},
		"bad base_url": {map[string]string{
			"ai.providers.openai.api_key": apiKey, "ai.providers.openai.model": "m",
			"ai.providers.openai.base_url": "http://bad host",
		}, "ai.providers.openai.base_url"},
	} {
		t.Run(name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			for k, v := range c.set {
				viper.Set(k, v)
			}
			// Twice: a failure must not be remembered as anything else.
			for range 2 {
				if _, err := subject(t); err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("error = %v, want %q", err, c.want)
				}
			}
		})
	}
}

func TestConfigIsReadOnEachCall(t *testing.T) {
	got, name := fakeProvider(t, 200, "application/json", completion(`"stop"`, `"x"`))
	if _, err := subject(t); err != nil {
		t.Fatal(err)
	}
	viper.Set("ai.providers."+name+".model", "another-model")
	if _, err := subject(t); err != nil {
		t.Fatal(err)
	}
	if got.Body.Model != "another-model" {
		t.Errorf("model = %q, want another-model", got.Body.Model)
	}
}

func TestNoEnvironmentVariables(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-from-env")
	t.Setenv("OPENAI_ORG_ID", "org-from-env")
	t.Setenv("OPENAI_PROJECT_ID", "proj-from-env")

	t.Run("configured provider", func(t *testing.T) {
		got, name := fakeProvider(t, 200, "application/json", completion(`"stop"`, `"x"`))
		t.Setenv("AI_"+strings.ToUpper(name)+"_API_KEY", "sk-from-env")
		t.Setenv("AI_"+strings.ToUpper(name)+"_BASE_URL", "http://127.0.0.1:1")
		if _, err := subject(t); err != nil {
			t.Fatal(err)
		}
		if h := got.Header; h.Get("Authorization") != "Bearer "+apiKey || h.Get("OpenAI-Organization") != "" || h.Get("OpenAI-Project") != "" {
			t.Errorf("headers = %v", h)
		}
	})

	t.Run("local provider without a key", func(t *testing.T) {
		got, name := fakeProvider(t, 200, "application/json", completion(`"stop"`, `"x"`))
		viper.Set("ai.providers."+name+".api_key", "")
		if _, err := subject(t); err != nil {
			t.Fatal(err)
		}
		if a := got.Header.Get("Authorization"); a != "" {
			t.Errorf("Authorization = %q, want none", a)
		}
	})
}

func TestConcurrentCalls(t *testing.T) {
	t.Run("answers", func(t *testing.T) {
		fakeProvider(t, 200, "application/json", completion(`"stop"`, `"x"`))
		concurrently(t, func(err error) bool { return err == nil })
	})
	t.Run("missing config", func(t *testing.T) {
		viper.Reset()
		concurrently(t, func(err error) bool { return err != nil })
	})
}

func concurrently(t *testing.T, ok func(error) bool) {
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("panic: %v", p)
				}
			}()
			if _, err := TranslateEmailSubject(context.Background(), "a", "zh"); !ok(err) {
				t.Errorf("error = %v", err)
			}
		})
	}
	wg.Wait()
}
