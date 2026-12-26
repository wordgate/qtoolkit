package ssm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/viper"
)

// fakeSSM configures the module against a local server that answers with answer.
func fakeSSM(t *testing.T, answer http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	hits := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_SSM", server.URL)

	viper.Reset()
	viper.Set("aws.region", "us-east-1")
	viper.Set("aws.access_key", "YOUR_AWS_ACCESS_KEY")
	viper.Set("aws.secret_key", "YOUR_AWS_SECRET_KEY")
	clientOnce, initErr = sync.Once{}, nil
	return hits
}

func TestGetParameter(t *testing.T) {
	var body string
	fakeSSM(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		io.WriteString(w, `{"Parameter":{"Name":"/app/key","Value":"v"}}`)
	})

	value, err := GetParameter("/app/key")
	if err != nil || value != "v" {
		t.Fatalf("value = %q, err = %v", value, err)
	}
	if !strings.Contains(body, `"WithDecryption":true`) {
		t.Fatalf("request = %s", body)
	}
}

func TestGetParameter_NotFound(t *testing.T) {
	fakeSSM(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"__type":"ParameterNotFound"}`)
	})

	_, err := GetParameter("/app/key")
	if err == nil || !strings.Contains(err.Error(), "/app/key") {
		t.Fatalf("err = %v", err)
	}
}

func TestGetParameter_MissingKey(t *testing.T) {
	for _, tc := range []struct{ unset, want string }{
		{"aws.region", "aws.ssm.region is required"},
		{"aws.access_key", "aws.ssm.access_key is required"},
		{"aws.secret_key", "aws.ssm.secret_key is required"},
	} {
		t.Run(tc.unset, func(t *testing.T) {
			hits := fakeSSM(t, func(http.ResponseWriter, *http.Request) {})
			viper.Set(tc.unset, "")

			_, err := GetParameter("/app/key")
			if err == nil || !strings.Contains(err.Error(), tc.want) || hits.Load() != 0 {
				t.Errorf("err = %v, requests = %d; want %q", err, hits.Load(), tc.want)
			}
		})
	}
}

func TestGetParameter_GivesUpOnSilentServer(t *testing.T) {
	gate := make(chan struct{})
	fakeSSM(t, func(http.ResponseWriter, *http.Request) { <-gate })
	t.Cleanup(func() { close(gate) }) // runs before the server's Close
	old := getTimeout
	getTimeout = 200 * time.Millisecond
	t.Cleanup(func() { getTimeout = old })

	done := make(chan error, 1)
	go func() {
		_, err := GetParameter("/app/key")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for the server")
	}
}
