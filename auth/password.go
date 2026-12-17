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

// passwordParams are the OWASP argon2id settings for 19 MiB. Fixed instead of
// argon2id.DefaultParams (64 MiB, parallelism by core count), so a small server
// survives many logins at once.
var passwordParams = &argon2id.Params{Memory: 19456, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32}

// comparePasswordAndHash is a variable so a test can count how often argon2 runs.
var comparePasswordAndHash = argon2id.ComparePasswordAndHash

var (
	dummyOnce sync.Once
	dummyHash string
)

// HashPassword returns an argon2id hash of pw, 8 to 256 characters long.
func HashPassword(pw string) (string, error) {
	if err := validPassword(pw); err != nil {
		return "", err
	}
	return argon2id.CreateHash(pw, passwordParams)
}

func validPassword(pw string) error {
	if n := utf8.RuneCountInString(pw); n < minPasswordLen || n > maxPasswordLen {
		return api.Invalid("password", "must be 8 to 256 characters")
	}
	return nil
}

// CheckPassword reports whether pw matches hash. An empty hash (no such
// account, or none with a password) is checked against a dummy hash, so an
// unknown account takes as long as a wrong password. So does a hash that is not
// argon2id, which is an error.
func CheckPassword(pw, hash string) (bool, error) {
	if hash == "" {
		spendTime(pw)
		return false, nil
	}
	ok, err := comparePasswordAndHash(pw, hash)
	if err != nil {
		spendTime(pw) // an unreadable hash was refused before any argon2 ran
	}
	return ok, err
}

// spendTime takes as long as checking a password.
func spendTime(pw string) {
	dummyOnce.Do(func() {
		dummyHash, _ = argon2id.CreateHash("dummy password", passwordParams)
	})
	_, _ = comparePasswordAndHash(pw, dummyHash)
}
