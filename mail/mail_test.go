package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/viper"
)

var providers = []string{"smtp", "ses"}

// setup configures mail.* against a fresh sender registry.
func setup(keys map[string]any) {
	resetForTest()
	for _, k := range []string{"provider", "send_from", "send_from_name", "smtp_host", "smtp_port",
		"username", "password", "region", "access_key", "secret_key"} {
		viper.Set("mail."+k, "")
	}
	for k, v := range keys {
		viper.Set("mail."+k, v)
	}
}

// wire is one mail as the far end got it.
type wire struct {
	from, subject string
	to, cc, reply []string // header values, or what SES was given
	rcpt          []string // SMTP only
	files         map[string]string
}

// fakes starts a far end for the provider and configures mail.* for it. got returns
// the one mail that arrived.
func fakes(t *testing.T, provider string, keys map[string]any) (got func() wire) {
	t.Helper()
	all := map[string]any{"send_from": "from@example.com"}
	if provider == "smtp" {
		port, seen := fakeSMTP{}.start(t)
		all["smtp_host"], all["smtp_port"] = "127.0.0.1", port
		got = func() wire { return parseSMTP(t, <-seen) }
	} else {
		bodies := make(chan []byte, 1)
		fakeSES(t, all, func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			bodies <- b
			_, _ = w.Write([]byte(`{"MessageId":"1"}`))
		})
		got = func() wire { return parseSES(t, <-bodies) }
	}
	for k, v := range keys {
		all[k] = v
	}
	setup(all)
	return got
}

// fakeSES points the SDK at a server of this test and adds the SES keys to keys.
func fakeSES(t *testing.T, keys map[string]any, handle http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handle)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL_SESV2", srv.URL)
	keys["provider"], keys["region"], keys["access_key"], keys["secret_key"] = "ses", "us-east-1", "AKIA_TEST", "secret"
}

func parseSES(t *testing.T, body []byte) wire {
	t.Helper()
	var in struct {
		FromEmailAddress string
		Destination      struct{ ToAddresses, CcAddresses []string }
		ReplyToAddresses []string
		Content          struct {
			Simple struct {
				Subject     struct{ Data string }
				Attachments []struct{ FileName, RawContent string }
			}
		}
	}
	if err := json.Unmarshal(body, &in); err != nil {
		t.Fatal(err)
	}
	w := wire{from: in.FromEmailAddress, subject: in.Content.Simple.Subject.Data, to: in.Destination.ToAddresses,
		cc: in.Destination.CcAddresses, reply: in.ReplyToAddresses, files: map[string]string{}}
	for _, a := range in.Content.Simple.Attachments {
		data, _ := base64.StdEncoding.DecodeString(a.RawContent)
		w.files[a.FileName] = string(data)
	}
	return w
}

func parseSMTP(t *testing.T, s session) wire {
	t.Helper()
	w := wire{files: map[string]string{}}
	envelope, rest, ok := strings.Cut(s.lines, "\nDATA\n")
	if !ok {
		t.Fatalf("no message in %q", s.lines)
	}
	for _, line := range strings.Split(envelope, "\n") {
		if a, ok := strings.CutPrefix(line, "RCPT TO:<"); ok {
			w.rcpt = append(w.rcpt, strings.TrimSuffix(a, ">"))
		}
	}
	data, _, _ := strings.Cut(rest, "\n.\n")
	m, err := netmail.ReadMessage(strings.NewReader(data + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m.Header.Get("Bcc") != "" || m.Header.Get("X-Evil") != "" {
		t.Errorf("an added header: %v", m.Header)
	}
	list := func(k string) []string {
		if v := m.Header.Get(k); v != "" {
			addrs, err := netmail.ParseAddressList(v)
			if err != nil {
				t.Fatalf("%s %q: %v", k, v, err)
			}
			var out []string
			for _, a := range addrs {
				if !ascii(v) {
					t.Errorf("%s is not ASCII: %q", k, v)
				}
				out = append(out, a.String())
			}
			return out
		}
		return nil
	}
	if from := list("From"); len(from) == 1 {
		w.from = from[0]
	}
	w.to, w.cc, w.reply = list("To"), list("Cc"), list("Reply-To")
	w.subject, err = new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" {
		return w
	}
	parts := multipart.NewReader(m.Body, params["boundary"])
	for {
		p, err := parts.NextPart()
		if err == io.EOF {
			return w
		}
		if err != nil {
			t.Fatal(err)
		}
		if p.Header.Get("Content-Disposition") == "" {
			continue
		}
		disp, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
		if err != nil || disp != "attachment" {
			t.Fatalf("%q: %v", p.Header.Get("Content-Disposition"), err)
		}
		if _, _, err := mime.ParseMediaType(p.Header.Get("Content-Type")); err != nil {
			t.Errorf("%q: %v", p.Header.Get("Content-Type"), err)
		}
		if p.Header.Get("X-Evil") != "" {
			t.Errorf("an added header: %v", p.Header)
		}
		body, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
		w.files[params["filename"]] = string(body)
	}
}

func ascii(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r > 127 })
}

