package mail

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
)

var testCert tls.Certificate

// resetForTest forgets the senders, so that the next send reads viper again.
func resetForTest() { registry = sync.Map{} }

// TestMain makes a certificate for 127.0.0.1 and lets this process trust it, so the
// TLS paths are tested with verification on. Go reads SSL_CERT_FILE on Linux, where
// the tests run.
func TestMain(m *testing.M) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		IsCA:        true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	testCert = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	dir, err := os.MkdirTemp("", "mail")
	if err != nil {
		panic(err)
	}
	file := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		panic(err)
	}
	_ = os.Setenv("SSL_CERT_FILE", file)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// fakeSMTP is a mail server for one session.
type fakeSMTP struct {
	tls      bool   // TLS from the first byte
	startTLS bool   // offers STARTTLS
	auth     string // the AUTH mechanisms it offers
	stallAt  string // says nothing more from the line that starts with this; "CONNECT": from the start
}

// session is what the server saw, sent when the client has hung up.
type session struct {
	lines string // what the client wrote, without STARTTLS and login answers
	tls   bool   // the mail itself came over TLS
	login string // "mechanism user password", if the login was right
}

func (f fakeSMTP) start(t *testing.T) (port int, seen <-chan session) {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ch := make(chan session, 1)
	go func() {
		var s session
		defer func() { ch <- s }()
		if conn, err := ln.Accept(); err == nil {
			defer conn.Close()
			f.serve(conn, &s)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, ch
}

func (f fakeSMTP) serve(conn net.Conn, s *session) {
	secure := func() {
		conn = tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{testCert}})
		s.tls = true
	}
	if f.tls {
		secure()
	}
	r := bufio.NewReader(conn)
	quiet := f.stallAt == "CONNECT"
	say := func(line string) {
		if !quiet {
			_, _ = conn.Write([]byte(line + "\r\n"))
		}
	}
	read := func() (string, bool) {
		line, err := r.ReadString('\n')
		return strings.TrimRight(line, "\r\n"), err == nil
	}
	ask := func(q string) string {
		say("334 " + base64.StdEncoding.EncodeToString([]byte(q)))
		line, _ := read()
		b, _ := base64.StdEncoding.DecodeString(line)
		return string(b)
	}
	data := false
	say("220 ready")
	for {
		line, ok := read()
		if !ok {
			return
		}
		quiet = quiet || f.stallAt != "" && strings.HasPrefix(line, f.stallAt)
		switch {
		case data && line == ".":
			data = false
			say("250 ok")
		case data:
		case strings.HasPrefix(line, "EHLO"):
			say("250-test")
			if f.startTLS && !s.tls {
				say("250-STARTTLS")
			}
			if f.auth != "" {
				say("250-AUTH " + f.auth)
			}
			say("250 ok")
		case line == "STARTTLS":
			say("220 go on")
			secure()
			r = bufio.NewReader(conn)
			continue
		case strings.HasPrefix(line, "AUTH PLAIN "):
			b, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, "AUTH PLAIN "))
			s.login = "PLAIN" + strings.ReplaceAll(string(b), "\x00", " ")
			say("235 ok")
			continue
		case line == "AUTH LOGIN":
			user := ask("Username:")
			s.login = "LOGIN " + user + " " + ask("Password:")
			say("235 ok")
			continue
		case line == "AUTH CRAM-MD5":
			answer := ask("<1@test>")
			m := hmac.New(md5.New, []byte("secret"))
			m.Write([]byte("<1@test>"))
			if answer == "ann "+hex.EncodeToString(m.Sum(nil)) {
				s.login = "CRAM-MD5 ann secret"
			}
			say("235 ok")
			continue
		case line == "DATA":
			data = true
			say("354 go on")
		case line == "QUIT":
			say("221 bye")
		default:
			say("250 ok")
		}
		s.lines += line + "\n"
	}
}

