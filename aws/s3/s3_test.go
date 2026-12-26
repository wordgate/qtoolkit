package s3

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

// fakeS3 configures the module against a local server that answers with answer.
func fakeS3(t *testing.T, answer http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	hits := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_S3", server.URL)

	viper.Reset()
	viper.Set("aws.region", "us-east-1")
	viper.Set("aws.access_key", "YOUR_AWS_ACCESS_KEY")
	viper.Set("aws.secret_key", "YOUR_AWS_SECRET_KEY")
	viper.Set("aws.s3.bucket", "bucket")
	viper.Set("aws.s3.url_prefix", "https://cdn.example.com/")
	clientOnce, initErr = sync.Once{}, nil
	return hits
}

func TestUpload(t *testing.T) {
	var path, body string
	fakeS3(t, func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		path, body = r.Method+" "+r.URL.Path, string(b)
	})

	url, err := UploadBytes("/users/1/a.txt", []byte("hello"))
	if err != nil || url != "https://cdn.example.com/users/1/a.txt" {
		t.Fatalf("url = %q, err = %v", url, err)
	}
	if path != "PUT /bucket/users/1/a.txt" || !strings.Contains(body, "hello") {
		t.Fatalf("server got %q %q", path, body)
	}
}

func TestUpload_MissingKey(t *testing.T) {
	for _, tc := range []struct{ unset, want string }{
		{"aws.s3.url_prefix", "aws.s3.url_prefix is required"},
		{"aws.s3.bucket", "aws.s3.bucket is required"},
		{"aws.region", "aws.s3.region is required"},
		{"aws.access_key", "aws.s3.access_key is required"},
		{"aws.secret_key", "aws.s3.secret_key is required"},
	} {
		t.Run(tc.unset, func(t *testing.T) {
			hits := fakeS3(t, func(http.ResponseWriter, *http.Request) {})
			viper.Set(tc.unset, "")

			url, err := Upload("a.txt", strings.NewReader("x"))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("url = %q, err = %v; want %q", url, err, tc.want)
			}
			if hits.Load() != 0 {
				t.Errorf("uploaded before the error")
			}
		})
	}
}

func TestUpload_GivesUpOnSilentServer(t *testing.T) {
	gate := make(chan struct{})
	fakeS3(t, func(http.ResponseWriter, *http.Request) { <-gate })
	t.Cleanup(func() { close(gate) }) // runs before the server's Close
	old := uploadTimeout
	uploadTimeout = 200 * time.Millisecond
	t.Cleanup(func() { uploadTimeout = old })

	done := make(chan error, 1)
	go func() {
		_, err := UploadBytes("a.txt", []byte("x"))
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
