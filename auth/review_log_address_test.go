package auth

import (
	"bufio"
	"context"
	"net"
	"net/smtp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusingMailServer speaks SMTP and refuses every recipient, in the words of Postfix.
func refusingMailServer(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				say := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
				say("220 mx ESMTP")
				for in := bufio.NewScanner(c); in.Scan(); {
					if to, ok := strings.CutPrefix(in.Text(), "RCPT TO:"); ok {
						say("550 5.1.1 " + to + ": Recipient address rejected: User unknown")
					} else {
						say("250 ok")
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

// Security review: SendCode logs the error of mail as it is, and mail servers repeat
// the address in theirs. The README says the log line is without the address.
func TestReview_AddressOfAFailedMailIsLogged(t *testing.T) {
	forEachRedis(t, func(t *testing.T, e redisEnv) {
		l := newLoginEnv(t, e)
		out, server := logs(t), refusingMailServer(t)
		l.mailFn = func(_ context.Context, to, code string) error {
			return smtp.SendMail(server, nil, "login@example.com", []string{to}, []byte("Your code: "+code))
		}
		require.Equal(t, 200, l.post("/auth/code", `{"email":"ann@example.com"}`).Code)
		require.Eventually(t, func() bool { return strings.Contains(out.String(), "failed") }, 3*time.Second, 10*time.Millisecond)
		assert.NotContains(t, out.String(), l.email)
	})
}
