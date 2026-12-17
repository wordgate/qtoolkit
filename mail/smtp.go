package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/gomail.v2"
)

// smtpDialTimeout bounds the connect alone; the context bounds the whole session.
const smtpDialTimeout = 10 * time.Second

// smtpServer is one configured SMTP server. gomail writes the message, but its own
// dialer takes no context and waits without end for a server that stops answering.
type smtpServer struct {
	host               string
	port               int
	username, password string // both empty: no login
	tls                bool   // TLS from the first byte (port 465); otherwise STARTTLS when offered
}

// send delivers m in a session of its own. When ctx ends, the connection is closed
// and the error is that of ctx. A server that had the whole message by then may
// still deliver it.
func (s *smtpServer) send(ctx context.Context, m *gomail.Message) error {
	err := s.session(ctx, m)
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("mail: %w", ctx.Err())
	}
	return err
}

func (s *smtpServer) session(ctx context.Context, m *gomail.Message) error {
	d := net.Dialer{Timeout: smtpDialTimeout}
	tcp, err := d.DialContext(ctx, "tcp", net.JoinHostPort(s.host, strconv.Itoa(s.port)))
	if err != nil {
		return err
	}
	defer tcp.Close()
	// closing the connection ends whatever read or write is waiting on it
	defer context.AfterFunc(ctx, func() { _ = tcp.Close() })()

	conn := tcp
	if s.tls {
		conn = tls.Client(tcp, &tls.Config{ServerName: s.host})
	}
	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return err
	}
	if ok, _ := c.Extension("STARTTLS"); ok && !s.tls {
		if err := c.StartTLS(&tls.Config{ServerName: s.host}); err != nil {
			return err
		}
	}
	// The answer without STARTTLS may come from somebody in between, who would then read
	// the password and the mail.
	if _, encrypted := c.TLSConnectionState(); s.username != "" && !encrypted && !s.local() {
		return errors.New("mail: the server offers no encryption, nothing was sent")
	}
	if ok, offered := c.Extension("AUTH"); ok && s.username != "" {
		if err := c.Auth(s.auth(offered)); err != nil {
			return err
		}
	}
	err = gomail.Send(gomail.SendFunc(func(from string, to []string, msg io.WriterTo) error {
		if err := c.Mail(from); err != nil {
			return err
		}
		for _, addr := range to {
			if err := c.Rcpt(addr); err != nil {
				return err
			}
		}
		w, err := c.Data()
		if err != nil {
			return err
		}
		if _, err := msg.WriteTo(w); err != nil {
			return err // without the final dot: the server must not deliver half a message
		}
		return w.Close()
	}), m)
	if err != nil {
		return err
	}
	_ = c.Quit() // the message is accepted, nothing after that makes it a failure
	return nil
}

// local reports whether the server is this machine.
func (s *smtpServer) local() bool {
	return s.host == "localhost" || net.ParseIP(s.host).IsLoopback()
}

// auth picks the mechanism: CRAM-MD5, else PLAIN, else LOGIN.
func (s *smtpServer) auth(offered string) smtp.Auth {
	switch {
	case strings.Contains(offered, "CRAM-MD5"):
		return smtp.CRAMMD5Auth(s.username, s.password)
	case strings.Contains(offered, "LOGIN") && !strings.Contains(offered, "PLAIN"):
		return &loginAuth{s}
	default:
		return smtp.PlainAuth("", s.username, s.password, s.host)
	}
}

// loginAuth is the LOGIN mechanism, which net/smtp does not have.
type loginAuth struct{ s *smtpServer }

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }

func (a *loginAuth) Next(challenge []byte, more bool) ([]byte, error) {
	switch {
	case !more:
		return nil, nil
	case strings.EqualFold(string(challenge), "Username:"):
		return []byte(a.s.username), nil
	case strings.EqualFold(string(challenge), "Password:"):
		return []byte(a.s.password), nil
	}
	return nil, errors.New("mail: the server asked for something else than user name and password")
}
