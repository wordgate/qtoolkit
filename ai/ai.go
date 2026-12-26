// Package ai translates the text of emails with an OpenAI-compatible chat model.
//
//	subject, err := ai.TranslateEmailSubject(ctx, "Your order", "zh")
//	body, err := ai.TranslateEmailBody(ctx, html, "ja", ai.TranslateWithStyle("formal"))
//
// The provider is named by ai.default ("openai" if empty) and configured under
// ai.providers.<name>. Both are read on each call.
package ai

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/spf13/viper"
)

// TranslateOption adjusts one translation.
type TranslateOption func(*translation)

// TranslateWithStyle sets the style: formal, casual, technical, marketing,
// academic, creative, concise, friendly or professional.
func TranslateWithStyle(style string) TranslateOption {
	return func(t *translation) { t.style = style }
}

type translation struct {
	rules       string
	style       string
	purpose     string
	context     string
	temperature float64
}

// TranslateEmailSubject translates a subject line, formally unless told otherwise.
func TranslateEmailSubject(ctx context.Context, subject, targetLang string, opts ...TranslateOption) (string, error) {
	return translate(ctx, subject, targetLang, translation{
		style:       "formal",
		context:     "Email subject line. Keep it concise and professional.",
		temperature: 0.2,
	}, opts)
}

// TranslateEmailBody translates an HTML body and keeps its tags, template
// variables and links.
func TranslateEmailBody(ctx context.Context, body, targetLang string, opts ...TranslateOption) (string, error) {
	return translate(ctx, body, targetLang, translation{
		rules:       templateRules,
		style:       "professional",
		purpose:     "\n\nPURPOSE: Optimized for email communication. Clear subject matter, scannable content.",
		context:     "E-commerce email notification. Maintain professional tone.",
		temperature: 0.3,
	}, opts)
}

const templateRules = `

TEMPLATE PRESERVATION RULES (CRITICAL):
1. PRESERVE EXACTLY as-is (do not translate or modify):
   • HTML tags: <div>, <p>, <span>, <a href="...">, etc.
   • Template variables: {{.Name}}, {{.OrderID}}, ${variable}, {name}, %s, etc.
   • URLs: https://..., http://...
   • Email addresses: user@example.com
   • Code snippets and technical identifiers
2. Only process the human-readable text content
3. Maintain original structure and formatting`

var styles = map[string]string{
	"formal":       "Use formal, professional language suitable for business communication.",
	"casual":       "Use casual, conversational language.",
	"technical":    "Use precise technical terminology. Be accurate and specific.",
	"marketing":    "Use engaging, persuasive marketing language. Make it compelling.",
	"academic":     "Use academic language with proper structure and citations format.",
	"creative":     "Use creative, expressive language. Be imaginative.",
	"concise":      "Be extremely concise. Every word must count.",
	"friendly":     "Use warm, friendly language that builds rapport.",
	"professional": "Use professional language that conveys expertise and reliability.",
}

// languageNames gives the model a name instead of a code.
var languageNames = map[string]string{
	"en":    "English",
	"zh":    "Simplified Chinese (简体中文)",
	"zh-TW": "Traditional Chinese (繁體中文)",
	"ja":    "Japanese (日本語)",
	"ko":    "Korean (한국어)",
	"es":    "Spanish (Español)",
	"fr":    "French (Français)",
	"de":    "German (Deutsch)",
	"it":    "Italian (Italiano)",
	"pt":    "Portuguese (Português)",
	"ru":    "Russian (Русский)",
	"ar":    "Arabic (العربية)",
	"th":    "Thai (ไทย)",
	"vi":    "Vietnamese (Tiếng Việt)",
	"id":    "Indonesian (Bahasa Indonesia)",
	"ms":    "Malay (Bahasa Melayu)",
	"nl":    "Dutch (Nederlands)",
	"pl":    "Polish (Polski)",
	"tr":    "Turkish (Türkçe)",
	"uk":    "Ukrainian (Українська)",
	"he":    "Hebrew (עברית)",
	"hi":    "Hindi (हिन्दी)",
}

func translate(ctx context.Context, text, targetLang string, t translation, opts []TranslateOption) (string, error) {
	for _, opt := range opts {
		opt(&t)
	}
	lang, ok := languageNames[targetLang]
	if !ok {
		lang = targetLang
	}

	system := "You are an expert content specialist. Your task is to translate to " + lang + ".\n" + t.rules
	if style, ok := styles[t.style]; ok {
		system += "\n\nSTYLE: " + style
	}
	system += t.purpose + "\n\nCONTEXT: " + t.context +
		"\n\nRespond with ONLY the processed text. No explanations, no quotes around the result."

	return complete(ctx, system, "Translate:\n\n"+text, t.temperature)
}

// complete asks the default provider for one answer and returns it only if the
// model finished it.
func complete(ctx context.Context, system, user string, temperature float64) (string, error) {
	name := viper.GetString("ai.default")
	if name == "" {
		name = "openai"
	}
	key := "ai.providers." + name + "."
	apiKey := viper.GetString(key + "api_key")
	baseURL := viper.GetString(key + "base_url")
	model := viper.GetString(key + "model")

	local := strings.Contains(baseURL, "localhost") || strings.Contains(baseURL, "127.0.0.1")
	if apiKey == "" && !local {
		return "", fmt.Errorf("ai: %sapi_key is required", key)
	}
	if model == "" {
		return "", fmt.Errorf("ai: %smodel is required", key)
	}

	// The SDK takes the key, organization and project from the environment
	// unless each is set or removed here.
	options := []option.RequestOption{
		option.WithHeaderDel("OpenAI-Organization"),
		option.WithHeaderDel("OpenAI-Project"),
	}
	if apiKey == "" {
		options = append(options, option.WithHeaderDel("Authorization"))
	} else {
		options = append(options, option.WithAPIKey(apiKey))
	}
	if baseURL != "" {
		// The SDK ends the process on a URL it cannot parse, and drops the
		// last path segment of one without a trailing slash.
		if _, err := url.Parse(baseURL); err != nil {
			return "", fmt.Errorf("ai: %sbase_url is not a valid URL", key)
		}
		options = append(options, option.WithBaseURL(strings.TrimSuffix(baseURL, "/")+"/"))
	}
	// An error answer that is not JSON loses its status inside the SDK.
	var status int
	options = append(options, option.WithMiddleware(func(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
		resp, err := next(r)
		if resp != nil {
			status = resp.StatusCode
		}
		return resp, err
	}))

	resp, err := openai.NewClient(options...).Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
		Model:       openai.F(openai.ChatModel(model)),
		Temperature: openai.F(temperature),
		Messages: openai.F([]openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(system),
			openai.UserMessage(user),
		}),
	})
	// The SDK's error quotes the answer, which can repeat the key or the mail.
	if status >= 400 {
		return "", fmt.Errorf("ai: provider %s: status %d", name, status)
	}
	if err != nil {
		return "", fmt.Errorf("ai: provider %s: %w", name, err)
	}

	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("ai: provider %s: no answer", name)
	}
	choice := resp.Choices[0]
	if choice.FinishReason != openai.ChatCompletionChoicesFinishReasonStop {
		return "", fmt.Errorf("ai: provider %s: unfinished answer (finish_reason %q)", name, choice.FinishReason)
	}
	// Content of another type than a string is left in the raw JSON.
	content := choice.Message.Content
	if content == "" || choice.Message.JSON.Content.IsInvalid() {
		return "", fmt.Errorf("ai: provider %s: answer has no text", name)
	}
	return content, nil
}
