package godaddy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

// fake answers every request with answer and records the request lines as sent, before any decoding.
func fake(t *testing.T, answer string) *[]string {
	t.Helper()
	requests := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests = append(*requests, r.Method+" "+r.RequestURI)
		w.Write([]byte(answer))
	}))
	t.Cleanup(server.Close)
	viper.Set("godaddy.base_url", server.URL)
	return requests
}

func TestPathIsEscaped(t *testing.T) {
	requests := fake(t, `[{"data":"192.0.2.1"}]`)

	DomainAddARecord("a.com/x?y", "www", "192.0.2.1")
	DomainDelARecord("a.com", "../../x")
	DomainGetARecord("a.com#f", "a b?c")

	want := []string{
		"PATCH /v1/domains/a.com%2Fx%3Fy/records",
		"DELETE /v1/domains/a.com/records/A/..%2F..%2Fx",
		"GET /v1/domains/a.com%23f/records/A/a%20b%3Fc",
	}
	if strings.Join(*requests, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(*requests, "\n"), strings.Join(want, "\n"))
	}
}

func TestDotSegmentsAreRefused(t *testing.T) {
	requests := fake(t, `[{"data":"192.0.2.1"}]`)

	for _, bad := range []string{"", ".", ".."} {
		errs := map[string]error{
			"add, domain":    DomainAddARecord(bad, "www", "192.0.2.1"),
			"delete, domain": DomainDelARecord(bad, "www"),
			"delete, name":   DomainDelARecord("a.com", bad),
		}
		_, errs["get, domain"] = DomainGetARecord(bad, "www")
		_, errs["get, name"] = DomainGetARecord("a.com", bad)
		for call, err := range errs {
			if err == nil {
				t.Errorf("%s %q: no error", call, bad)
			}
		}
	}
	if len(*requests) != 0 {
		t.Errorf("sent: %v", *requests)
	}
}

func TestGetARecordWithoutRecordIsAnError(t *testing.T) {
	for name, answer := range map[string]string{"empty list": `[]`, "not JSON": `SECRET`} {
		t.Run(name, func(t *testing.T) {
			fake(t, answer)
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("panic: %v", p)
				}
			}()

			data, err := DomainGetARecord("a.com", "www")

			if err == nil || data != "" {
				t.Fatalf("got %q, %v; want an error", data, err)
			}
			if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "'S'") {
				t.Errorf("error carries the answer: %v", err)
			}
		})
	}
}
