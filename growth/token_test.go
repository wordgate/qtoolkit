package growth

import (
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testSecret = []byte("0123456789abcdef0123456789abcdef")
var testExp = time.Unix(1767225600, 0)

func TestToken_Vectors(t *testing.T) {
	assert.Equal(t, "NDI.t85s00.6t2Ljdluv3wjbegWUY0z2g", tokenFor("42", testExp, testSecret))
	assert.Equal(t, "dXNlci3DpA.t85s00.Z-tpjajmvg1tU52PauDjAw", tokenFor("user-ä", testExp, testSecret))
}

func TestVerifyToken(t *testing.T) {
	tok := tokenFor("42", testExp, testSecret)
	uid, ok := verifyToken(tok, testExp.Add(-time.Second), testSecret)
	assert.True(t, ok)
	assert.Equal(t, "42", uid)
	for name, c := range map[string]struct {
		tok    string
		now    time.Time
		secret []byte
	}{
		"expired":     {tok, testExp, testSecret},
		"wrongSecret": {tok, testExp.Add(-time.Second), []byte("ffffffffffffffffffffffffffffffff")},
		"otherUser":   {"Nw.t85s00.6t2Ljdluv3wjbegWUY0z2g", testExp.Add(-time.Second), testSecret},
		"badMac":      {"NDI.t85s00.AAAAAAAAAAAAAAAAAAAAAA", testExp.Add(-time.Second), testSecret},
		"twoParts":    {"NDI.t85s00", testExp.Add(-time.Second), testSecret},
		"badBase36":   {"NDI.!!.6t2Ljdluv3wjbegWUY0z2g", testExp.Add(-time.Second), testSecret},
		"emptyUser":   {tokenFor("", testExp, testSecret), testExp.Add(-time.Second), testSecret},
		"empty":       {"", testExp.Add(-time.Second), testSecret},
	} {
		_, ok := verifyToken(c.tok, c.now, c.secret)
		assert.False(t, ok, name)
	}
}

func TestToken_Secret(t *testing.T) {
	t.Cleanup(func() { viper.Set("growth.secret", "") })
	viper.Set("growth.secret", "short")
	_, err := Token("42", time.Hour)
	assert.ErrorIs(t, err, ErrNoSecret)
	viper.Set("growth.secret", string(testSecret))
	tok, err := Token("42", time.Hour)
	require.NoError(t, err)
	uid, ok := verifyToken(tok, time.Now(), testSecret)
	assert.True(t, ok)
	assert.Equal(t, "42", uid)
}