// same compares address strings by name and address, not by how they are written.
func same(t *testing.T, field string, got []string, want ...netmail.Address) {
	t.Helper()
	var parsed []netmail.Address
	for _, s := range got {
		a, err := netmail.ParseAddress(s)
		if err != nil {
			t.Errorf("%s %q: %v", field, s, err)
			return
		}
		if !ascii(s) {
			t.Errorf("%s is not ASCII: %q", field, s)
		}
		parsed = append(parsed, *a)
	}
	if !slices.Equal(parsed, want) {
		t.Errorf("%s: got %v, want %v", field, parsed, want)
	}
}

func send(t *testing.T, msg *Message) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := Send(ctx, msg); err != nil {
		t.Fatal(err)
	}
}

func TestSend_DisplayNames(t *testing.T) {
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			got := fakes(t, provider, nil)
			send(t, &Message{
				To:       `"小林, Jr." <a@example.com>`,
				Cc:       []string{"Zoë Müller <b@example.com>", "c@example.com"},
				ReplyTo:  "客户服务 <help@example.com>",
				FromName: "开途",
				Subject:  "s", Body: "b",
			})
			w := got()
			same(t, "From", []string{w.from}, netmail.Address{Name: "开途", Address: "from@example.com"})
			same(t, "To", w.to, netmail.Address{Name: "小林, Jr.", Address: "a@example.com"})
			same(t, "Cc", w.cc, netmail.Address{Name: "Zoë Müller", Address: "b@example.com"}, netmail.Address{Address: "c@example.com"})
			same(t, "Reply-To", w.reply, netmail.Address{Name: "客户服务", Address: "help@example.com"})
			if want := []string{"a@example.com", "b@example.com", "c@example.com"}; provider == "smtp" && !slices.Equal(w.rcpt, want) {
				t.Errorf("RCPT %v", w.rcpt)
			}
		})
	}
}

func TestSend_OrdinaryAddresses(t *testing.T) {
	for _, addr := range []string{"first.last+tag@example.com", "o'brien@example.com", "a_b-c=d/e@mail-1.example.co.uk"} {
		for _, provider := range providers {
			t.Run(addr+" "+provider, func(t *testing.T) {
				got := fakes(t, provider, map[string]any{"send_from": addr})
				send(t, &Message{To: addr, Cc: []string{"Ann <" + addr + ">"}, ReplyTo: addr, Subject: "s", Body: "b"})
				w := got()
				want := netmail.Address{Address: addr}
				same(t, "From", []string{w.from}, want)
				same(t, "To", w.to, want)
				same(t, "Cc", w.cc, netmail.Address{Name: "Ann", Address: addr})
				same(t, "Reply-To", w.reply, want)
				if provider == "smtp" && !slices.Equal(w.rcpt, []string{addr}) {
					t.Errorf("RCPT %q", w.rcpt)
				}
			})
		}
	}
}

// send_from may carry a name of its own; send_from_name and Message.FromName win over it.
func TestSend_From(t *testing.T) {
	for name, tc := range map[string]struct {
		sendFrom, sendFromName, fromName, want string
	}{
		"bare":                  {"from@example.com", "", "", ""},
		"name in send_from":     {"Joshua in Kaitu <from@example.com>", "", "", "Joshua in Kaitu"},
		"encoded in send_from":  {"=?UTF-8?B?5byA6YCU?= <from@example.com>", "", "", "开途"},
		"non-ASCII send_from":   {"开途 <from@example.com>", "", "", "开途"},
		"send_from_name wins":   {"Joshua <from@example.com>", "ANC 会议", "", "ANC 会议"},
		"Message.FromName wins": {"Joshua <from@example.com>", "ANC", "小林", "小林"},
		"CR LF in a name":       {"from@example.com", "", "a\r\nBcc: x@evil.com", "a\r\nBcc: x@evil.com"},
	} {
		for _, provider := range providers {
			t.Run(name+" "+provider, func(t *testing.T) {
				got := fakes(t, provider, map[string]any{"send_from": tc.sendFrom, "send_from_name": tc.sendFromName})
				send(t, &Message{To: "a@example.com", FromName: tc.fromName, Subject: "s", Body: "b"})
				w := got()
				if strings.ContainsAny(w.from, "\r\n") {
					t.Errorf("From %q", w.from)
				}
				same(t, "From", []string{w.from}, netmail.Address{Name: tc.want, Address: "from@example.com"})
			})
		}
	}
}

