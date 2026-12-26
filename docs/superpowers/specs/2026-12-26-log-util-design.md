# log, util and the service clients: redesign

Status: accepted by the owner on 2026-12-26. Batch 5 of the rebuild. Decided: only `log` stays for logging, with its present
calls and slog underneath; `slogger` goes; log files and the request log stay; `qt` stays.

## Why

Read at ad61266 and in the services; "ran" was also reproduced by a probe. Each gets a failing test before its fix.

| Module | Defect | What a user sees |
|---|---|---|
| log | Request log writes bodies verbatim (`request.go:60`) | Access keys and webhook secrets in the log |
| log | No size limit on logged bodies (`request.go:22,29`) | One large body is held in memory and written as one line |
| log | Body read error dropped (`request.go:29`) | A cut-off form reaches the handler as complete |
| log | `RequestId` knows only `*gin.Context` (`log.go:96`), ran | A derived context logs `reqId: "background"` |
| log | Log file never checked (`log.go:54-71`) | Unwritable path: every line lost, only stderr says so |
| util | `Decode` accepts anything (`number_encode.go:101`), ran | A wrong invite code is another person's code |
| util | `SecretEmail` shows short names, cuts bytes (`format.go:24`) | `ab@x.com` unmasked; broken non-ASCII text |
| util | `ImageToJpeg`: no size limit (`image.go:47`) | A small crafted avatar exhausts the memory |
| util | `ImageToJpeg` turns transparency black | A transparent PNG avatar gets a black background |
| slack | Webhook error carries the URL, a credential (`slack.go:311`) | The webhook secret in the service log |
| ai | Missing config panics; unlocked error map (`ai.go:159-176`) | Mail task panics; concurrent map write kills all |
| ai | `finish_reason` ignored (`ai.go:226`) | A cut-off translated mail is sent as complete |
| filesearch | Status ignored, last text part wins (`filesearch.go:354-390`) | Empty or half answer with no error |
| geoip | Failed download kept; callers wait 5 min (`geoip.go:55,146`) | No countries until restart; hanging requests |
| geoip | 24 h timer restarts with the process (`geoip.go:229`) | A service deployed daily never refreshes |
| s3 | Empty `url_prefix` gives a relative URL (`s3.go:145`) | `/users/1/avatar.jpeg` stored as the avatar |
| s3, ssm | No deadline (`s3.go:148`, `ssm.go:136`) | A stalled AWS endpoint blocks the request or the start |
| aws/sqs | `ConsumeQueue` prints each message body to stdout (`sqs.go:372`) | Customers' data in the service log |
| aws/sqs | `Consume` deletes a message whose retry failed (`sqs.go:297-311`) | The message is lost |
| aliyun | `Log` can only send over http: its hook prefixes `http://` to any address | Log lines readable on the way |
| aliyun | The SDK's default is http; `Regions` keeps it (`aliyun_ecs.go:22`) | Signed requests go out in the clear |
| aliyun | The instance id goes into JSON unescaped (`aliyun_ecs.go:59,131`) | A quote in it changes the query |
| godaddy | Domain and name go into the path unescaped (`godaddy.go:56,75,81`) | The request, signed with our key, hits another endpoint |
| godaddy | `DomainGetARecord` reads `data[0]` of an empty list (`godaddy.go:88`) | No such record: panic |
| fastgpt | A non-200 error carries the whole answer (`fastgpt.go:232`) | What the server echoes ends up in the log |
| qt ts | Wrong or broken TypeScript (`ts.go`, below), ran | A wrong URL, a missing call, or no compile |

No defect found: `unred`, `qt/gen/table.go` (escaping, DSN redaction, keys, tenant columns read; no database run).

`qt ts` writes what `encoding/json` and gin do, or names `file:line` and writes nothing:

