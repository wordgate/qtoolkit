package auth

import (
	"sync"
	"unicode/utf8"

	"github.com/alexedwards/argon2id"
	"github.com/wordgate/qtoolkit/api"
)

const (
	minPasswordLen = 8
	maxPasswordLen = 256
)

// comparePasswordAndHash is a variable so a test can count how often argon2 runs.
var comparePasswordAndHash = argon2id.ComparePasswordAndHash

var (
	dummyOnce sync.Once
	dummyHash string
)

// HashPassword returns an argon2id hash of pw, 8 to 256 characters long.
func HashPassword(pw string) (string, error) {
	if n := utf8.RuneCountInString(pw); n < minPasswordLen || n > maxPasswordLen {
		return "", api.Invalid("password", "must be 8 to 256 characters")
	}
	return argon2id.CreateHash(pw, argon2id.DefaultParams)
}

// CheckPassword reports whether pw matches hash. An empty hash (no such
// account, or none with a password) is checked against a dummy hash, so an
// unknown account takes as long as a wrong password.
func CheckPassword(pw, hash string) (bool, error) {
	if hash == "" {
		dummyOnce.Do(func() {
			dummyHash, _ = argon2id.CreateHash("dummy password", argon2id.DefaultParams)
		})
		_, _ = comparePasswordAndHash(pw, dummyHash)
		return false, nil
	}
	return comparePasswordAndHash(pw, hash)
}
