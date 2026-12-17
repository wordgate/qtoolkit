package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/viper"
)

const (
	defaultAccessTTL  = 10 * time.Minute
	defaultSessionTTL = 720 * time.Hour
)

type keyConfig struct {
	KID        string `mapstructure:"kid"`
	PrivateKey string `mapstructure:"private_key"`
}

// config is everything under auth.* that the kit itself reads. Social login
// reads auth.social.* in its own module.
type config struct {
	Issuer         string
	Audience       string
	AccessTTL      time.Duration
	SessionTTL     time.Duration
	CookieDomain   string
	TrustedOrigins []string
	SigningKey     string
	Keys           []keyConfig
	CodeSecret     string
	JWKSURL        string
}

// loadConfig reads auth.* from viper and checks what every mode needs. What
// only the issuing service needs (signing_key) is checked by newKeys.
func loadConfig() (*config, error) {
	c := &config{
		Issuer:         viper.GetString("auth.issuer"),
		Audience:       viper.GetString("auth.audience"),
		AccessTTL:      defaultAccessTTL,
		SessionTTL:     defaultSessionTTL,
		CookieDomain:   viper.GetString("auth.cookie_domain"),
		TrustedOrigins: viper.GetStringSlice("auth.trusted_origins"),
		SigningKey:     viper.GetString("auth.signing_key"),
		CodeSecret:     viper.GetString("auth.code_secret"),
		JWKSURL:        viper.GetString("auth.jwks_url"),
	}
	if c.Issuer == "" {
		return nil, errors.New("auth.issuer is required")
	}
	if c.Audience == "" {
		return nil, errors.New("auth.audience is required")
	}
	for path, dst := range map[string]*time.Duration{"auth.access_ttl": &c.AccessTTL, "auth.session_ttl": &c.SessionTTL} {
		if !viper.IsSet(path) {
			continue
		}
		d, err := time.ParseDuration(viper.GetString(path))
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("%s must be a positive duration such as \"10m\"", path)
		}
		*dst = d
	}
	if err := viper.UnmarshalKey("auth.keys", &c.Keys); err != nil {
		return nil, errors.New("auth.keys must be a list of {kid, private_key}")
	}
	if len(c.Keys) > 0 && c.JWKSURL != "" {
		return nil, errors.New("auth.keys and auth.jwks_url are mutually exclusive: an issuing service lists keys, a verify-only service sets jwks_url")
	}
	return c, nil
}

// parseKeys returns the ES256 private keys by kid, in configured order.
func (c *config) parseKeys() ([]string, map[string]*ecdsa.PrivateKey, error) {
	var kids []string
	byKID := map[string]*ecdsa.PrivateKey{}
	for i, kc := range c.Keys {
		if kc.KID == "" {
			return nil, nil, fmt.Errorf("auth.keys[%d].kid is required", i)
		}
		if _, dup := byKID[kc.KID]; dup {
			return nil, nil, fmt.Errorf("auth.keys[%d].kid %q is listed twice", i, kc.KID)
		}
		k, err := parseECKey(kc.PrivateKey)
		if err != nil {
			return nil, nil, fmt.Errorf("auth.keys[%d].private_key %w", i, err)
		}
		kids = append(kids, kc.KID)
		byKID[kc.KID] = k
	}
	return kids, byKID, nil
}

// parseECKey reads a PEM P-256 key (PKCS#8 or SEC1). The error never quotes the key.
func parseECKey(s string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(s))
	if block == nil {
		return nil, errors.New("must be a PEM-encoded ES256 (P-256) private key")
	}
	var key any
	var err error
	if k, e := x509.ParsePKCS8PrivateKey(block.Bytes); e == nil {
		key = k
	} else if k, e := x509.ParseECPrivateKey(block.Bytes); e == nil {
		key = k
	} else {
		err = e
	}
	ec, ok := key.(*ecdsa.PrivateKey)
	if err != nil || !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("must be an ES256 (P-256) private key; RSA and other curves are not supported")
	}
	return ec, nil
}