func TestCheck_SendFrom(t *testing.T) {
	for _, from := range []string{"nobody", "a@example.com, b@example.com", "用户@example.com", "a@example.com\r\n", `"victim@evil.com> x"@example.com`} {
		setup(map[string]any{"send_from": from, "smtp_host": "127.0.0.1", "smtp_port": 1})
		err := Config("mail").Check()
		if !errors.Is(err, ErrMissingConfig) || !strings.Contains(err.Error(), "send_from") {
			t.Errorf("%q: got %v", from, err)
		}
	}
}

// A message that cannot be sent as written is refused before anything connects.
func TestSend_RefusedBeforeConnecting(t *testing.T) {
	bad := map[string]string{
		"CR LF after":      "a@example.com\r\nBcc: x@evil.com",
		"CR LF in a name":  "\"a\r\n b\" <a@example.com>",
		"CR LF in comment": "a@example.com (x\r\n y)",
		"LF":               "a@example.com\n",
		"unparsable":       "not an address",
		"list":             "a@example.com, b@example.com",
		"non-ASCII":        "用户@example.com",
		// net/mail drops the quotes, and net/smtp writes what is left between < and >
		"quoted, another recipient": `"victim@evil.com> x"@example.com`,
		"quoted, a parameter":       `"x> NOTIFY=NEVER"@example.com`,
		"quoted, a space":           `"a b"@example.com`,
		"domain literal":            "a@[192.0.2.1]",
	}
	msgs := map[string]*Message{}
	for name, addr := range bad {
		msgs["To "+name] = &Message{To: addr, Subject: "s", Body: "b"}
		msgs["Cc "+name] = &Message{To: "a@example.com", Cc: []string{addr}, Subject: "s", Body: "b"}
		msgs["Reply-To "+name] = &Message{To: "a@example.com", ReplyTo: addr, Subject: "s", Body: "b"}
	}
	msgs["Cc empty"] = &Message{To: "a@example.com", Cc: []string{""}, Subject: "s", Body: "b"}
	for name, file := range map[string]string{"CR LF": "a\r\nX-Evil: 1.txt", "NUL": "a\x00.txt", "tab": "a\tb.txt", "DEL": "a\x7f"} {
		msgs["attachment "+name] = &Message{To: "a@example.com", Subject: "s", Body: "b", Attachments: []Attachment{{file, []byte("x")}}}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var connected atomic.Bool
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connected.Store(true)
			_ = c.Close()
		}
	}()
	ses := map[string]any{"send_from": "from@example.com"}
	fakeSES(t, ses, func(w http.ResponseWriter, _ *http.Request) {
		connected.Store(true)
		_, _ = w.Write([]byte(`{"MessageId":"1"}`))
	})

	for provider, keys := range map[string]map[string]any{
		"smtp": {"send_from": "from@example.com", "smtp_host": "127.0.0.1", "smtp_port": ln.Addr().(*net.TCPAddr).Port},
		"ses":  ses,
	} {
		for name, msg := range msgs {
			t.Run(provider+" "+name, func(t *testing.T) {
				setup(keys)
				connected.Store(false)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				err := Send(ctx, msg)
				if err == nil {
					t.Error("no error")
				}
				if provider == "smtp" {
					time.Sleep(10 * time.Millisecond) // for Accept to see a connection that was made
				}
				if connected.Load() {
					t.Errorf("connected: %v", err)
				}
			})
		}
	}
}

func TestSend_Attachments(t *testing.T) {
	files := map[string]string{
		`report "q1".csv`:            "a,b",
		"报表 2026.pdf":                "pdf",
		`x"; filename="evil.exe`:     "x",
		"no extension":               "y",
		"plain.txt":                  "z",
		"Ünïcode; semi=colon \\.bin": "w",
	}
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			got := fakes(t, provider, nil)
			msg := &Message{To: "a@example.com", Subject: "s", Body: "b"}
			for name, data := range files {
				msg.Attachments = append(msg.Attachments, Attachment{name, []byte(data)})
			}
			send(t, msg)
			w := got()
			for name, data := range files {
				if w.files[name] != data {
					t.Errorf("%q: got %q in %q", name, w.files[name], w.files)
				}
			}
		})
	}
}

