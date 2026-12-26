# slack

Messages to Slack through incoming webhooks and the Web API, and verification of the requests Slack sends back.

```go
import "github.com/wordgate/qtoolkit/slack"
```

## Configuration

Keys `slack.webhooks.<name>` and `slack.bot_token`; see [`slack_config.yml`](slack_config.yml). They are read from
viper on first use. `SetConfig(&slack.Config{...})` replaces them, for tests.

## Webhooks

```go
err := slack.Send("alert", "Server is down!")
err = slack.Sendf("alert", "%d jobs failed", n)
if slack.IsConfigured("alert") { ... }
```

A failure wraps `ErrNoWebhookURL`, `ErrEmptyMessage` or `ErrSendFailed`. It never contains the webhook URL or
Slack's answer.

## Web API

All of these need `bot_token`.

| Call | Slack scopes |
|---|---|
| `SendDM(email, text)` | `users:read.email`, `chat:write` |
| `PostMessage(ctx, channelID, text, *PostOptions)` returns the `ts` | `chat:write` |
| `UpdateMessage(ctx, channelID, ts, text)` | `chat:write` |
| `GetPermalink(ctx, channelID, ts)` | |
| `PinMessage(ctx, channelID, ts)` | `pins:write` |
| `UserEmail(ctx, userID)` | `users:read`, `users:read.email` |
| `BotUserID(ctx)` | |
| `CreateChannel(ctx, name, private)` | `channels:manage` (`groups:write` if private) |
| `InviteToChannel(ctx, channelID, userIDs)` | `channels:write.invites` |
| `ArchiveChannel(ctx, channelID)` | `channels:manage` |
| `ChannelMembers(ctx, channelID)` | `channels:read` |
| `SetChannelTopic(ctx, channelID, topic)` | `channels:manage` |

Errors: HTTP 429 is a `*RateLimitError` with `RetryAfter`; `"ok": false` is an `*APIError` with Slack's `Code`;
both kinds of failure except the rate limit match `ErrAPIFailed`. `CreateChannel` adds `ErrChannelNameTaken`,
`UserEmail` and `SendDM` add `ErrUserNotFound`. Text over 40,000 characters is cut.

## Requests from Slack

```go
body, _ := io.ReadAll(r.Body) // the raw bytes
if err := slack.VerifySignature(signingSecret, r.Header, body, time.Now()); err != nil {
    // errors.Is(err, slack.ErrInvalidSignature): answer 401
}
```

An empty signing secret, a timestamp more than 5 minutes off and a wrong signature are refused.
