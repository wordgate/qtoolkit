# nextpay

The SDK for the NextPay payment service: a client for one-time orders, plans, subscriptions and wallets, and the
receiver for the webhooks NextPay sends to your app.

## Configuration

See [`nextpay_config.yml`](./nextpay_config.yml). The client reads viper on first use; there is nothing to set up.

```yaml
nextpay:
  access_key: "YOUR_NEXTPAY_ACCESS_KEY"
```

A test points viper at its fake server and calls `nextpay.ResetForTest()`.

A process that talks to NextPay as more than one app builds a client for each further one:

```go
client, err := nextpay.NewClient(nextpay.Config{AccessKey: key}) // Endpoint: empty = production
ctx = nextpay.WithClient(ctx, client)                            // every call below uses it
```

## Calls

```go
res, err := nextpay.CreateSubscription(ctx, &nextpay.SubscriptionRequest{
    UserID: "user123",
    Email:  "user@example.com",
    Code:   "pro-monthly", // the plan's code
})
// send the payer to res.PaymentURL
```

| Area | Functions |
|---|---|
| Orders | `CreateOrder`, `ConfirmPayment` (returns the Stripe Checkout URL, skipping the hosted page), `GetOrder`, `RefundOrder` |
| Plans | `CreatePlan`, `GetPlan`, `ListPlans`, `UpdatePlan` |
| Subscriptions | `CreateSubscription`, `GrantSubscription`, `GetSubscription`, `SetAutoRenew`, `CancelSubscription`, `RenewSubscription`, `CreatePaymentMethodSession` |
| Wallet | `WalletDeposit`, `WalletDeduct`, `GetWalletBalance`, `GetWalletTransactions` (newest 100) |

## Errors

A call succeeds only on a 2xx answer with `code` 0.

- A non-zero `code` is an `*nextpay.APIError` (`errors.As`).
- Any other non-2xx answer is an error naming the status. Redirects are not followed: the access key would go along.
- A missing `access_key` is `nextpay.ErrNotConfigured`.

Nothing is retried. A request ends after 30 seconds; a deadline on `ctx` shortens that. After a timeout or a broken
connection you do not know whether the server acted: repeat a wallet, refund or grant call with the same
idempotency key.

## Webhooks

```go
r.POST("/webhooks/nextpay", func(c *gin.Context) {
    body, err := io.ReadAll(c.Request.Body)
    if err != nil {
        c.Status(http.StatusInternalServerError)
        return
    }

    evt, err := nextpay.ParseWebhook(body, c.GetHeader("X-NextPay-Signature"), webhookSecret)
    switch {
    case errors.Is(err, nextpay.ErrNotConfigured):
        c.Status(http.StatusInternalServerError) // our fault: NextPay retries
        return
    case err != nil:
        c.Status(http.StatusBadRequest) // NextPay gives up on a 4xx
        return
    }

    // Delivery is at-least-once: if evt.ID was handled already, answer 200 and return.

    switch evt.Type {
    case nextpay.WebhookOrderPaid:
        d, err := evt.OrderData()
        _, _ = d, err
        // fulfil the order for d.UserID / d.ObjectID
    case nextpay.WebhookSubscriptionRenewed:
        // the SDK has no type for subscription data: json.Unmarshal(evt.Data, &yourStruct)
    }

    c.Status(http.StatusOK)
})
```

`ParseWebhook` needs the exact bytes received, so call it before anything parses the body.

| Events | Data |
|---|---|
| `order.paid`, `order.expired`, `order.failed` | `evt.OrderData()` |
| `order.refunded`, `order.refund_failed` | `evt.RefundData()` |
| `order.dispute.opened`, `order.dispute.closed` | decode `evt.Data` |
| `subscription.*` | decode `evt.Data` |

The signature header is `X-NextPay-Signature: t=<unix>,v1=<hex>`, with `HMAC-SHA256(secret, "<t>.<body>")`.