func TestSend_SubjectAddsNoHeader(t *testing.T) {
	subject := "报告 \"q1\"\r\nBcc: x@evil.com"
	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			got := fakes(t, provider, nil)
			send(t, &Message{To: "a@example.com", Subject: subject, Body: "b"})
			if w := got(); w.subject != subject {
				t.Errorf("subject %q", w.subject)
			}
		})
	}
}

// Without a deadline in ctx a server that accepts and never answers ends Send at
// the limit; with one, at the deadline, also a later one.
func TestSend_TimeLimit(t *testing.T) {
	defer func(d time.Duration) { sendLimit = d }(sendLimit)
	for name, tc := range map[string]struct{ limit, deadline, want time.Duration }{
		"limit":    {200 * time.Millisecond, 0, 200 * time.Millisecond},
		"deadline": {50 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond},
	} {
		for _, provider := range providers {
			t.Run(name+" "+provider, func(t *testing.T) {
				sendLimit = tc.limit
				keys := map[string]any{"send_from": "from@example.com"}
				if provider == "smtp" {
					port, _ := fakeSMTP{stallAt: "CONNECT"}.start(t)
					keys["smtp_host"], keys["smtp_port"] = "127.0.0.1", port
				} else {
					release := make(chan struct{})
					fakeSES(t, keys, func(_ http.ResponseWriter, r *http.Request) {
						_, _ = io.Copy(io.Discard, r.Body)
						<-release
					})
					t.Cleanup(func() { close(release) }) // before the server's Close, which waits for the handler
				}
				setup(keys)
				ctx := context.Background()
				if tc.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				start := time.Now()
				errs := make(chan error, 1)
				go func() { errs <- Send(ctx, hello) }()
				select {
				case err := <-errs:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("got %v", err)
					}
					if took := time.Since(start); took < tc.want {
						t.Errorf("ended after %v, want %v", took, tc.want)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("Send still waits for the server")
				}
			})
		}
	}
}

func TestSend_Required(t *testing.T) {
	setup(map[string]any{"send_from": "from@example.com", "smtp_host": "127.0.0.1", "smtp_port": 1})
	for name, msg := range map[string]*Message{
		"To":               {Subject: "s"},
		"Subject":          {To: "a@example.com"},
		"attachment name":  {To: "a@example.com", Subject: "s", Attachments: []Attachment{{"", []byte("x")}}},
		"attachment bytes": {To: "a@example.com", Subject: "s", Attachments: []Attachment{{"a.txt", nil}}},
	} {
		if err := Send(context.Background(), msg); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestConfig_Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		keys map[string]any
		want string
	}{
		"no send_from":     {nil, "send_from"},
		"no host":          {map[string]any{"send_from": "a@example.com"}, "smtp_host"},
		"ses, no region":   {map[string]any{"send_from": "a@example.com", "provider": "ses"}, "region"},
		"ses, no key":      {map[string]any{"send_from": "a@example.com", "provider": "ses", "region": "r"}, "access_key"},
		"ses, no secret":   {map[string]any{"send_from": "a@example.com", "provider": "ses", "region": "r", "access_key": "k"}, "secret_key"},
		"unknown provider": {map[string]any{"send_from": "a@example.com", "provider": "pigeon"}, "pigeon"},
	} {
		setup(tc.keys)
		err := Config("mail").Check()
		if !errors.Is(err, ErrMissingConfig) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// Every prefix is a sender of its own, read once.
func TestConfig_Prefixes(t *testing.T) {
	setup(map[string]any{"send_from": "tx@example.com", "smtp_host": "tx.example.com", "smtp_port": 465})
	viper.Set("edm.send_from", "edm@example.com")
	viper.Set("edm.smtp_host", "edm.example.com")
	viper.Set("edm.smtp_port", 587)
	for prefix, host := range map[string]string{"mail": "tx.example.com", "edm": "edm.example.com"} {
		snd, err := resolveSender(prefix)
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := resolveSender(prefix); again != snd || snd.smtp.host != host {
			t.Errorf("%s: host %q", prefix, snd.smtp.host)
		}
	}
}
