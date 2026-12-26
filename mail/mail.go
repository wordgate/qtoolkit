// Package mail sends mail through SMTP or AWS SES. Each viper key prefix is a
// sender of its own, read on its first use:
//
//	err := mail.Send(ctx, &mail.Message{To: "user@example.com", Subject: "Hello", Body: "..."}) // mail.*
//	err = mail.Config("edm").Send(ctx, msg)                                                  // edm.*
package mail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	netmail "net/mail"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/spf13/viper"
	"gopkg.in/gomail.v2"
)

// Sentinel errors.
var (
	ErrEmptyPrefix   = errors.New("mail: empty config prefix")
	ErrMissingConfig = errors.New("mail: required config field missing")
)

// Message is the outbound email payload. An address is one RFC 5322 address, with
// or without a display name: `Ann <ann@example.com>`.
type Message struct {
	To          string       // Recipient
	FromName    string       // Optional display name; overrides <prefix>.send_from_name
	Subject     string       // Subject line
	Body        string       // Plain text or HTML body
	IsHTML      bool         // Body is HTML when true
	ReplyTo     string       // Optional Reply-To header
	Cc          []string     // Optional CC recipients
	Attachments []Attachment // Optional attachments
}

// Attachment is an in-memory file attached to a Message.
type Attachment struct {
	Filename string
	Data     []byte
}

// Sender is a handle bound to a viper config prefix.
// Returned by Config(prefix). Safe for concurrent use.
type Sender struct {
	prefix string
}

type config struct {
	Provider  string
	From      netmail.Address // send_from, named by send_from_name when that is set
	SMTPHost  string
	SMTPPort  int
	Username  string
	Password  string
	Region    string
	AccessKey string
	SecretKey string
	UseIMDS   bool
}

type sender struct {
	prefix   string
	cfg      *config
	smtp     *smtpServer
	ses      *sesv2.Client
	initOnce sync.Once
	initErr  error
}

var registry sync.Map // string -> *sender

// sendLimit ends a send whose ctx has no deadline: a server that stops answering
// would otherwise hold it for good.
var sendLimit = 2 * time.Minute

// Config returns the Sender of the given viper key prefix. Nothing is read before
// its first Check or Send.
//
// Example:
//
//	err := mail.Config("edm").Send(ctx, &mail.Message{...})
func Config(prefix string) *Sender {
	return &Sender{prefix: prefix}
}

// Check reads the configuration and says what is missing in it, so that a service
// can refuse to start instead of finding out with its first mail. It does not
// connect to the server.
func (s *Sender) Check() error {
	_, err := resolveSender(s.prefix)
	return err
}

// Send sends msg. ctx bounds all of it: when it ends, the connection is closed and
// Send returns its error. A ctx without a deadline gets 2 minutes.
func (s *Sender) Send(ctx context.Context, msg *Message) error {
	to, err := parseMessage(msg)
	if err != nil {
		return err
	}
	snd, err := resolveSender(s.prefix)
	if err != nil {
		return err
	}
	from := snd.cfg.From
	if msg.FromName != "" {
		from.Name = msg.FromName
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, sendLimit)
		defer cancel()
	}
	if snd.cfg.Provider == "ses" {
		return sendViaSES(ctx, snd.ses, from.String(), to, msg)
	}
	return sendViaSMTP(ctx, snd.smtp, from.String(), to, msg)
}

// Send is Config("mail").Send(ctx, msg).
//
// Example:
//
//	err := mail.Send(ctx, &mail.Message{
//	    To:      "user@example.com",
//	    Subject: "Report",
//	    Body:    "<h1>Monthly Report</h1>",
//	    IsHTML:  true,
//	    Attachments: []mail.Attachment{
//	        {Filename: "report.csv", Data: csvData},
//	    },
//	})
func Send(ctx context.Context, msg *Message) error {
	return Config("mail").Send(ctx, msg)
}

// resolveSender returns (and lazy-initializes) the *sender for prefix.
func resolveSender(prefix string) (*sender, error) {
	if prefix == "" {
		return nil, ErrEmptyPrefix
	}
	v, _ := registry.LoadOrStore(prefix, &sender{prefix: prefix})
	snd := v.(*sender)
	snd.initOnce.Do(func() {
		cfg, err := loadConfig(prefix)
		if err != nil {
			snd.initErr = err
			return
		}
		snd.cfg = cfg
		switch cfg.Provider {
		case "smtp":
			snd.smtp = &smtpServer{
				host: cfg.SMTPHost, port: cfg.SMTPPort,
				username: cfg.Username, password: cfg.Password,
				tls: cfg.SMTPPort == 465,
			}
		case "ses":
			snd.ses, snd.initErr = newSES(cfg)
		}
	})
	if snd.initErr != nil {
		return nil, snd.initErr
	}
	return snd, nil
}

