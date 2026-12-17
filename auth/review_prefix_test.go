package auth

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Security review: spaces are trimmed after the prefix has been put in front, so with
// a prefix " ann@x" is another account than "ann@x" (without one it is the same). In
// the flows that pass the typed address, such as sign-up, each number of spaces has
// its own five codes an hour and its own checks, for one mailbox.
func TestReview_LeadingSpacesMakeNewAccountsWithAPrefix(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		for name, c := range map[string]*Codes{"no prefix": newCodes(t, e), "prefix": newCodes(t, e).WithPrefix("brand:")} {
			t.Run(name, func(t *testing.T) {
				email, issued := uniq("ann")+"@example.com", 0
				for i := range 4 * issuePerAcct {
					if _, err := c.Issue(context.Background(), strings.Repeat(" ", i)+email, uniq("ip")); err == nil {
						issued++
					}
				}
				assert.Equal(t, issuePerAcct, issued, "codes issued for one mailbox")
			})
		}
	})
}
