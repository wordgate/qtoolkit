package growth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// minSecret is the shortest accepted growth.secret, in bytes.
const minSecret = 32

// ErrNoSecret is returned by Token when growth.secret is missing or shorter than 32 bytes.
var ErrNoSecret = errors.New("growth: growth.secret must be at least 32 bytes")

// Token returns a signed handoff token saying "this link was issued for user userID".
// Append it to a link that leads to another site or app; growth.js sends it back as
// "gt" and the server links that browser to the user. It never authenticates anyone:
// it only joins analytics identities and expires after ttl.
func Token(userID string, ttl time.Duration) (string, error) {
	secret := []byte(viper.GetString("growth.secret"))
	if len(secret) < minSecret {
		return "", ErrNoSecret
	}
	return tokenFor(userID, time.Now().Add(ttl), secret), nil
}

func tokenFor(userID string, exp time.Time, secret []byte) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(userID)) + "." + strconv.FormatInt(exp.Unix(), 36)
	return payload + "." + mac(payload, secret)
}

func mac(payload string, secret []byte) string {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:16])
}

// verifyToken returns the user a valid, unexpired token was issued for.
func verifyToken(tok string, now time.Time, secret []byte) (string, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", false
	}
	if !hmac.Equal([]byte(parts[2]), []byte(mac(parts[0]+"."+parts[1], secret))) {
		return "", false
	}
	user, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || len(user) == 0 {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[1], 36, 64)
	if err != nil || !now.Before(time.Unix(exp, 0)) {
		return "", false
	}
	return string(user), true
}
