package auth

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wordgate/qtoolkit/api"
)

const unreadableHash = "$scrypt$ln=16,r=8,p=1$aM15713r3Xsvxbi31lqr1Q$nFNh2CVHVjNldFVKDHDlm4CbdRSCdEBsjjJxD+iCs5E"

func TestCheckPassword_RoundTrip(t *testing.T) {
	h, err := HashPassword("correct horse")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(h, "$argon2id$"))
	assert.NotContains(t, h, "correct horse")
	ok, err := CheckPassword("correct horse", h)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestHashPassword_SaltsEveryHash(t *testing.T) {
	a, err := HashPassword("correct horse")
	require.NoError(t, err)
	b, err := HashPassword("correct horse")
	require.NoError(t, err)
	assert.NotEqual(t, a, b)
}

func TestCheckPassword_Wrong(t *testing.T) {
	h, err := HashPassword("correct horse")
	require.NoError(t, err)
	ok, err := CheckPassword("battery staple", h)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestCheckPassword_EmptyHashDoesWork(t *testing.T) {
	var calls atomic.Int32
	orig := comparePasswordAndHash
	comparePasswordAndHash = func(pw, hash string) (bool, error) {
		calls.Add(1)
		return orig(pw, hash)
	}
	t.Cleanup(func() { comparePasswordAndHash = orig })

	ok, err := CheckPassword("whatever1", "")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.EqualValues(t, 1, calls.Load())

	h, err := HashPassword("correct horse")
	require.NoError(t, err)
	calls.Store(0)
	_, err = CheckPassword("correct horse", h)
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load())
}

// A hash that cannot be read is refused at once, which would tell that the account
// exists: an unknown one takes as long as argon2.
func TestCheckPassword_MalformedHashTakesAsLong(t *testing.T) {
	ran := 0
	orig := comparePasswordAndHash
	comparePasswordAndHash = func(pw, hash string) (bool, error) {
		ok, err := orig(pw, hash)
		if err == nil {
			ran++
		}
		return ok, err
	}
	t.Cleanup(func() { comparePasswordAndHash = orig })
	_, err := CheckPassword("whatever1", unreadableHash)
	require.Error(t, err)
	assert.Equal(t, 1, ran)
}

func TestCheckPassword_MalformedHashIsError(t *testing.T) {
	ok, err := CheckPassword("whatever1", "not a hash")
	require.Error(t, err)
	assert.False(t, ok)
	assert.NotContains(t, err.Error(), "whatever1")
}

func TestHashPassword_Length(t *testing.T) {
	for name, tc := range map[string]struct {
		pw string
		ok bool
	}{
		"7 characters":           {"1234567", false},
		"8 characters":           {"12345678", true},
		"8 multibyte":            {"密码密码密码密码", true},
		"256 characters":         {strings.Repeat("a", 256), true},
		"257 characters":         {strings.Repeat("a", 257), false},
		"256 multibyte":          {strings.Repeat("密", 256), true},
		"7 multibyte (21 bytes)": {"密码密码密码密", false},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := HashPassword(tc.pw)
			if tc.ok {
				require.NoError(t, err)
				assert.NotEmpty(t, h)
				return
			}
			var e *api.Error
			require.ErrorAs(t, err, &e)
			assert.Equal(t, http.StatusUnprocessableEntity, e.Code)
			assert.Contains(t, e.Fields, "password")
			assert.Empty(t, h)
		})
	}
}

func TestHashPassword_FixedParameters(t *testing.T) {
	h, err := HashPassword("correct horse")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$"), h)
	// 16 byte salt and 32 byte key, base64 without padding: 22 and 43 characters.
	parts := strings.Split(h, "$")
	require.Len(t, parts, 6)
	assert.Len(t, parts[4], 22)
	assert.Len(t, parts[5], 43)
}

func TestCheckPassword_DummyHashUsesTheSameParameters(t *testing.T) {
	var seen string
	orig := comparePasswordAndHash
	comparePasswordAndHash = func(pw, hash string) (bool, error) {
		seen = hash
		return orig(pw, hash)
	}
	t.Cleanup(func() { comparePasswordAndHash = orig })
	_, err := CheckPassword("whatever1", "")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(seen, "$argon2id$v=19$m=19456,t=2,p=1$"), seen)
}
