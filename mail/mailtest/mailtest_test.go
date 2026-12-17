package mailtest_test

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/wordgate/qtoolkit/mail"
	"github.com/wordgate/qtoolkit/mail/mailtest"
)

func send(t *testing.T, m mail.Message) {
	t.Helper()
	if err := mail.Send(context.Background(), &m); err != nil {
		t.Fatal(err)
	}
}

func TestNext_ByAddressInOrder(t *testing.T) {
	mailtest.Configure(t)
	if err := mail.Config("mail").Check(); err != nil {
		t.Fatal(err)
	}
	send(t, mail.Message{To: "ann@example.com", Subject: "1", Body: "x"})
	send(t, mail.Message{To: "bob@example.com", Subject: "2", Body: "x", Cc: []string{"cleo@example.com"}})
	mailtest.Configure(t) // the next test: the same server
	send(t, mail.Message{To: "ann@example.com", Subject: "3", Body: "x"})

	for _, want := range []struct{ to, subject string }{
		{"cleo@example.com", "2"}, {"bob@example.com", "2"}, {"ann@example.com", "1"}, {"ann@example.com", "3"},
	} {
		if got := mailtest.Next(t, want.to).Subject; got != want.subject {
			t.Errorf("%s got %q, want %q", want.to, got, want.subject)
		}
	}
}

// What was sent, not how it travels: long lines, "=", a line that starts with a
// dot and text that is not ASCII are encoded on the way.
func TestNext_Decoded(t *testing.T) {
	mailtest.Configure(t)
	link := "https://example.com/join?token=" + strings.Repeat("Ab3-", 40)
	body := "Grüße, 小林\n.\n" + link + "\n"
	send(t, mail.Message{To: "dan@example.com", Subject: "Ihr Zugang für 小林", Body: body})
	got := mailtest.Next(t, "dan@example.com")
	if got.Subject != "Ihr Zugang für 小林" {
		t.Errorf("subject %q", got.Subject)
	}
	if strings.ReplaceAll(got.Body, "\r\n", "\n") != body {
		t.Errorf("body %q", got.Body)
	}
}

func TestCode(t *testing.T) {
	for body, want := range map[string]string{
		"Order 12345678. Your code is 012345.": "012345",
		"<b>654321</b>":                        "654321",
		"no code, 12345":                       "",
	} {
		if got := (mailtest.Mail{Body: body}).Code(); got != want {
			t.Errorf("%q: got %q, want %q", body, got, want)
		}
	}
}

type recorder struct {
	testing.TB
	said string
}

func (r *recorder) Helper() {}
func (r *recorder) Fatalf(format string, args ...any) {
	r.said = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func TestNext_NoMailFails(t *testing.T) {
	r := &recorder{TB: t}
	done := make(chan struct{})
	go func() { defer close(done); mailtest.Next(r, "nobody@example.com") }()
	<-done
	if !strings.Contains(r.said, "nobody@example.com") {
		t.Errorf("said %q", r.said)
	}
}
