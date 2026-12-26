# appstore, nextpay, exchange, mail, aws/ses: redesign

Status: accepted by the owner on 2026-12-26. Batch 4 of the rebuild.

## Why

Read in the code at 715ef98 and in the services that use it; "run": reproduced by a throwaway program. Each defect gets
a failing test before its fix.

| Module | Defect | What a user sees |
|---|---|---|
| appstore | No JWS signature is checked, only the header's certificate chain (run) | A forged refund passes |
| appstore | A failed chain check is logged; the result is valid, no error | A payload not from Apple is processed |
| appstore | `price` is `int32`, Apple's is `int64` milliunits (run) | VND 2,399,000: paid, never verified |
| appstore | Any production error (timeout, 429, 500) asks the sandbox | An outage reads "no such transaction" |
| appstore | The client's transaction id goes into the path unescaped | Our signed request hits another endpoint |
| appstore | `summary.appAppleId` is a string, Apple's a number | Renewal extension summaries are refused |
| nextpay | An empty webhook secret is accepted | Anyone can send "order.paid" |
| nextpay | A non-2xx JSON answer without `code` is success | A proxy's 502: a deduction "succeeded" |
| nextpay | `SetConfig` loses to what viper holds | A test meant for a fake calls the real server |
| exchange | A caller waiting for a refresh gets `ctx.Err()`, not the stale rate | A price line vanishes |
| exchange | After a failed refresh each waiter fetches again, in turn | An outage: 10 s each, quota burnt |
| mail | A non-ASCII name is encoded together with its address (run) | To/Cc fail; Reply-To unusable |
| mail | An attachment name goes raw into MIME headers (run) | A file name can add headers |
| mail | With no deadline in `ctx` a silent server blocks `Send` | A mail worker hangs until restart |

## Goals and limits

- Each defect above cannot happen, or is an error the caller sees.
- Less API than today. No compatibility: the services move once, after the last batch.
- Not in this batch: the services themselves, `log`.

## Approaches

1. **Fix in place**, keep every function. Smallest diff, but most of the API has no caller.
2. **Fix, delete what nobody uses, fold `aws/ses` into `mail`** (chosen). One module and one publish step fewer.
3. **Each service uses Apple's and others' libraries itself.** k2app already wrote its own signature check; all would.

## Design

### appstore

```go
GetTransaction(ctx, bundleID, id), GetAllSubscriptionStatuses(ctx, bundleID, id, statuses...)    // unchanged
ParseNotification(signedPayload) (*Notification, error)                   // was NewNotification
VerifyTransaction(jws) (*TransactionInfo, error)                          // new: k2app's copy of this goes
GenerateJwtToken(bundleID), AppleRootCAPEM, the constants k2app uses
```

- One function verifies every JWS: `alg` is ES256, `x5c` chains to Apple Root CA G3, leaf and intermediate carry Apple's
  App Store extensions (OIDs 1.2.840.113635.100.6.11.1 and .6.2.1, as k2app checks today), and the signature holds.
- `ParseNotification` returns a nil result and an error if the payload or any signed part inside it fails. No `IsValid`,
  no `recover`. A valid signature does not mean "your app": the caller checks bundle id and environment, as today.
- Sandbox fallback, for both lookups: on 404 with `errorCode` 4040010, ask the sandbox and return its answer. On 401
  (reported for apps not yet released), ask the sandbox, but only its success counts, else return production's error.
  Every other failure is returned as it is.
- A transaction id that is empty, `.` or `..` is refused; any other is path-escaped.
- `Price` is `int64`. `Environment` and `TransactionId` are returned as Apple signed them.
- With no warnings left to log, the dependency on `log` goes. Template and readme get the standard names.

### nextpay

- Keeps: `NewClient`, `WithClient`, `Config{AccessKey, Endpoint}`, `APIError`, `ParseWebhook`, orders (`CreateOrder`,
  `ConfirmPayment`, `GetOrder`, `RefundOrder`), plans (`Create`, `Get`, `List`, `Update`), subscriptions (`Create`,
  `Grant`, `Get`, `SetAutoRenew`, `Cancel`, `Renew(ctx, id, opts)`, `CreatePaymentMethodSession`), wallet (`Deposit`,
  `Deduct`, `GetWalletBalance`, `GetWalletTransactions`), `OrderData`, `RefundData`, order and subscription events.
