package auth

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// Security review: the README counts attempts per c.ClientIP(). A Gin engine trusts
// every proxy unless it is told otherwise, so ClientIP is whatever the client writes
// in X-Forwarded-For, and the limit per IP (100 logins in 15 minutes, 20 codes an
// hour) counts nothing. The README therefore asks for SetTrustedProxies.

func TestReview_ForwardedForDefeatsTheIPLimit(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e) // sets no X-Forwarded-For trust, as the README asks; without that the test fails
		l.anyone = true        // every address is an account of its own: only the IP limit can stop them
		for _, tc := range []struct {
			path  string
			limit int
			body  string
		}{
			{"/auth/login", limitIP, `{"login":"%s","password":"a wrong one"}`},
			{"/auth/code", issuePerIP, `{"login":"%s"}`},
		} {
			through := func(forwarded func(i int) string) int {
				n, run := 0, uniq("run")
				for i := range tc.limit + 30 {
					var h []string
					if f := forwarded(i); f != "" {
						h = []string{"X-Forwarded-For", f}
					}
					if l.post(tc.path, fmt.Sprintf(tc.body, fmt.Sprintf("%s-%d@example.com", run, i)), h...).Code != http.StatusTooManyRequests {
						n++
					}
				}
				return n
			}
			require.Equal(t, tc.limit, through(func(int) string { return "" }), "control: the limit works without the header")
			if n := through(func(i int) string { return fmt.Sprintf("198.51.100.%d", i) }); n > tc.limit {
				t.Errorf("%s: %d requests for different accounts from one host got through, the limit is %d", tc.path, n, tc.limit)
			}
		}
	})
}