func smtpConfig(port int, user, password string) {
	resetForTest()
	viper.Set("mail.provider", "")
	viper.Set("mail.send_from", "from@example.com")
	viper.Set("mail.smtp_host", "127.0.0.1")
	viper.Set("mail.smtp_port", port)
	viper.Set("mail.username", user)
	viper.Set("mail.password", password)
}

var hello = &Message{To: "a@example.com", Cc: []string{"b@example.com"}, Subject: "s", Body: "hello"}

// A server that stops answering at any point holds Send no longer than the context
// allows, and the connection is closed, not left behind.
func TestSMTP_ContextEndsAStalledSession(t *testing.T) {
	for name, f := range map[string]fakeSMTP{
		"greeting":      {stallAt: "CONNECT"},
		"EHLO":          {stallAt: "EHLO"},
		"TLS handshake": {startTLS: true, stallAt: "STARTTLS"},
		"AUTH":          {auth: "PLAIN", stallAt: "AUTH"},
		"MAIL":          {stallAt: "MAIL"},
		"end of DATA":   {stallAt: "."},
	} {
		t.Run(name, func(t *testing.T) {
			port, seen := f.start(t)
			smtpConfig(port, "ann", "secret")
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			errs := make(chan error, 1)
			go func() { errs <- Send(ctx, hello) }()
			select {
			case err := <-errs:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("got %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Send still waits for the server")
			}
			select {
			case <-seen:
			case <-time.After(5 * time.Second):
				t.Error("the connection is still open")
			}
		})
	}
}

