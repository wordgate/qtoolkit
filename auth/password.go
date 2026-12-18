package auth

import (
	"crypto/sha256"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/alexedwards/argon2id"
	"github.com/go-crypt/crypt/algorithm/pbkdf2"
	"github.com/wordgate/qtoolkit/api"
	"golang.org/x/crypto/bcrypt"
)

const (
	minPasswordLen = 8
	maxPasswordLen = 256

	// What the hashes of older services begin with: bcrypt ($2a$, $2b$, $2y$), and
	// PBKDF2 as go-crypt and passlib write it.
	bcryptPrefix = "$2"
	pbkdf2Prefix = "$pbkdf2-sha256$"
)

// refusalTime is when CheckPassword answers that a password is wrong. One check takes
// about 20 ms with argon2id and 50 ms with bcrypt (cost 10) or PBKDF2 (310,000 rounds)
// on a server of 2026, which would tell who has an account with an old hash. A variable
// so that tests need not wait.
var refusalTime = 250 * time.Millisecond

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

// CheckPassword reports whether pw matches hash: argon2id, or bcrypt or PBKDF2-SHA256 of
// an older service. An empty hash (no such account, or none with a password) is checked
// against a dummy hash, so an unknown account takes as long as a wrong password. So does
// a hash of any other kind, which is an error. Whatever the hash, a refusal comes no
// sooner than 250 ms after the call.
func CheckPassword(pw, hash string) (bool, error) {
	answer := time.Now().Add(refusalTime)
	ok, err := matches(pw, hash)
	if err != nil || hash == "" {
		spendTime(pw) // no hash, or an unreadable one, was refused before any argon2 ran
	}
	if !ok {
		time.Sleep(time.Until(answer))
	}
	return ok, err
}

func matches(pw, hash string) (bool, error) {
	switch {
	case hash == "":
		return false, nil
	case strings.HasPrefix(hash, bcryptPrefix):
		err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw))
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return false, nil
		}
		return err == nil, err
	case strings.HasPrefix(hash, pbkdf2Prefix):
		digest, err := pbkdf2.Decode(hash)
		if err != nil {
			return false, err
		}
		// Match compares as many bytes as are stored: a key that was cut off would open for
		// other passwords too.
		if d, ok := digest.(*pbkdf2.Digest); !ok || len(d.Key()) != sha256.Size {
			return false, errors.New("the key of the PBKDF2 hash does not have 32 bytes")
		}
		return digest.MatchAdvanced(pw)
	}
	return comparePasswordAndHash(pw, hash)
}

// outdated reports whether hash, which pw matches, is of an older service and can be
// replaced by an argon2id hash of pw. The old formats take some passwords for the same,
// and the hash of another than the user's would lock the user out: bcrypt reads only 72
// bytes, and both fill a password up, PBKDF2 with NULs, bcrypt with a NUL and the
// password again.
func outdated(pw, hash string) bool {
	if strings.Contains(pw, "\x00") {
		return false
	}
	return strings.HasPrefix(hash, bcryptPrefix) && len(pw) < 72 || strings.HasPrefix(hash, pbkdf2Prefix)
}

// spendTime takes as long as checking a password.
func spendTime(pw string) {
	dummyOnce.Do(func() {
		dummyHash, _ = argon2id.CreateHash("dummy password", passwordParams)
	})
	_, _ = comparePasswordAndHash(pw, dummyHash)
}