| Input | Today | After |
|---|---|---|
| Router variable assigned twice; mount function given two groups (`:112-161`) | wrong prefix, lost route | error |
| `Group("v1")` (`:222`) | `v1/x`, gin serves `/v1/x` | `/v1/x` |
| Field shadowing an embedded one (`:470`) | `id` twice | the outer one |
| `json:"user-id"`, `gin.H{"x-y": …}` (`:483,341`) | unquoted | `'user-id'` |
| `json:",string"` number; `[4]byte` (`:483,392`) | `number`; `string` | `string`; `number[]` |
| Go type `Page` or `PageQuery` (`:416`) | declared twice | error |

## Goals and limits

- Each defect above cannot happen, or is an error the caller sees.
- Log searches keep working: same field names, level words, time format and request id.
- Issued invite codes keep their ids. A typo inside the alphabet still gives another id: stopping it needs a checksum,
  which would change issued codes.
- What k2app, meet, nextpay, platform and this repository do not call is deleted. `wordgate`, `ancbank` and `pbl` also
  import qtoolkit, at old pinned versions, and are not moved. `aws/sqs`, `aliyun`, `godaddy` and `fastgpt` have no user
  in the four services: the owner keeps them, so only their defects are fixed.
- Not in this batch: the services.

## Approaches

1. **Request log: mask and cap inside the one middleware** (chosen), no option. Leaving it to each service is what
   exposed secrets.
2. **slog prints today's line** (chosen) rather than its defaults (`WARN`, `request_id`, RFC 3339): a few more lines
   of code, and no saved search breaks.

## Design

### log

- Stays: `Debugf`, `Infof`, `Warnf`, `Errorf`, `Error`, `Fatalf`, `WithFields`, `RequestId`, `CTX_REQUEST_ID`,
  `MiddlewareRequestLog`. New: `SetOutput(io.Writer)` for tests. `Trace*`, `Debug`, `Info`, `Warn`, `Fatal`,
  `Panic*` go, and so does logrus.
- `WithFields(ctx, map[string]any)` returns `*log.Entry` with `WithField`, `Info`, `Warn`, `Error`. `logrus.Fields` is
  assignable to it, so those calls still compile.

```text
before  {"level":"warning","msg":"a\u003cb \u0026 c","reqId":"background","time":"2026-12-26 06:36:47.570"}
after   {"time":"2026-12-26 06:36:47.570","level":"warning","msg":"a<b & c","reqId":"background"}
```

- Same fields: `time`, `level`, `msg`, `reqId`; request lines add `request{path,method,params,contentType,body}` and
  `response{contentType,status,size,body,location}` with `msg: ""`. gin's own lines have no `reqId`.
- Same levels: `debug`, `info`, `warning`, `error`, `fatal`. Same time: local, no zone. Same `reqId`; contexts derived
  from the gin context now find it too, `c.Request.Context()` alone still does not.
- Different: key order (a pattern anchored at `{"level"` misses); `<`, `>`, `&` are not `\u`-escaped; a caller's field
  named `level`, `msg` or `time` appears twice instead of as `fields.level`.
- `log.level`, `log.path` and gin's writers as today (`trace` = debug, `fatal` and `panic` = error, unknown = info). A
  path that cannot be opened says why and logs to stdout.
- Request log: in bodies, form values and path parameters, a key containing `password`, `passwd`, `secret`, `token`,
  `authorization`, `accesskey`, `apikey`, `credential` or `privatekey` (case, `_`, `-` ignored) has the value `***`.
  A body over 64 KB is replaced by its size. A read error reaches the handler.
- `slogger` and `slog.level` are deleted; nothing on this machine imports it.

### util

Stays: `NewNumEncoder`, `Encode`, `Decode`, `DbIsDuplicatedErr`, `DbIsNotFoundErr`, `Filter`, `Map`, `GenerateUUID`,
`ImageToJpeg`, `IsDev`, `SecretEmail`, `SetConfigFile`. The rest goes, also the Postgres branch of the duplicate test
(it checks a driver gorm does not use).

- `Decode(code) (uint64, error)`: exactly `length` characters of the alphabet, after today's `ToUpper` when case does
  not count; no trimming. A length of 0 or one whose capacity overflows fails in the constructor.