// Once the server has taken the message, a stalled goodbye is not a failed mail: the
// caller would send it again.
func TestSMTP_StalledQuitIsSent(t *testing.T) {
	port, _ := fakeSMTP{stallAt: "QUIT"}.start(t)
	smtpConfig(port, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := Send(ctx, hello); err != nil {
		t.Error(err)
	}
}

func TestSES_ContextIsPassedOn(t *testing.T) {
	keys := map[string]any{"send_from": "a@example.com"}
	fakeSES(t, keys, func(http.ResponseWriter, *http.Request) { t.Error("sent") })
	setup(keys)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Send(ctx, hello); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestSMTP_LoginAndEncryption(t *testing.T) {
	for name, tc := range map[string]struct {
		server fakeSMTP
		user   string
		login  string
	}{
		"no login configured":      {fakeSMTP{}, "", ""},
		"no login, server has one": {fakeSMTP{auth: "PLAIN"}, "", ""},
		"plain":                    {fakeSMTP{auth: "LOGIN PLAIN"}, "ann", "PLAIN ann secret"},
		"login":                    {fakeSMTP{auth: "LOGIN"}, "ann", "LOGIN ann secret"},
		"cram-md5":                 {fakeSMTP{auth: "PLAIN CRAM-MD5"}, "ann", "CRAM-MD5 ann secret"},
		"starttls":                 {fakeSMTP{startTLS: true, auth: "PLAIN"}, "ann", "PLAIN ann secret"},
		"tls from the start":       {fakeSMTP{tls: true, auth: "PLAIN"}, "ann", "PLAIN ann secret"},
	} {
		t.Run(name, func(t *testing.T) {
			port, seen := tc.server.start(t)
			password := ""
			if tc.user != "" {
				password = "secret"
			}
			smtpConfig(port, tc.user, password)
			snd, err := resolveSender("mail")
			if err != nil {
				t.Fatal(err)
			}
			snd.smtp.tls = tc.server.tls // the port of the test server is never 465
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := Send(ctx, hello); err != nil {
				t.Fatal(err)
			}
			got := <-seen
			if got.login != tc.login {
				t.Errorf("login %q, want %q", got.login, tc.login)
			}
			if want := tc.server.tls || tc.server.startTLS; got.tls != want {
				t.Errorf("tls %v, want %v", got.tls, want)
			}
			for _, want := range []string{"MAIL FROM:<from@example.com>", "RCPT TO:<a@example.com>", "RCPT TO:<b@example.com>", "\nhello\n", "QUIT"} {
				if !strings.Contains(got.lines, want) {
					t.Errorf("%q is missing in\n%s", want, got.lines)
				}
			}
		})
	}
}

func TestSMTP_Port465IsTLS(t *testing.T) {
	for port, want := range map[int]bool{465: true, 587: false, 25: false} {
		smtpConfig(port, "", "")
		snd, err := resolveSender("mail")
		if err != nil {
			t.Fatal(err)
		}
		if snd.smtp.tls != want {
			t.Errorf("port %d: tls %v", port, snd.smtp.tls)
		}
	}
}

// Whoever sits between can take STARTTLS out of the server's answer. With a login
// configured nothing is sent then: not the password, and not the mail either. The test
// server is on this machine, where no encryption is needed, so it gets another name.
func TestSMTP_LoginNeedsEncryption(t *testing.T) {
	for _, offered := range []string{"", "PLAIN", "LOGIN", "CRAM-MD5"} {
		t.Run("offers "+offered, func(t *testing.T) {
			port, seen := fakeSMTP{auth: offered}.start(t)
			smtpConfig(port, "ann", "secret")
			viper.Set("mail.smtp_host", otherName(t))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := Send(ctx, hello); err == nil {
				t.Error("no error")
			}
			if got := <-seen; got.login != "" || strings.Contains(got.lines, "MAIL") {
				t.Errorf("login %q, sent %q", got.login, got.lines)
			}
		})
	}
	t.Run("no login configured", func(t *testing.T) {
		port, _ := fakeSMTP{}.start(t)
		smtpConfig(port, "", "")
		viper.Set("mail.smtp_host", otherName(t))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := Send(ctx, hello); err != nil {
			t.Error(err)
		}
	})
}

// otherName is a name of this machine that does not say so.
func otherName(t *testing.T) string {
	t.Helper()
	name, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if ips, err := net.LookupHost(name); err != nil || len(ips) == 0 {
		t.Fatalf("%s: %v", name, err)
	}
	return name
}

func TestCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		change map[string]any
		field  string // "" is a complete configuration
	}{
		"complete":         {nil, ""},
		"without login":    {map[string]any{"username": "", "password": ""}, ""},
		"no address":       {map[string]any{"send_from": ""}, "send_from"},
		"no host":          {map[string]any{"smtp_host": ""}, "smtp_host"},
		"no port":          {map[string]any{"smtp_port": 0}, "smtp_port"},
		"password missing": {map[string]any{"password": ""}, "password"},
		"username missing": {map[string]any{"username": ""}, "username"},
	} {
		t.Run(name, func(t *testing.T) {
			smtpConfig(1, "ann", "secret") // nothing listens on port 1: Check does not connect
			for k, v := range tc.change {
				viper.Set("mail."+k, v)
			}
			err := Config("mail").Check()
			if tc.field == "" {
				if err != nil {
					t.Error(err)
				}
				return
			}
			if !errors.Is(err, ErrMissingConfig) || !strings.Contains(err.Error(), `field="`+tc.field+`"`) {
				t.Errorf("got %v", err)
			}
		})
	}
	if err := Config("").Check(); !errors.Is(err, ErrEmptyPrefix) {
		t.Errorf("got %v", err)
	}
}

// The context ends in another goroutine, while the connection is made a TLS one: the
// race detector must find nothing.
func TestSMTP_ContextEndsDuringTLS(t *testing.T) {
	for range 5 {
		port, _ := fakeSMTP{tls: true, stallAt: "CONNECT"}.start(t)
		smtpConfig(port, "", "")
		snd, err := resolveSender("mail")
		if err != nil {
			t.Fatal(err)
		}
		snd.smtp.tls = true
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		if err := Send(ctx, hello); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
		cancel()
	}
}
