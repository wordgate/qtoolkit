# appstore

In-app purchases on the server: asks Apple's App Store Server API and verifies what Apple signs.

```go
import "github.com/wordgate/qtoolkit/appstore"

// A purchase the app reports: ask Apple by its id.
info, err := appstore.GetTransaction(ctx, "com.example.app", transactionID)

// The webhook for App Store Server Notifications V2; signedPayload is the field in the request's body.
n, err := appstore.ParseNotification(signedPayload)
if err != nil {
	// Not from Apple, or damaged. Nothing of it is returned.
}
if n.Payload.NotificationType == appstore.NotificationType_REFUND { ... n.TransactionInfo ... }

// A transaction signed on the device (StoreKit's Transaction.jwsRepresentation), without asking Apple.
info, err := appstore.VerifyTransaction(jws)

// The subscriptions of the customer who made a transaction, optionally only those in some states.
statuses, err := appstore.GetAllSubscriptionStatuses(ctx, "com.example.app", transactionID, appstore.SubscriptionStatus_Active)
info, err := statuses.Data[0].LastTransactions[0].DecodeTransaction() // DecodeRenewal likewise
```

`GenerateJwtToken(bundleID)` makes the token for an endpoint that this module does not have.

The configuration is in [appstore_config.yml](appstore_config.yml).

## What is verified

Every signed text goes through one function, also the parts inside a notification and in the API's answers:

- `alg` is ES256 and the signature is made with the key of the leaf certificate, a P-256 key;
- `x5c` holds three certificates; leaf and intermediate carry Apple's App Store extensions and chain to Apple Root CA
  G3, which is built in (`AppleRootCAPEM`). The root inside `x5c` is ignored;
- the certificates were valid at `signedDate`. Not now: a device keeps a transaction longer than a certificate lives.

Revocation of certificates is not checked.

## What the caller still checks

Apple signs for every app and every customer with the same certificate. A valid signature does not say that the content
is meant for you:

- **App**: `BundleId` is yours, in `Payload.Data` or `Payload.Summary` and in the transaction.
- **Environment**: `Environment` is the one you accept. Anyone with a test account buys for free in the sandbox, and
  `GetTransaction` finds those purchases too.
- **Transaction**: `TransactionId` and `ProductId` are what you expect. The API also finds a subscription by its
  original id.
- **User**: `AppAccountToken` belongs to the user, if the app sets it. An id is not a secret, and a signed transaction
  can be passed on.
- **State**: `RevocationDate` is zero and `ExpiresDate` is not over. `VerifyTransaction` shows the state at
  `SignedDate`, so ask Apple (`GetTransaction`) before granting anything.
- **Repeats**: a transaction is credited once, a notification (`NotificationUUID`) is handled once. Apple sends a
  notification again until it gets a 2xx.

Of the signed fields Apple may add, only those in the types here are returned. `Payload.Data.SignedTransactionInfo` is
verified and can be decoded for others.

## Production and sandbox

Both lookups ask production first. The sandbox is asked only if production answers

- 404 with `errorCode` 4040010, transaction not found: the sandbox's answer is returned, also if it is an error;
- 401, reported for apps not released yet: the sandbox's answer counts only if it is a success, else production's error
  is returned.

A timeout, 429 or 500 is an error at once: it does not mean that the transaction does not exist. Nothing is retried.

## Tests

A test signs with its own certificate chain and puts the root into `AppleRootCAPEM`; `appstore_test.go` shows how to build
one with Apple's extensions.

The types started from [appstore-notifications-go](https://github.com/izniburak/appstore-notifications-go).