- Pinned from today's code, before any change (seed 42, both directions, lower-case input too):
  length 6, no case: 0 `SSSSSS`, 1 `Q4BF7Q`, 2 `7E2NB7`, 12345 `VABCDJ`, 1073741823 `KJM9AD`;
  length 8, with case: 1 `KmwKUkBH`, 12345 `usjvXz2Q`, 83733937890624 `2CNyfAaq`.
  A change of alphabet, shuffle (`math/rand`, not v2) or arithmetic fails it. k2app pins pairs of its own seed.
- `SecretEmail`: two runes and `***`; a name of one or two runes is `***`.
- `ImageToJpeg`: over 40 megapixels, read from the header, is an error; transparency becomes white.

### The clients

- **s3, ssm**: `Upload`, `UploadBytes`, `GetParameter`, signatures unchanged; the rest goes. Fixed deadline: 5 min for
  an upload, 30 s for a parameter. `aws.s3.url_prefix` is required.
- **slack**: stays: `Send`, `Sendf`, `SendDM`, `IsConfigured`, `SetConfig`, `Config`, `VerifySignature`, the channel
  and message calls and their errors. Builders, attachments, colors, `GetWebhookURL` go. `SendDM` uses the same API
  call as the rest, so a 429 is a `RateLimitError`. Errors never carry the webhook URL.
- **ai**: `TranslateEmailSubject`, `TranslateEmailBody`, `TranslateWithStyle`; chat, stream, batch, the request
  builder and `Get` go. Reads `ai.default` and `ai.providers.<name>.*` on each call, no environment variables, returns
  every error; a `finish_reason` other than `stop` is one.
- **filesearch**: `Ask`, `Message`, `Result`, `Citation`, the three `With*`. Store management, `Search`, `SetConfig` go
  (k2app's `sync-kb.sh` calls OpenAI itself). A status other than `completed` is an error; text parts are joined.
- **geoip**: `Country` only, and it never waits for a download: without a database it starts one and returns
  `ErrNotInitialized`; later calls retry, at most once a minute. A file older than 24 h is refreshed when opened.
- **unred**: `CreateLink`, `DeleteLink`; `NewClient` and the client methods go. A missing key is named.

### Kept without a user: aws/sqs, aliyun, godaddy, fastgpt

Only the defects above; the API stays, but for `aliyun.Log`.

- **aws/sqs**: no line contains a message body. `Consume` keeps a message only if its retry could not be sent: SQS delivers it
  again. One that has used up its retries is deleted, as today, or it would come back for ever. The delay of a retry is at
  most 900 seconds, the limit of SQS; today the fifth retry asks for 960 and fails.
- **aliyun**: `Log` goes. Its hook cannot use https, and it is a second logger on logrus, while `log` is the only one
  that stays. The ECS and CloudMonitor clients are created with the scheme https, so no request can forget it. Instance
  ids are encoded with `encoding/json`.
- **godaddy**: domain and name are path-escaped; empty, `.` and `..` are refused. No record is an error, not a panic.
- **fastgpt**: a non-200 error names the status only.

## Verification

- Failing test first, on k2ci: suite `go`, and `kits` for `qt`. Slack, OpenAI, unred, geoip, SQS, Aliyun, GoDaddy
  and FastGPT against local servers.
- log: golden lines, a masked key, a large body, a derived context, an unwritable path. qt ts: a case per table row.
- util: the pinned pairs, a round trip, and wrong character, short, long, space and empty codes.
- Publish `log`, then raise it in `appstore` (only `Errorf`, `Warnf`). Update `CLAUDE.md`, `go.work`.

## Breaks for the services

| Service | Change |
|---|---|
| k2app | `InviteCodeID` returns 0 when `Decode` fails, as callers expect; its log emitter and one test drop logrus |
| k2app | AI keys given as `AI_*` variables, if any, move to config |
| meet | About 10 tests that hook `log.WithFields(…).Logger` use `log.SetOutput`; `url_prefix` must be set |
| nextpay | No code change |
| platform | None |