- Deleted, no caller: pending charges, recharge contracts, `GetOrders`, `DeletePlan`, `GetSubscriptions`, pause and
  resume, `Get`, `VerifyWebhookSignature` (unexported), the other data accessors, their types and event constants.
- `ParseWebhook` with an empty secret returns `ErrNotConfigured`.
- An answer is a success only if it is 2xx and `code` is 0. A non-zero `code` is an `APIError`; any other non-2xx is an
  error naming the status. Redirects are not followed (the access key would go along). No retries, as today.
- `SetConfig` and `nextpay.timeout` go: the limit is 30 s, `ctx` shortens it. Tests use `ResetForTest()` after
  `viper.Set`, or their own client.

### exchange

`GetRates(ctx, currency)` and `ErrStale` are the whole API. `Config`, `Client`, `Get`, `GetError`, `SetConfig`,
`cache_ttl` and `base_currency` go (no config in the four services sets the last two; rates are cached for 1 h).

- Fresh cached rates are returned at once.
- Otherwise one fetch per currency runs, on its own context with a 10 s limit; no caller can cancel it.
- Every caller waits for it until its own `ctx` ends. If the fetch fails or `ctx` ends first, cached rates are
  returned with `ErrStale` and the cause; without them, the cause alone.
- For 1 minute after a failed fetch no new one starts; callers get that answer at once.

### mail (with aws/ses inside)

- API: `Config(prefix)`, `Sender.Check`, `Sender.Send`, `Send`, `Message`, `Attachment`. `ResetForTest` is unexported.
  `mailtest` stays (`example` uses it).
- Every address (To, Cc, Reply-To) is one RFC 5322 address, parsed by `net/mail` before connecting; names are then
  encoded apart from the address, for SMTP and SES alike.
- An attachment name with a control character is an error. Quotes and non-ASCII are encoded (`mime.FormatMediaType`).
- A `ctx` without deadline gets 2 minutes, for SMTP and SES.
- SES is about 40 lines inside `mail`, configured by `<prefix>.*` as today. The module `aws/ses` and the `aws.ses.*`
  keys go: no service imports it.

## Verification

- Tests first, against fake HTTP servers (Apple production and sandbox, NextPay, ExchangeRate), a fake SMTP server and a
  fake SES endpoint. Apple messages are signed by a test chain put into `AppleRootCAPEM`.
- appstore cases: wrong signature, wrong chain, missing OID, a forged nested transaction; each status code against the
  fallback rule; price 2,399,000,000.
- TLA+ in `exchange/spec/`: callers that give up, a fetch that succeeds or fails, the back-off ending. Properties: one
  fetch per currency at a time; a caller with cached rates gets rates; no fetch during the back-off; every caller
  returns. Planted bugs, one each: a second fetch beside a running one; a waiter returning `ctx.Err()` despite cached
  rates; a fetch cancelled with its first caller (property: it ends by itself or by its own limit); no back-off.
- No model elsewhere. After publishing, a service does one real sandbox lookup: a fake cannot show Apple's answers.

## Publish order

Afterwards no module of this batch depends on another (`appstore` drops `log`, `mail` takes in `aws/ses`): one push.
It moves `example` and takes `aws/ses` out of `go.work` and `example/go.mod`. Batch 5's `log` does not touch these.

## Breaks for the services

| Service | Change |
|---|---|
| k2app | `ParseNotification`; `Price` int64; `exchange.GetRates`, not `Get()`; `nextpay` (below); `Send(ctx, msg)` |
| meet | `nextpay.SetConfig` in tests becomes `ResetForTest`. `Send(ctx, msg)` |
| nextpay | `Price` is int64 (rest of `appstore` as is). `Send(ctx, msg)` |
| platform | Nothing |

In `nextpay`, k2app loses `SetConfig` and `Config.Timeout`, and `RenewSubscriptionWith` is `RenewSubscription`. It may
drop its own JWS check and rate back-off. A display name in `To` must now be valid RFC 5322, also over SES.

## Decided by the owner

The `nextpay` module has no customers outside our services as far as we know: pending charges, recharge contracts and
pause/resume are deleted. Git brings them back.
