package unred

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/spf13/viper"
)

// fakeAPI configures the module against a local server that answers with answer.
func fakeAPI(t *testing.T, answer http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	hits := new(atomic.Int32)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		answer(w, r)
	}))
	t.Cleanup(server.Close)
	old := httpClient
	httpClient = server.Client()
	t.Cleanup(func() { httpClient = old })

	viper.Reset()
	viper.Set("unred.api_endpoint", strings.TrimPrefix(server.URL, "https://")+"/")
	viper.Set("unred.secret_key", "YOUR_SECRET_KEY")
	clientOnce = sync.Once{}
	return hits
}

func TestCreateAndDeleteLink(t *testing.T) {
	var got []string
	fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("X-Secret-Key")+" "+string(body))
		io.WriteString(w, `{"success":true,"url":"https://x.example/s/a"}`)
	})

	created, err := CreateLink("s/a", "https://example.com", 42)
	if err != nil || !created.Success || created.URL != "https://x.example/s/a" {
		t.Fatalf("created = %+v, err = %v", created, err)
	}
	deleted, err := DeleteLink("/s/a")
	if err != nil || !deleted.Success {
		t.Fatalf("deleted = %+v, err = %v", deleted, err)
	}
	want := []string{
		`PUT /s/a YOUR_SECRET_KEY {"target_url":"https://example.com","expire_at":42}`,
		`DELETE /s/a YOUR_SECRET_KEY `,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("server got %q", got)
	}
}

var calls = map[string]func() (message string, err error){
	"CreateLink": func() (string, error) {
		r, err := CreateLink("/s/a", "https://example.com", 0)
		if r == nil {
			return "", err
		}
		return r.Message, err
	},
	"DeleteLink": func() (string, error) {
		r, err := DeleteLink("/s/a")
		if r == nil {
			return "", err
		}
		return r.Message, err
	},
}

func TestMissingKeyIsNamed(t *testing.T) {
	for _, key := range []string{"unred.api_endpoint", "unred.secret_key"} {
		for name, call := range calls {
			t.Run(key+" "+name, func(t *testing.T) {
				hits := fakeAPI(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{}`) })
				viper.Set(key, "")

				_, err := call()
				if err == nil || !strings.Contains(err.Error(), key+" is required") || hits.Load() != 0 {
					t.Errorf("err = %v, requests = %d", err, hits.Load())
				}
			})
		}
	}
}

// The answer's text stays out of the error, which ends up in logs.
func TestErrorNamesTheStatusOnly(t *testing.T) {
	for _, tc := range []struct {
		status        int
		body, message string
	}{
		{403, `{"success":false,"message":"SECRET"}`, "SECRET"},
		{502, `<html>SECRET</html>`, ""},
		{200, `<html>SECRET</html>`, ""},
	} {
		for name, call := range calls {
			t.Run(name+" "+http.StatusText(tc.status), func(t *testing.T) {
				fakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
				})

				message, err := call()
				if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), http.StatusText(tc.status)) {
					t.Errorf("err = %v", err)
				}
				if message != tc.message {
					t.Errorf("message = %q, want %q", message, tc.message)
				}
			})
		}
	}
}
