package slack

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

func resetState() {
	configMux.Lock()
	globalConfig = nil
	configMux.Unlock()
	resetBotUserID()
}

// webhookSecret is the part of a webhook URL that is a credential.
const webhookSecret = "T000/B000/SuperSecretToken"

// fakeWebhook configures channel "ops" to post to a local server and returns
// the text of the last message it got.
func fakeWebhook(t *testing.T, handler http.HandlerFunc) *string {
	t.Helper()
	resetState()
	got := new(string)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Text string `json:"text"`
		}
		json.NewDecoder(r.Body).Decode(&p)
		*got = p.Text
		if handler != nil {
			handler(w, r)
		}
	}))
	t.Cleanup(server.Close)
	SetConfig(&Config{Webhooks: map[string]string{"ops": server.URL + "/services/" + webhookSecret}})
	return got
}

func TestSendAndSendf(t *testing.T) {
	got := fakeWebhook(t, nil)

	if err := Send("ops", "hello"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if *got != "hello" {
		t.Errorf("text = %q, want hello", *got)
	}
	if err := Sendf("ops", "%d down", 3); err != nil {
		t.Fatalf("Sendf: %v", err)
	}
	if *got != "3 down" {
		t.Errorf("text = %q, want %q", *got, "3 down")
	}
}

func TestSend_TruncatesLongMessage(t *testing.T) {
	got := fakeWebhook(t, nil)

	if err := Send("ops", strings.Repeat("界", 40001)); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if n := len([]rune(*got)); n != 40000 || !strings.HasSuffix(*got, "[truncated]") {
		t.Errorf("sent %d runes, want 40000 ending in the truncation mark", n)
	}
}

func TestSend_Refused(t *testing.T) {
	got := fakeWebhook(t, nil)

	if err := Send("other", "x"); !errors.Is(err, ErrNoWebhookURL) {
		t.Errorf("unknown channel: %v, want ErrNoWebhookURL", err)
	}
	if err := Send("ops", ""); !errors.Is(err, ErrEmptyMessage) {
		t.Errorf("empty text: %v, want ErrEmptyMessage", err)
	}
	if *got != "" {
		t.Errorf("something was posted: %q", *got)
	}
}

// The webhook URL is a credential: no failure may repeat any of it.
func TestSend_ErrorsHideWebhookURL(t *testing.T) {
	check := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrSendFailed) {
			t.Fatalf("error = %v, want ErrSendFailed", err)
		}
		for _, part := range []string{"SuperSecret", "/services/", "T000", "B000"} {
			if strings.Contains(err.Error(), part) {
				t.Errorf("error carries the webhook URL: %v", err)
			}
		}
	}

	t.Run("refused connection", func(t *testing.T) {
		resetState()
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		SetConfig(&Config{Webhooks: map[string]string{"ops": server.URL + "/services/" + webhookSecret}})
		check(t, Send("ops", "x"))
	})

	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		fakeWebhook(t, func(http.ResponseWriter, *http.Request) { <-release })
		t.Cleanup(func() { close(release) }) // runs before server.Close
		old := httpClient.Timeout
		httpClient.Timeout = 50 * time.Millisecond
		t.Cleanup(func() { httpClient.Timeout = old })
		check(t, Send("ops", "x"))
	})

	for name, url := range map[string]string{
		"control character":  "https://hooks.slack.com/services/" + webhookSecret + "\n",
		"bad escape":         "https://hooks.slack.com/services/T000/B000/%zzSuperSecret",
		"bad port":           "https://hooks.slack.com:SuperSecret/services/",
		"unsupported scheme": "hooks.slack.com/services/" + webhookSecret,
	} {
		t.Run("unusable URL: "+name, func(t *testing.T) {
			resetState()
			SetConfig(&Config{Webhooks: map[string]string{"ops": url}})
			check(t, Send("ops", "x"))
		})
	}

	t.Run("error status", func(t *testing.T) {
		fakeWebhook(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, "no_service "+r.URL.Path)
		})
		err := Send("ops", "x")
		check(t, err)
		if !strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "no_service") {
			t.Errorf("error = %v, want the status and not the body", err)
		}
	})
}

func TestIsConfigured(t *testing.T) {
	resetState()
	SetConfig(&Config{Webhooks: map[string]string{"ops": "https://example.invalid/x", "empty": ""}})

	for channel, want := range map[string]bool{"ops": true, "empty": false, "none": false} {
		if got := IsConfigured(channel); got != want {
			t.Errorf("IsConfigured(%q) = %v, want %v", channel, got, want)
		}
	}
}

func TestConfigFromViper_Concurrent(t *testing.T) {
	resetState()
	viper.Set("slack.webhooks.ops", "https://example.invalid/x")
	t.Cleanup(viper.Reset)
	t.Cleanup(resetState)

	done := make(chan bool)
	for range 8 {
		go func() { done <- IsConfigured("ops") }()
	}
	for range 8 {
		if !<-done {
			t.Error("webhook from viper not seen")
		}
	}
}

func TestSendDM(t *testing.T) {
	ok := ok200(`{"ok":true,"user":{"id":"U42"},"ts":"1.2"}`)

	t.Run("looks the user up and posts to them", func(t *testing.T) {
		log := fakeSlackScript(t, ok, ok)
		if err := SendDM("a@example.com", "hi"); err != nil {
			t.Fatalf("SendDM: %v", err)
		}
		reqs := log.all()
		if len(reqs) != 2 || reqs[0].Path != "/users.lookupByEmail" || reqs[0].Query["email"] != "a@example.com" {
			t.Fatalf("requests = %+v", reqs)
		}
		if reqs[1].Path != "/chat.postMessage" || reqs[1].Body["channel"] != "U42" || reqs[1].Body["text"] != "hi" {
			t.Errorf("post = %+v", reqs[1])
		}
	})

	t.Run("unknown user", func(t *testing.T) {
		fakeSlackScript(t, ok200(`{"ok":false,"error":"users_not_found"}`))
		if err := SendDM("a@example.com", "hi"); !errors.Is(err, ErrUserNotFound) {
			t.Errorf("error = %v, want ErrUserNotFound", err)
		}
	})

	limited := fakeReply{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"7"}}}
	for name, replies := range map[string][]fakeReply{"on lookup": {limited}, "on post": {ok, limited}} {
		t.Run("rate limited "+name, func(t *testing.T) {
			fakeSlackScript(t, replies...)
			var rl *RateLimitError
			if err := SendDM("a@example.com", "hi"); !errors.As(err, &rl) || rl.RetryAfter != 7*time.Second {
				t.Errorf("error = %v, want RateLimitError after 7s", err)
			}
		})
	}

	t.Run("empty message and no token", func(t *testing.T) {
		resetState()
		SetConfig(&Config{BotToken: "xoxb-test"})
		if err := SendDM("a@example.com", ""); !errors.Is(err, ErrEmptyMessage) {
			t.Errorf("empty: %v", err)
		}
		SetConfig(&Config{})
		if err := SendDM("a@example.com", "hi"); !errors.Is(err, ErrNoBotToken) {
			t.Errorf("no token: %v", err)
		}
	})
}