// loadConfig reads and validates <prefix>.* from viper.
func loadConfig(prefix string) (*config, error) {
	cfg := &config{
		Provider:  viper.GetString(prefix + ".provider"),
		SMTPHost:  viper.GetString(prefix + ".smtp_host"),
		SMTPPort:  viper.GetInt(prefix + ".smtp_port"),
		Username:  viper.GetString(prefix + ".username"),
		Password:  viper.GetString(prefix + ".password"),
		Region:    viper.GetString(prefix + ".region"),
		AccessKey: viper.GetString(prefix + ".access_key"),
		SecretKey: viper.GetString(prefix + ".secret_key"),
		UseIMDS:   viper.GetBool(prefix + ".use_imds"),
	}
	if cfg.Provider == "" {
		cfg.Provider = "smtp"
	}
	sendFrom := viper.GetString(prefix + ".send_from")
	if sendFrom == "" {
		return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "send_from")
	}
	from, err := parseAddress(sendFrom)
	if err != nil {
		return nil, fmt.Errorf("%w: prefix=%q field=%q: %v", ErrMissingConfig, prefix, "send_from", err)
	}
	cfg.From = *from
	if name := viper.GetString(prefix + ".send_from_name"); name != "" {
		cfg.From.Name = name
	}
	switch cfg.Provider {
	case "smtp":
		if cfg.SMTPHost == "" {
			return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "smtp_host")
		}
		// neither is a server without login; one of the two is a mistake
		if cfg.Username == "" && cfg.Password != "" {
			return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "username")
		}
		if cfg.Username != "" && cfg.Password == "" {
			return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "password")
		}
		if cfg.SMTPPort == 0 {
			return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "smtp_port")
		}
	case "ses":
		if cfg.Region == "" {
			return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "region")
		}
		if !cfg.UseIMDS {
			if cfg.AccessKey == "" {
				return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "access_key")
			}
			if cfg.SecretKey == "" {
				return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "secret_key")
			}
		}
	default:
		return nil, fmt.Errorf("%w: prefix=%q unknown provider=%q", ErrMissingConfig, prefix, cfg.Provider)
	}
	return cfg, nil
}

// recipients are the addresses of a Message as they go on the wire: the names
// encoded, each apart from its address.
type recipients struct {
	to, replyTo string // replyTo is "" without one
	cc          []string
}

// parseMessage checks all that can be checked before a connection is made.
func parseMessage(msg *Message) (r recipients, err error) {
	if msg.To == "" {
		return r, errors.New("recipient (To) is required")
	}
	if msg.Subject == "" {
		return r, errors.New("subject is required")
	}
	for _, att := range msg.Attachments {
		if att.Filename == "" {
			return r, errors.New("attachment filename cannot be empty")
		}
		if strings.ContainsFunc(att.Filename, unicode.IsControl) {
			return r, fmt.Errorf("mail: attachment filename %q has a control character", att.Filename)
		}
		if len(att.Data) == 0 {
			return r, errors.New("attachment data cannot be empty")
		}
	}
	parse := func(field, value string) string {
		a, e := parseAddress(value)
		if e != nil {
			err = errors.Join(err, fmt.Errorf("mail: %s: %w", field, e))
			return ""
		}
		return a.String()
	}
	r.to = parse("To", msg.To)
	for _, cc := range msg.Cc {
		r.cc = append(r.cc, parse("Cc", cc))
	}
	if msg.ReplyTo != "" {
		r.replyTo = parse("Reply-To", msg.ReplyTo)
	}
	return r, err
}

// atoms is an RFC 5322 dot-atom: what an address may hold without quotes.
const atoms = "[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+(\\.[A-Za-z0-9!#$%&'*+/=?^_`{|}~-]+)*"

var plainAddress = regexp.MustCompile("^" + atoms + "@" + atoms + "$")

// parseAddress takes exactly one address.
func parseAddress(value string) (*netmail.Address, error) {
	// net/mail lets a line break pass inside quotes and comments.
	if strings.ContainsAny(value, "\r\n") {
		return nil, errors.New("line break in an address")
	}
	a, err := netmail.ParseAddress(value)
	if err != nil {
		return nil, err
	}
	// a.Address has lost its quotes, and net/smtp writes it between < and > as it is:
	// `"x@evil.com> y"@example.com` would name another recipient. Only the name can be
	// encoded, so non-ASCII is out as well.
	if !plainAddress.MatchString(a.Address) {
		return nil, errors.New("address is not a plain ASCII user@domain")
	}
	return a, nil
}

func sendViaSMTP(ctx context.Context, server *smtpServer, from string, r recipients, msg *Message) error {
	m := gomail.NewMessage()
	m.SetHeader("From", from)
	m.SetHeader("To", r.to)
	m.SetHeader("Subject", msg.Subject)

	contentType := "text/plain"
	if msg.IsHTML {
		contentType = "text/html"
	}
	m.SetBody(contentType, msg.Body)

	if r.replyTo != "" {
		m.SetHeader("Reply-To", r.replyTo)
	}
	if len(r.cc) > 0 {
		m.SetHeader("Cc", r.cc...)
	}

	for _, att := range msg.Attachments {
		attach(m, att)
	}
	return server.send(ctx, m)
}

// attach writes the part headers itself: gomail puts a file name into them as it is.
func attach(m *gomail.Message, att Attachment) {
	name := filepath.Base(att.Filename)
	mediaType, params, err := mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(name)))
	if err != nil {
		mediaType, params = "application/octet-stream", map[string]string{}
	}
	params["name"] = name
	m.Attach(name, gomail.SetHeader(map[string][]string{
		"Content-Type":        {mime.FormatMediaType(mediaType, params)},
		"Content-Disposition": {mime.FormatMediaType("attachment", map[string]string{"filename": name})},
	}), gomail.SetCopyFunc(func(w io.Writer) error {
		_, err := w.Write(att.Data)
		return err
	}))
}
