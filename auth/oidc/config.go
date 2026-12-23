package oidc

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/viper"
)

const (
	defaultSessionTTL = 720 * time.Hour // as in auth
	minKeyBits        = 2048
)

type config struct {
	issuer, loginURL, deviceURL string
	sessionTTL                  time.Duration
	keys                        []*signingKey
	signing                     *signingKey
	clients                     map[string]*client
	device                      bool // some client uses device codes
}

type signingKey struct {
	kid string
	key *rsa.PrivateKey
}

// loadConfig reads auth.oidc.*, auth.issuer and auth.session_ttl from viper.
func loadConfig() (*config, error) {
	c := &config{
		issuer:     viper.GetString("auth.issuer"),
		loginURL:   viper.GetString("auth.oidc.login_url"),
		deviceURL:  viper.GetString("auth.oidc.device_url"),
		sessionTTL: defaultSessionTTL,
	}
	if c.issuer == "" {
		return nil, errors.New("auth.issuer is required")
	}
	if !isOrigin(c.issuer) {
		return nil, errors.New("auth.issuer must be an https origin such as https://accounts.example.com")
	}
	if viper.IsSet("auth.session_ttl") {
		d, err := time.ParseDuration(viper.GetString("auth.session_ttl"))
		if err != nil || d <= 0 {
			return nil, errors.New(`auth.session_ttl must be a positive duration such as "720h"`)
		}
		c.sessionTTL = d
	}
	if err := checkPage("auth.oidc.login_url", c.loginURL); err != nil {
		return nil, err
	}
	if err := c.loadKeys(); err != nil {
		return nil, err
	}
	if err := c.loadClients(); err != nil {
		return nil, err
	}
	if c.device {
		if err := checkPage("auth.oidc.device_url", c.deviceURL); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// isOrigin reports whether s is scheme and host only: https, or http on this computer.
func isOrigin(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Scheme+"://"+u.Host != s {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && isLoopback(u.Hostname())
}

// isLoopback reports whether host is this computer: a loopback address, localhost or a
// name under it, which resolves only here (RFC 6761, 6.3), as browsers take it.
func isLoopback(host string) bool {
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host).IsLoopback()
}

func checkPage(path, s string) error {
	if s == "" {
		return fmt.Errorf("%s is required", path)
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || strings.ContainsAny(s, "?#") {
		return fmt.Errorf("%s must be an absolute URL without query and fragment", path)
	}
	return nil
}

func (c *config) loadKeys() error {
	signing := viper.GetString("auth.oidc.signing_key")
	if signing == "" {
		return errors.New("auth.oidc.signing_key is required")
	}
	var keys []struct {
		KID        string `mapstructure:"kid"`
		PrivateKey string `mapstructure:"private_key"`
	}
	if err := viper.UnmarshalKey("auth.oidc.keys", &keys); err != nil {
		return errors.New("auth.oidc.keys must be a list of {kid, private_key}")
	}
	for i, k := range keys {
		if k.KID == "" {
			return fmt.Errorf("auth.oidc.keys[%d].kid is required", i)
		}
		if slices.ContainsFunc(c.keys, func(o *signingKey) bool { return o.kid == k.KID }) {
			return fmt.Errorf("auth.oidc.keys[%d].kid %q is listed twice", i, k.KID)
		}
		private := parseRSAKey(k.PrivateKey)
		if private == nil {
			return fmt.Errorf("auth.oidc.keys[%d].private_key must be a PEM-encoded RSA private key of at least %d bits", i, minKeyBits)
		}
		key := &signingKey{kid: k.KID, key: private}
		c.keys = append(c.keys, key)
		if k.KID == signing {
			c.signing = key
		}
	}
	if c.signing == nil {
		return fmt.Errorf("auth.oidc.signing_key %q is not the kid of any entry in auth.oidc.keys", signing)
	}
	return nil
}

// parseRSAKey reads a PEM key (PKCS#8 or PKCS#1); nil if it is anything else or too short.
func parseRSAKey(s string) *rsa.PrivateKey {
	block, _ := pem.Decode([]byte(s))
	if block == nil {
		return nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if key, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			return nil
		}
	}
	private, ok := key.(*rsa.PrivateKey)
	if !ok || private.N.BitLen() < minKeyBits {
		return nil
	}
	return private
}

func (c *config) loadClients() error {
	var clients []*client
	if err := viper.UnmarshalKey("auth.oidc.clients", &clients); err != nil {
		return errors.New("auth.oidc.clients must be a list of clients")
	}
	if len(clients) == 0 {
		return errors.New("auth.oidc.clients is required")
	}
	c.clients = map[string]*client{}
	for i, cl := range clients {
		if err := cl.check(); err != nil {
			return fmt.Errorf("auth.oidc.clients[%d]%w", i, err)
		}
		if c.clients[cl.ID] != nil {
			return fmt.Errorf("auth.oidc.clients[%d].id %q is listed twice", i, cl.ID)
		}
		cl.loginURL = c.loginURL
		c.clients[cl.ID] = cl
		c.device = c.device || cl.Device
	}
	// An audience that is also a client would make that client's ID tokens
	// acceptable as access tokens.
	for i, cl := range clients {
		if c.clients[cl.Audience] != nil {
			return fmt.Errorf("auth.oidc.clients[%d].audience %q is the id of a client", i, cl.Audience)
		}
	}
	return nil
}

func (c *client) check() error {
	if c.ID == "" {
		return errors.New(".id is required")
	}
	if c.Name == "" {
		return errors.New(".name is required")
	}
	if len(c.RedirectList) == 0 && !c.Device {
		return errors.New(" needs redirect_uris or device")
	}
	if c.Reauthenticate && c.Device {
		return errors.New(": reauthenticate does not work with device")
	}
	for _, s := range c.RedirectList {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || strings.Contains(s, "#") ||
			u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
			return fmt.Errorf(".redirect_uris: %q must be https, or http on a loopback address, without fragment", s)
		}
	}
	for _, s := range c.Scopes {
		if name := strings.TrimSuffix(s, "*"); name == "" || strings.ContainsAny(name, "* \t\r\n\"\\") {
			return fmt.Errorf(".scopes: %q is not a scope; only a trailing * after a prefix is a pattern", s)
		}
	}
	if !slices.Contains(c.Scopes, "openid") {
		return errors.New(".scopes must contain openid")
	}
	if c.IdleTTL != "" {
		d, err := time.ParseDuration(c.IdleTTL)
		if err != nil || d <= 0 {
			return errors.New(`.idle_ttl must be a positive duration such as "8760h"`)
		}
		if !slices.Contains(c.Scopes, "offline_access") {
			return errors.New(".idle_ttl needs the scope offline_access")
		}
		c.idleTTL = d
	}
	if c.SecretSHA256 != "" {
		if b, err := hex.DecodeString(c.SecretSHA256); err != nil || len(b) != 32 {
			return errors.New(".secret_sha256 must be the SHA-256 of the secret as 64 hexadecimal digits")
		}
	}
	return nil
}
