package mail

import (
	"context"
	"errors"
	"fmt"
	"io"
	netmail "net/mail"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/aws/ses"
	"gopkg.in/gomail.v2"
)

// Sentinel errors.
var (
	ErrEmptyPrefix   = errors.New("mail: empty config prefix")
	ErrMissingConfig = errors.New("mail: required config field missing")
)

// Message is the outbound email payload.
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
	Provider     string
	SendFrom     string
	SendFromName string
	SMTPHost     string
	SMTPPort     int
	Username     string
	Password     string
	Region       string
	AccessKey    string
	SecretKey    string
	UseIMDS      bool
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
// Send returns its error. Without a deadline in ctx a server that stops answering
// keeps Send waiting.
func (s *Sender) Send(ctx context.Context, msg *Message) error {
	if err := validateMessage(msg); err != nil {
		return err
	}
	snd, err := resolveSender(s.prefix)
	if err != nil {
		return err
	}
	if snd.cfg.Provider == "ses" {
		return sendViaSES(ctx, snd, msg)
	}
	return sendViaSMTP(ctx, snd, msg)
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

// ResetForTest clears the sender registry.
//
// Intended for tests only. Must not be called while any Send is in flight:
// concurrent readers holding a *sender from the old map are unaffected, but
// a subsequent Send on the same prefix will lazily rebuild state from viper,
// and if the test mutates viper between Reset and the next Send, the two
// goroutines observe different configs.
func ResetForTest() {
	registry = sync.Map{}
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
			client, err := ses.NewClient(&ses.Config{
				AccessKey:   cfg.AccessKey,
				SecretKey:   cfg.SecretKey,
				UseIMDS:     cfg.UseIMDS,
				Region:      cfg.Region,
				DefaultFrom: cfg.SendFrom,
			})
			if err != nil {
				snd.initErr = err
				return
			}
			snd.ses = client
		}
	})
	if snd.initErr != nil {
		return nil, snd.initErr
	}
	return snd, nil
}

// senderFor is a test-only read-through accessor into the registry.
// Returns nil when the prefix has not been resolved yet (pre-lazy-init).
func senderFor(prefix string) *sender {
	v, _ := registry.Load(prefix)
	if v == nil {
		return nil
	}
	return v.(*sender)
}

// loadConfig reads and validates <prefix>.* from viper.
func loadConfig(prefix string) (*config, error) {
	cfg := &config{
		Provider:     viper.GetString(prefix + ".provider"),
		SendFrom:     viper.GetString(prefix + ".send_from"),
		SendFromName: sanitizeName(viper.GetString(prefix + ".send_from_name")),
		SMTPHost:     viper.GetString(prefix + ".smtp_host"),
		SMTPPort:     viper.GetInt(prefix + ".smtp_port"),
		Username:     viper.GetString(prefix + ".username"),
		Password:     viper.GetString(prefix + ".password"),
		Region:       viper.GetString(prefix + ".region"),
		AccessKey:    viper.GetString(prefix + ".access_key"),
		SecretKey:    viper.GetString(prefix + ".secret_key"),
		UseIMDS:      viper.GetBool(prefix + ".use_imds"),
	}
	if cfg.Provider == "" {
		cfg.Provider = "smtp"
	}
	if cfg.SendFrom == "" {
		return nil, fmt.Errorf("%w: prefix=%q field=%q", ErrMissingConfig, prefix, "send_from")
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

func validateMessage(msg *Message) error {
	if msg.To == "" {
		return fmt.Errorf("recipient (To) is required")
	}
	if msg.Subject == "" {
		return fmt.Errorf("subject is required")
	}
	for _, att := range msg.Attachments {
		if att.Filename == "" {
			return fmt.Errorf("attachment filename cannot be empty")
		}
		if len(att.Data) == 0 {
			return fmt.Errorf("attachment data cannot be empty")
		}
	}
	return nil
}

func sendViaSMTP(ctx context.Context, snd *sender, msg *Message) error {
	m := gomail.NewMessage()
	if name := fromName(snd.cfg, msg); name != "" {
		m.SetAddressHeader("From", snd.cfg.SendFrom, name)
	} else {
		m.SetHeader("From", snd.cfg.SendFrom)
	}
	m.SetHeader("To", msg.To)
	m.SetHeader("Subject", msg.Subject)

	contentType := "text/plain"
	if msg.IsHTML {
		contentType = "text/html"
	}
	m.SetBody(contentType, msg.Body)

	if msg.ReplyTo != "" {
		m.SetHeader("Reply-To", msg.ReplyTo)
	}
	if len(msg.Cc) > 0 {
		m.SetHeader("Cc", msg.Cc...)
	}

	for _, att := range msg.Attachments {
		if err := attachBytes(m, att.Filename, att.Data); err != nil {
			return err
		}
	}
	return snd.smtp.send(ctx, m)
}

func sendViaSES(ctx context.Context, snd *sender, msg *Message) error {
	req := &ses.EmailRequest{
		From:    sesFrom(snd.cfg, msg),
		To:      []string{msg.To},
		Subject: msg.Subject,
	}
	if msg.IsHTML {
		req.BodyHTML = msg.Body
	} else {
		req.BodyText = msg.Body
	}
	if len(msg.Cc) > 0 {
		req.CC = msg.Cc
	}
	if msg.ReplyTo != "" {
		req.ReplyTo = []string{msg.ReplyTo}
	}
	for _, att := range msg.Attachments {
		req.Attachments = append(req.Attachments, ses.EmailAttachment{
			Filename: att.Filename,
			Data:     att.Data,
		})
	}
	_, err := ses.SendEmailWith(ctx, snd.ses, req)
	return err
}

// fromName resolves the display name: Message.FromName wins over
// <prefix>.send_from_name. Empty means a bare address in the From header.
func fromName(cfg *config, msg *Message) string {
	if name := sanitizeName(msg.FromName); name != "" {
		return name
	}
	return cfg.SendFromName
}

// sesFrom builds the SES FromEmailAddress; net/mail RFC 2047-encodes
// non-ASCII names as SES requires.
func sesFrom(cfg *config, msg *Message) string {
	name := fromName(cfg, msg)
	if name == "" {
		return cfg.SendFrom
	}
	return (&netmail.Address{Name: name, Address: cfg.SendFrom}).String()
}

// sanitizeName strips CR/LF to prevent header injection.
func sanitizeName(name string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(name))
}

func attachBytes(m *gomail.Message, filename string, data []byte) error {
	if filename == "" {
		return fmt.Errorf("attachment filename cannot be empty")
	}
	if len(data) == 0 {
		return fmt.Errorf("attachment data cannot be empty")
	}
	m.Attach(filename, gomail.SetCopyFunc(func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}))
	return nil
}
