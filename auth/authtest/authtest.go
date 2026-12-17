// Package authtest configures the auth kit for the tests of a service that signs
// its users in.
package authtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"sync"
	"testing"

	"github.com/spf13/viper"
)

type secrets struct {
	key, code string
	err       error
}

// One set per run, so that a kit of one test accepts the tokens of another.
var once = sync.OnceValue(func() secrets {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return secrets{err: err}
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	code := make([]byte, 32)
	_, _ = rand.Read(code) // never fails
	return secrets{string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), base64.StdEncoding.EncodeToString(code), err}
})

// Configure sets what auth.New and auth.NewCodes require in viper: auth.issuer,
// auth.audience, auth.keys, auth.signing_key and auth.code_secret, with secrets made
// for this run. Set anything else, such as auth.trusted_origins, yourself.
func Configure(t testing.TB) {
	t.Helper()
	s := once()
	if s.err != nil {
		t.Fatalf("authtest: %v", s.err)
	}
	viper.Set("auth.issuer", "https://auth.test")
	viper.Set("auth.audience", "test")
	viper.Set("auth.signing_key", "test")
	viper.Set("auth.keys", []map[string]any{{"kid": "test", "private_key": s.key}})
	viper.Set("auth.code_secret", s.code)
}
