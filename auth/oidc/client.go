package oidc

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
)

// client is one entry of auth.oidc.clients. It implements op.Client.
type client struct {
	ID             string   `mapstructure:"id"`
	Name           string   `mapstructure:"name"`
	SecretSHA256   string   `mapstructure:"secret_sha256"`
	Audience       string   `mapstructure:"audience"`
	RedirectList   []string `mapstructure:"redirect_uris"`
	Scopes         []string `mapstructure:"scopes"`
	Reauthenticate bool     `mapstructure:"reauthenticate"`
	Device         bool     `mapstructure:"device"`
	IdleTTL        string   `mapstructure:"idle_ttl"`

	idleTTL  time.Duration // 0: the grant's end is fixed
	loginURL string
}

// public: a program on somebody's computer, which cannot keep a secret.
func (c *client) public() bool { return c.SecretSHA256 == "" }

func (c *client) secretIs(secret string) bool {
	got := sha256.Sum256([]byte(secret))
	want, _ := hex.DecodeString(c.SecretSHA256)
	return !c.public() && subtle.ConstantTimeCompare(got[:], want) == 1
}

// scopeToken is what the protocol allows as a scope (RFC 6749, 3.3). Anything else
// could match a pattern and then be read as two scopes.
var scopeToken = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]+$`)

// grant returns the requested scopes that the client is registered for, each once.
func (c *client) grant(requested []string) []string {
	var granted []string
	for _, s := range requested {
		ok := slices.ContainsFunc(c.Scopes, func(registered string) bool {
			prefix, pattern := strings.CutSuffix(registered, "*")
			return s == registered || pattern && len(s) > len(prefix) && strings.HasPrefix(s, prefix)
		})
		if ok && scopeToken.MatchString(s) && !slices.Contains(granted, s) {
			granted = append(granted, s)
		}
	}
	return granted
}

// redirects reports whether uri is registered. A program on somebody's computer
// listens on whatever port is free, so for a public client an http loopback
// address matches on any port (RFC 8252, 7.3). The library does this too, but it
// ignores the host, the scheme, user information and the fragment.
func (c *client) redirects(uri string) bool {
	if slices.Contains(c.RedirectList, uri) {
		return true
	}
	u, ok := withoutPort(uri)
	return ok && c.public() && slices.ContainsFunc(c.RedirectList, func(registered string) bool {
		r, ok := withoutPort(registered)
		return ok && r == u
	})
}

// withoutPort returns an http loopback URI without its port.
func withoutPort(uri string) (string, bool) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "http" || !isLoopback(u.Hostname()) {
		return "", false
	}
	u.Host = u.Hostname()
	return u.String(), true
}

func (c *client) audience() []string {
	if c.Audience == "" {
		return []string{c.ID}
	}
	return []string{c.ID, c.Audience}
}

func (c *client) GetID() string                    { return c.ID }
func (c *client) RedirectURIs() []string           { return c.RedirectList }
func (c *client) PostLogoutRedirectURIs() []string { return nil }
func (c *client) LoginURL(id string) string        { return c.loginURL + "?request=" + url.QueryEscape(id) }
func (c *client) ResponseTypes() []oidc.ResponseType {
	return []oidc.ResponseType{oidc.ResponseTypeCode}
}

func (c *client) ApplicationType() op.ApplicationType {
	if c.public() {
		return op.ApplicationTypeNative
	}
	return op.ApplicationTypeWeb
}

func (c *client) AuthMethod() oidc.AuthMethod {
	if c.public() {
		return oidc.AuthMethodNone
	}
	return oidc.AuthMethodBasic
}

func (c *client) GrantTypes() []oidc.GrantType {
	var types []oidc.GrantType
	if len(c.RedirectList) > 0 {
		types = append(types, oidc.GrantTypeCode)
	}
	if slices.Contains(c.Scopes, oidc.ScopeOfflineAccess) {
		types = append(types, oidc.GrantTypeRefreshToken)
	}
	if c.Device {
		types = append(types, oidc.GrantTypeDeviceCode)
	}
	return types
}

func (c *client) AccessTokenType() op.AccessTokenType  { return op.AccessTokenTypeJWT }
func (c *client) IDTokenLifetime() time.Duration       { return tokenTTL }
func (c *client) DevMode() bool                        { return false }
func (c *client) ClockSkew() time.Duration             { return 0 }
func (c *client) IsScopeAllowed(string) bool           { return true } // grant decides
func (c *client) IDTokenUserinfoClaimsAssertion() bool { return true }

func same(scopes []string) []string { return scopes }

func (c *client) RestrictAdditionalIdTokenScopes() func([]string) []string     { return same }
func (c *client) RestrictAdditionalAccessTokenScopes() func([]string) []string { return same }
