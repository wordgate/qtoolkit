package totp

import (
	"encoding/base32"
	"net/url"
	"regexp"
	"testing"
	"time"

	otptotp "github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rfcSecret is the RFC 6238 test secret "12345678901234567890" in base32.
const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

func at(unix int64) time.Time { return time.Unix(unix, 0).UTC() }

// codeAt is the code an authenticator app shows for step s.
func codeAt(t *testing.T, secret string, step int64) string {
	t.Helper()
	c, err := otptotp.GenerateCode(secret, at(step*30))
	require.NoError(t, err)
	return c
}

// RFC 6238 appendix B, SHA-1, last six digits of the eight-digit values
// (94287082, 07081804, 14050471, 89005924, 69279037, 65353130).
func TestVerify_RFC6238Vectors(t *testing.T) {
	for _, v := range []struct {
		unix int64
		code string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	} {
		step, ok := Verify(rfcSecret, v.code, 0, at(v.unix))
		assert.True(t, ok, "t=%d", v.unix)
		assert.Equal(t, v.unix/30, step, "t=%d", v.unix)
	}
}

func TestVerify_Wrong(t *testing.T) {
	now := at(1234567890)
	for name, code := range map[string]string{
		"other digits": "005925", "empty": "", "five digits": "00592", "seven digits": "0059244",
		"letters": "abcdef", "spaces": "005 924", "padded": " 005924", "plus": "+05924",
	} {
		_, ok := Verify(rfcSecret, code, 0, now)
		assert.False(t, ok, name)
	}
	_, ok := Verify("not base32 !!", "005924", 0, now)
	assert.False(t, ok, "a broken secret never verifies")
	_, ok = Verify("", "005924", 0, now)
	assert.False(t, ok, "an empty secret never verifies")
}

func TestVerify_Skew(t *testing.T) {
	now := at(1234567890)
	cur := now.Unix() / 30
	for _, c := range []struct {
		offset int64
		ok     bool
	}{{-3, false}, {-2, false}, {-1, true}, {0, true}, {1, true}, {2, false}, {3, false}} {
		step, ok := Verify(rfcSecret, codeAt(t, rfcSecret, cur+c.offset), 0, now)
		assert.Equal(t, c.ok, ok, "offset %d", c.offset)
		if c.ok {
			assert.Equal(t, cur+c.offset, step, "offset %d", c.offset)
		}
	}
}

func TestVerify_ReplayRejected(t *testing.T) {
	now := at(1234567890)
	cur := now.Unix() / 30
	code := codeAt(t, rfcSecret, cur)

	step, ok := Verify(rfcSecret, code, 0, now)
	require.True(t, ok)
	_, ok = Verify(rfcSecret, code, step, now)
	assert.False(t, ok, "the same code twice")

	// lastStep is the step of the code accepted last: a step must be greater.
	for _, c := range []struct {
		code, last int64
		ok         bool
	}{
		{cur, cur - 1, true}, {cur, cur, false}, {cur, cur + 1, false},
		{cur - 1, cur - 2, true}, {cur - 1, cur - 1, false}, {cur - 1, cur, false}, // an older code after a newer one
		{cur + 1, cur, true}, {cur + 1, cur + 1, false},
	} {
		got, ok := Verify(rfcSecret, codeAt(t, rfcSecret, c.code), c.last, now)
		assert.Equal(t, c.ok, ok, "code step %+d, last %+d", c.code-cur, c.last-cur)
		if ok {
			assert.Equal(t, c.code, got)
		}
	}
}

// A code of the previous step is still inside the window, but once the next
// step's code has been used it must not work any more.
func TestVerify_OlderCodeAfterNewerIsRejected(t *testing.T) {
	now := at(1234567890)
	cur := now.Unix() / 30
	step, ok := Verify(rfcSecret, codeAt(t, rfcSecret, cur+1), 0, now)
	require.True(t, ok)
	_, ok = Verify(rfcSecret, codeAt(t, rfcSecret, cur-1), step, now)
	assert.False(t, ok)
	_, ok = Verify(rfcSecret, codeAt(t, rfcSecret, cur), step, now)
	assert.False(t, ok)
}

func TestNew(t *testing.T) {
	secret, u, err := New("Example Co", "ann@example.com")
	require.NoError(t, err)

	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	require.NoError(t, err, "secret is base32")
	assert.GreaterOrEqual(t, len(raw), 20, "at least 160 bits")

	parsed, err := url.Parse(u)
	require.NoError(t, err)
	assert.Equal(t, "otpauth", parsed.Scheme)
	assert.Equal(t, "totp", parsed.Host)
	assert.Equal(t, "/Example Co:ann@example.com", parsed.Path)
	q := parsed.Query()
	assert.Equal(t, secret, q.Get("secret"))
	assert.Equal(t, "Example Co", q.Get("issuer"))
	assert.Equal(t, "6", q.Get("digits"))
	assert.Equal(t, "30", q.Get("period"))
	assert.Equal(t, "SHA1", q.Get("algorithm"))

	other, _, err := New("Example Co", "ann@example.com")
	require.NoError(t, err)
	assert.NotEqual(t, secret, other)

	// what the app shows verifies
	step, ok := Verify(secret, codeAt(t, secret, time.Now().Unix()/30), 0, time.Now())
	assert.True(t, ok)
	assert.Equal(t, time.Now().Unix()/30, step)
}

func TestNew_NeedsIssuerAndAccount(t *testing.T) {
	_, _, err := New("", "a@x.com")
	assert.Error(t, err)
	_, _, err = New("Example", "")
	assert.Error(t, err)
}

var recoveryFormat = regexp.MustCompile(`^[A-Z2-7]{4}(-[A-Z2-7]{4}){3}$`)

func TestRecoveryCodes(t *testing.T) {
	plain, hashes, err := RecoveryCodes()
	require.NoError(t, err)
	require.Len(t, plain, 10)
	require.Len(t, hashes, 10)
	seen := map[string]bool{}
	for i, p := range plain {
		assert.Regexp(t, recoveryFormat, p, "16 base32 characters = 80 bits, in groups of four")
		assert.Equal(t, HashRecovery(p), hashes[i])
		seen[p] = true
	}
	assert.Len(t, seen, 10, "all different")

	again, _, err := RecoveryCodes()
	require.NoError(t, err)
	assert.NotEqual(t, plain, again)
}

func TestHashRecovery_Formatting(t *testing.T) {
	want := HashRecovery("ABCD-EFGH-JKLM-NPQR")
	for _, in := range []string{
		"abcd-efgh-jklm-npqr", "ABCDEFGHJKLMNPQR", "abcd efgh jklm npqr", " ABCD-EFGH JKLM-NPQR\n",
		"abcd--efgh-jklm-npqr", "Abcd-Efgh-Jklm-Npqr",
	} {
		assert.Equal(t, want, HashRecovery(in), "%q", in)
	}
	assert.NotEqual(t, want, HashRecovery("ABCD-EFGH-JKLM-NPQS"))
	assert.NotEqual(t, want, HashRecovery(""))
	assert.NotEqual(t, want, [32]byte{})
}
