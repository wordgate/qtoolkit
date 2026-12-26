package unred

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	// Only the transport is swapped: the rest of the client is what production runs.
	old := httpClient.Transport
	httpClient.Transport = server.Client().Transport
	t.Cleanup(func() { httpClient.Transport = old })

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
		got = append(got, r.Method+" "+r.URL.Path+" "+r.Header.Get("X-Secret-Key")+" "+r.Header.Get("Content-Type")+" "+string(body))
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
		`PUT /s/a YOUR_SECRET_KEY application/json {"target_url":"https://example.com","expire_at":42}`,
		`DELETE /s/a YOUR_SECRET_KEY application/json `,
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

// Go sends X-Secret-Key on to wherever a redirect points.
func TestRedirectIsNotFollowed(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		for name, call := range calls {
			t.Run(name+" "+http.StatusText(status), func(t *testing.T) {
				var leaked atomic.Value
				other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					leaked.Store(r.Header.Get("X-Secret-Key"))
					io.WriteString(w, `{"success":true}`)
				}))
				t.Cleanup(other.Close)
				fakeAPI(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Location", other.URL)
					w.WriteHeader(status)
					io.WriteString(w, `{"success":true}`)
				})

				_, err := call()
				if err == nil || !strings.Contains(err.Error(), http.StatusText(status)) {
					t.Errorf("err = %v", err)
				}
				if key := leaked.Load(); key != nil {
					t.Errorf("the other host was called, with key %q", key)
				}
			})
		}
	}
}

var byPath = map[string]func(path string) error{
	"CreateLink": func(path string) error { _, err := CreateLink(path, "https://example.com", 0); return err },
	"DeleteLink": func(path string) error { _, err := DeleteLink(path); return err },
}

func TestPathIsSentAsWritten(t *testing.T) {
	for _, path := range []string{"/s/a?b=1", "/s/a#b", "/s/100%", "/s/a%2Fb", "/s/%2e%2e/x", "/s/a b", "/s/..."} {
		for name, call := range byPath {
			t.Run(name+" "+path, func(t *testing.T) {
				var got, query string
				fakeAPI(t, func(w http.ResponseWriter, r *http.Request) {
					got, query = r.URL.Path, r.URL.RawQuery
					io.WriteString(w, `{"success":true}`)
				})

				if err := call(path); err != nil || got != path || query != "" {
					t.Errorf("server got path %q query %q, err = %v", got, query, err)
				}
			})
		}
	}
}

// A server or a proxy resolves dot segments, which names another link.
func TestPathIsRefused(t *testing.T) {
	for _, path := range []string{"..", "/s/..", "/s/../a", "./a", "/s/.", "/s/a\nb", "/s/a\x7f", "/s/a\u0085"} {
		for name, call := range byPath {
			t.Run(name+" "+strconv.Quote(path), func(t *testing.T) {
				hits := fakeAPI(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"success":true}`) })

				err := call(path)
				if err == nil || !strings.Contains(err.Error(), "path") || hits.Load() != 0 {
					t.Errorf("err = %v, requests = %d", err, hits.Load())
				}
			})
		}
	}
}
