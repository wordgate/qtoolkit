# auth/totp

Time-based one-time passwords (RFC 6238) and recovery codes for a second login factor. The module keeps
no state and has no configuration: the service stores what it needs and updates it correctly.

```go
secret, url, err := totp.New("Example", user.Email)      // show url as a QR code; store secret encrypted
step, ok := totp.Verify(secret, code, user.LastStep, time.Now())
plain, hashes, err := totp.RecoveryCodes()               // show plain once; store hashes
hash := totp.HashRecovery(typed)                         // case, spaces and dashes do not matter
```

- 6 digits, 30 second step, SHA-1: what authenticator apps support.
- `Verify` accepts the current step and one step on either side, and only a step greater than `lastStep`, so a code
  works once and an older code stops working once a newer one was used.
- A recovery code is 80 random bits, written `ABCD-EFGH-JKLM-NPQR`.

## What the service must do

Reading `LastStep`, calling `Verify` and writing the step back are three separate actions. Two requests with the
same code can both pass `Verify`. Make the write the decision, with a conditional `UPDATE`, and treat 0 rows as a
failure:

```sql
UPDATE users SET totp_last_step = ? WHERE id = ? AND totp_last_step < ?              -- step, id, step
UPDATE recovery_codes SET used_at = UTC_TIMESTAMP() WHERE user_id = ? AND hash = ? AND used_at IS NULL
```

`example_test.go` is this pattern on MariaDB; two requests with one code (30 in the test) succeed once. Also:

- Store the secret encrypted, and the recovery hashes as `BINARY(32)`.
- Count failed attempts with `auth.Limiter`. A six digit code is guessable without a limit.
- After a successful TOTP, log in with `auth.MFA()` so the token says the session has a second factor.
