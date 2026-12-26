package mail

import (
	"context"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
)

// newSES makes a client of cfg's region, with its keys or, for use_imds, with the
// ones the SDK finds on the machine.
func newSES(cfg *config) (*sesv2.Client, error) {
	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(cfg.Region)}
	if !cfg.UseIMDS {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, err
	}
	return sesv2.NewFromConfig(awsCfg), nil
}

func sendViaSES(ctx context.Context, client *sesv2.Client, from string, r recipients, msg *Message) error {
	content := &types.Message{Subject: utf8(msg.Subject), Body: &types.Body{Text: utf8(msg.Body)}}
	if msg.IsHTML {
		content.Body = &types.Body{Html: utf8(msg.Body)}
	}
	for _, att := range msg.Attachments {
		content.Attachments = append(content.Attachments, types.Attachment{FileName: &att.Filename, RawContent: att.Data})
	}
	in := &sesv2.SendEmailInput{
		FromEmailAddress: &from,
		Destination:      &types.Destination{ToAddresses: []string{r.to}, CcAddresses: r.cc},
		Content:          &types.EmailContent{Simple: content},
	}
	if r.replyTo != "" {
		in.ReplyToAddresses = []string{r.replyTo}
	}
	_, err := client.SendEmail(ctx, in)
	return err
}

func utf8(s string) *types.Content {
	charset := "UTF-8"
	return &types.Content{Data: &s, Charset: &charset}
}
