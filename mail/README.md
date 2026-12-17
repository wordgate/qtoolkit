# mail

Sends mail through SMTP or AWS SES. Configuration is read from viper on first use: see `mail_config.yml`.

```go
ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
defer cancel()
err := mail.Send(ctx, &mail.Message{
	To:      "user@example.com",
	Subject: "Monthly report",
	Body:    "<h1>Report</h1>",
	IsHTML:  true,
	ReplyTo: "support@example.com",
	Cc:      []string{"manager@example.com"},
	Attachments: []mail.Attachment{
		{Filename: "report.csv", Data: csvData},
	},
})
```

Only `To` and `Subject` are required. `FromName` overrides `send_from_name` for one mail; names and subjects in any
language are encoded.

## Time limit

`ctx` bounds the whole session. When it ends, the connection is closed and `Send` returns an error that matches
`context.DeadlineExceeded` or `context.Canceled`. **Give it a deadline**: without one, a server that stops answering
keeps `Send` waiting. If the context ends after the server has received the whole message but before it confirms, the
mail may arrive although `Send` reported an error.

## Check at startup

```go
if err := mail.Config("mail").Check(); err != nil {
	log.Fatal(err) // mail: required config field missing: prefix="mail" field="smtp_host"
}
```

`Check` reads the configuration and does not connect. Without it, a missing key shows with the first mail.

## In tests

```go
mailtest.Configure(t) // sets mail.* to a server of this test run
// ... the service mails a code to ann@example.com ...
code := mailtest.Next(t, "ann@example.com").Code() // waits for the mail; Subject and Body are decoded
```

The server takes every mail that goes through `Send`, also one sent in the background. Each address has its own queue,
so tests that use different addresses do not see each other's mails.

## Several senders

Each top-level block of the configuration is a sender of its own, with nothing inherited from another block.
`mail.Send(ctx, msg)` is `mail.Config("mail").Send(ctx, msg)`.

```go
err := mail.Config("edm").Send(ctx, msg) // reads edm.*
```

Errors match `mail.ErrMissingConfig` or `mail.ErrEmptyPrefix`.

## SMTP

- Port 465 is TLS from the start. On any other port the session switches to TLS when the server offers STARTTLS.
- For a server without login leave out both `username` and `password`. Only one of them is an error. Without STARTTLS
  such a mail travels in clear text, so use it inside your own network.
- With a user name the session must be encrypted, or nothing is sent; only a server on the same machine may do without.
  The login is CRAM-MD5, PLAIN or LOGIN, as the server offers. A server that offers none is used without one.
