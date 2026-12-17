// Package totp implements time-based one-time passwords (RFC 6238) and recovery
// codes for a second login factor. It keeps no state: the service stores the
// secret, the last accepted step and the recovery code hashes, and must update
// them with a conditional UPDATE (see README).
package totp

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"strings"
	"time"
	"unicode"

	"github.com/pquerna/otp"
	otptotp "github.com/pquerna/otp/totp"
)

const (
	period       = 30 // seconds
	recoveryN    = 10
	recoveryBits = 80
)

// New makes a secret for one account. secret is base32 and is what the service
// stores (encrypted); url is the otpauth:// link for the QR code the user scans.
// Authenticator apps expect 6 digits, a 30 second step and SHA-1, so that is fixed.
func New(issuer, account string) (secret, url string, err error) {
	key, err := otptotp.Generate(otptotp.GenerateOpts{
		Issuer: issuer, AccountName: account,
		Period: period, SecretSize: 20, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
	if err != nil {
		return "", "", err
	}
	return key.Secret(), key.URL(), nil
}

// Verify checks a six digit code at time now. It accepts the code of the
// current step and of one step before and after, and only a step greater than
// lastStep, so a code works once. It returns the step of the code; the caller
// must store it with an UPDATE that only applies while the stored step is still
// smaller, and treat 0 rows changed as a failure.
func Verify(secret, code string, lastStep int64, now time.Time) (step int64, ok bool) {
	if secret == "" || len(code) != 6 {
		return 0, false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	cur := now.Unix() / period
	for s := cur - 1; s <= cur+1; s++ {
		if s <= lastStep {
			continue
		}
		want, err := otptotp.GenerateCodeCustom(secret, time.Unix(s*period, 0), otptotp.ValidateOpts{
			Period: period, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
		})
		if err != nil {
			return 0, false
		}
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			return s, true
		}
	}
	return 0, false
}

// RecoveryCodes makes 10 codes of 80 random bits, written as four groups of
// four letters and digits. The user gets plain once; the service stores hashes.
func RecoveryCodes() (plain []string, hashes [][32]byte, err error) {
	for range recoveryN {
		b := make([]byte, recoveryBits/8)
		if _, err := rand.Read(b); err != nil {
			return nil, nil, err
		}
		s := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
		code := s[0:4] + "-" + s[4:8] + "-" + s[8:12] + "-" + s[12:16]
		plain = append(plain, code)
		hashes = append(hashes, HashRecovery(code))
	}
	return plain, hashes, nil
}

// HashRecovery hashes a recovery code the way a user may type it: case, spaces
// and dashes do not matter. The codes are random and long, so a plain SHA-256
// is enough; there is nothing to guess from.
func HashRecovery(code string) [32]byte {
	norm := strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, code)
	return sha256.Sum256([]byte(norm))
}
