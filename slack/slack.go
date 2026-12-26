// Package slack sends messages to Slack through incoming webhooks and the Web
// API, and verifies the requests Slack sends back.
//
//	slack.Send("alert", "Server is down!")
//
// Keys: slack.webhooks.<name> and slack.bot_token.
package slack

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/spf13/viper"
)

// Errors
var (
	ErrNoWebhookURL = errors.New("slack: webhook URL not configured")
	ErrEmptyMessage = errors.New("slack: message content is empty")
	ErrSendFailed   = errors.New("slack: failed to send message")
)

// maxTextLength is where Slack truncates a text field.
const (
	maxTextLength    = 40000
	truncationSuffix = "\n...[truncated]"
)

// Config holds Slack module configuration.
type Config struct {
	Webhooks map[string]string `yaml:"webhooks"`  // webhook name -> URL
	BotToken string            `yaml:"bot_token"` // bot token for the Web API (xoxb-...)
}

var (
	globalConfig *Config
	configMux    sync.Mutex
	httpClient   = &http.Client{Timeout: 10 * time.Second}
)

func getConfig() *Config {
	configMux.Lock()
	defer configMux.Unlock()
	if globalConfig == nil {
		globalConfig = &Config{
			Webhooks: viper.GetStringMapString("slack.webhooks"),
			BotToken: viper.GetString("slack.bot_token"),
		}
	}
	return globalConfig
}

// SetConfig replaces the configuration read from viper.
func SetConfig(cfg *Config) {
	configMux.Lock()
	defer configMux.Unlock()
	globalConfig = cfg
}

// Send posts text to the webhook named channel.
func Send(channel, text string) error {
	webhook := getConfig().Webhooks[channel]
	if webhook == "" {
		return fmt.Errorf("%w: channel %q", ErrNoWebhookURL, channel)
	}
	if text == "" {
		return ErrEmptyMessage
	}
	body, err := json.Marshal(map[string]string{"text": truncateText(text)})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSendFailed, err)
	}

	// The webhook URL is a credential, and net/url and net/http quote it in
	// their errors. A parse error quotes pieces of it even when unwrapped.
	if _, err := url.Parse(webhook); err != nil {
		return fmt.Errorf("%w: slack.webhooks.%s is not a valid URL", ErrSendFailed, channel)
	}
	resp, err := httpClient.Post(webhook, "application/json", bytes.NewReader(body))
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("%w: channel %q: %w", ErrSendFailed, channel, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: channel %q: status %d", ErrSendFailed, channel, resp.StatusCode)
	}
	return nil
}

// Sendf is Send with formatting.
func Sendf(channel, format string, args ...any) error {
	return Send(channel, fmt.Sprintf(format, args...))
}

// IsConfigured reports whether the channel has a webhook URL.
func IsConfigured(channel string) bool {
	return getConfig().Webhooks[channel] != ""
}

// truncateText cuts s to Slack's limit, in runes, and marks the cut.
func truncateText(s string) string {
	runes := []rune(s)
	if len(runes) <= maxTextLength {
		return s
	}
	return string(runes[:maxTextLength-len(truncationSuffix)]) + truncationSuffix
}
