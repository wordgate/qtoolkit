// Package mailtest receives the mails that a service sends with package mail in a test.
//
//	mailtest.Configure(t)
//	// ... the service mails a code to ann@example.com ...
//	code := mailtest.Next(t, "ann@example.com").Code()
package mailtest

import (
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/textproto"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
)

// Mail is a mail without attachments as it was sent, decoded.
type Mail struct{ Subject, Body string }

var sixDigits = regexp.MustCompile(`\b\d{6}\b`)

// Code returns the first six-digit number in the body, or "".
func (m Mail) Code() string { return sixDigits.FindString(m.Body) }

// Configure sets mail.* in viper to a server of this run. It is the same server for
// every test: package mail reads its configuration once.
func Configure(t testing.TB) {
	t.Helper()
	ln, err := listen()
	if err != nil {
		t.Fatalf("mailtest: %v", err)
	}
	viper.Set("mail.send_from", "service@mail.test")
	viper.Set("mail.smtp_host", "127.0.0.1")
	viper.Set("mail.smtp_port", ln.Addr().(*net.TCPAddr).Port)
}

// Next returns the next mail to this address that no test has read yet. A service
// mails in the background, so it waits up to 5 seconds; then the test fails.
func Next(t testing.TB, to string) Mail {
	t.Helper()
	select {
	case m := <-inbox(to):
		return m
	case <-time.After(5 * time.Second):
		t.Fatalf("mailtest: no mail to %s", to)
		return Mail{}
	}
}

var inboxes sync.Map // address -> chan Mail

func inbox(to string) chan Mail {
	c, _ := inboxes.LoadOrStore(to, make(chan Mail, 100))
	return c.(chan Mail)
}

var listen = sync.OnceValues(func() (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go receive(textproto.NewConn(conn))
		}
	}()
	return ln, nil
})

// receive is as much of an SMTP server as package mail needs.
func receive(c *textproto.Conn) {
	defer c.Close()
	_ = c.PrintfLine("220 ready")
	var to []string
	for {
		line, err := c.ReadLine()
		if err != nil {
			return
		}
		if addr, ok := strings.CutPrefix(line, "RCPT TO:<"); ok {
			to = append(to, strings.TrimSuffix(addr, ">"))
		}
		if line != "DATA" {
			_ = c.PrintfLine("250 ok")
			continue
		}
		_ = c.PrintfLine("354 go on")
		m, err := parse(c.DotReader())
		if err != nil {
			_ = c.PrintfLine("554 %v", err)
			return
		}
		for _, addr := range to {
			inbox(addr) <- m
		}
		to = nil
		_ = c.PrintfLine("250 ok")
	}
}

func parse(r io.Reader) (Mail, error) {
	m, err := netmail.ReadMessage(r)
	if err != nil {
		return Mail{}, err
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if err != nil {
		return Mail{}, err
	}
	body, err := io.ReadAll(quotedprintable.NewReader(m.Body))
	return Mail{subject, string(body)}, err
}
