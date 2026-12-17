package oidc

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	"gorm.io/gorm"
)

// The lifetimes. A grant without offline_access lives as long as a request, its
// code and the access token can take together.
const (
	requestTTL  = 10 * time.Minute
	codeTTL     = time.Minute
	tokenTTL    = 10 * time.Minute // access and ID token
	onlineTTL   = requestTTL + codeTTL + tokenTTL
	deviceTTL   = 10 * time.Minute
	devicePoll  = 5 * time.Second
	reuseWindow = 10 * time.Second // as in auth
)

// ErrDenied is returned by the functions of Users when this person may not have
// this grant, or no longer.
var ErrDenied = errors.New("oidc: denied")

// Grant is what a person gave a program.
type Grant struct {
	// ID is also the ID of the grant's session: auth.Kit.Revoke(ID) ends it.
	ID, UserID, ClientID string
	// Scopes are those the person's program asked for and is registered for.
	Scopes []string
	// AMR and AuthTime say how and when the person signed in.
	AMR      []string
	AuthTime time.Time
}

// TokenClaims are the service's claims in the two tokens.
type TokenClaims struct{ ID, Access map[string]any }

// Users is what the service knows about its people. Both functions get an error
// of their own back as a 503, so that the program tries again; ErrDenied ends
// the attempt. A claim that the kit sets itself is an error.
type Users struct {
	// Tokens runs before a grant is made and before tokens are issued, also on a
	// refresh. Return ErrDenied for somebody who is gone, locked or may not have
	// the scopes.
	Tokens func(context.Context, Grant) (TokenClaims, error)
	// UserInfo returns what /userinfo answers besides sub.
	UserInfo func(context.Context, Grant) (map[string]any, error)
}

// Provider is the OpenID provider of a service.
type Provider struct {
	*config
	db        *gorm.DB
	sessions  auth.SessionStore
	users     Users
	op        *op.Provider
	discovery []byte
	now       func() time.Time
}

// New reads auth.oidc.*, auth.issuer and auth.session_ttl from viper. sessions is
// the store that the service's auth.Kit uses; db keeps the kit's own tables and
// may be another database.
func New(db *gorm.DB, sessions auth.SessionStore, users Users) (*Provider, error) {
	c, err := loadConfig()
	if err != nil {
		return nil, err
	}
	p := &Provider{config: c, db: db, sessions: sessions, users: users, now: time.Now}
	opts := []op.Option{op.WithCORSOptions(nil), op.WithCrypto(randomCode{})}
	if strings.HasPrefix(c.issuer, "http://") { // loopback only, see loadConfig
		opts = append(opts, op.WithAllowInsecure())
	}
	p.op, err = op.NewProvider(&op.Config{
		CodeMethodS256:        true,
		AuthMethodPost:        true,
		GrantTypeRefreshToken: true,
		DeviceAuthorization: op.DeviceAuthorizationConfig{
			Lifetime:     deviceTTL,
			PollInterval: devicePoll,
			UserFormURL:  c.deviceURL,
			UserCode:     op.UserCodeBase20,
		},
	}, storage{p}, op.StaticIssuer(c.issuer), opts...)
	if err != nil {
		return nil, err
	}
	p.discovery, err = json.Marshal(c.document())
	return p, err
}

// document is the discovery document. The library's own one lists grants and
// endpoints that this kit does not offer.
func (c *config) document() map[string]any {
	methods := []string{"none", "client_secret_basic", "client_secret_post"}
	doc := map[string]any{
		"issuer":                                     c.issuer,
		"authorization_endpoint":                     c.issuer + "/authorize",
		"token_endpoint":                             c.issuer + "/oauth/token",
		"userinfo_endpoint":                          c.issuer + "/userinfo",
		"jwks_uri":                                   c.issuer + "/keys",
		"revocation_endpoint":                        c.issuer + "/revoke",
		"response_types_supported":                   []string{"code"},
		"response_modes_supported":                   []string{"query"},
		"subject_types_supported":                    []string{"public"},
		"id_token_signing_alg_values_supported":      []string{"RS256"},
		"token_endpoint_auth_methods_supported":      methods,
		"revocation_endpoint_auth_methods_supported": methods,
		"code_challenge_methods_supported":           []string{"S256"},
		"claims_supported": []string{"iss", "sub", "aud", "exp", "iat", "azp", "client_id", "at_hash", "c_hash",
			"nonce", "auth_time", "amr"},
		"claims_parameter_supported":      false,
		"request_parameter_supported":     false,
		"request_uri_parameter_supported": false,
	}
	if c.device {
		doc["device_authorization_endpoint"] = c.issuer + "/device_authorization"
	}
	var scopes []string
	grants := map[oidc.GrantType]bool{}
	for _, cl := range c.clients {
		for _, g := range cl.GrantTypes() {
			grants[g] = true
		}
		for _, s := range cl.Scopes {
			if !strings.HasSuffix(s, "*") {
				scopes = append(scopes, s)
			}
		}
	}
	slices.Sort(scopes)
	doc["scopes_supported"] = slices.Compact(scopes)
	var types []oidc.GrantType
	for _, g := range []oidc.GrantType{oidc.GrantTypeCode, oidc.GrantTypeRefreshToken, oidc.GrantTypeDeviceCode} {
		if grants[g] {
			types = append(types, g)
		}
	}
	doc["grant_types_supported"] = types
	return doc
}

// verify checks signature, issuer and expiry of a token of this provider. It does
// not tell an access token from an ID token.
func (p *Provider) verify(ctx context.Context, token string) (*oidc.AccessTokenClaims, error) {
	ctx = op.ContextWithIssuer(ctx, p.issuer)
	return op.VerifyAccessToken[*oidc.AccessTokenClaims](ctx, token, p.op.AccessTokenVerifier(ctx))
}

// time is now as the database stores it.
func (p *Provider) time() time.Time { return p.now().UTC().Truncate(time.Microsecond) }

// randomCode replaces the library's encryption. The library encrypts the request's
// ID to make a code; a code is looked up by its hash here, so random text does.
// It also takes any access token for an encrypted one first; nothing decrypts.
type randomCode struct{}

func (randomCode) Encrypt(string) (string, error) { return rand.Text() + rand.Text(), nil }
func (randomCode) Decrypt(string) (string, error) { return "", errors.ErrUnsupported }

// storage is what the library calls. It is not Provider itself, so that the
// library's methods are not part of the kit's API.
type storage struct{ p *Provider }

type publicKey struct{ *signingKey }

func (k *signingKey) ID() string                                  { return k.kid }
func (k *signingKey) SignatureAlgorithm() jose.SignatureAlgorithm { return jose.RS256 }
func (k *signingKey) Key() any                                    { return k.key }
func (k publicKey) Algorithm() jose.SignatureAlgorithm            { return jose.RS256 }
func (k publicKey) Use() string                                   { return "sig" }
func (k publicKey) Key() any                                      { return &k.key.PublicKey }

func (s storage) SigningKey(context.Context) (op.SigningKey, error) { return s.p.signing, nil }

func (s storage) SignatureAlgorithms(context.Context) ([]jose.SignatureAlgorithm, error) {
	return []jose.SignatureAlgorithm{jose.RS256}, nil
}

func (s storage) KeySet(context.Context) ([]op.Key, error) {
	var keys []op.Key
	for _, k := range s.p.keys {
		keys = append(keys, publicKey{k})
	}
	return keys, nil
}

func (s storage) GetClientByClientID(_ context.Context, id string) (op.Client, error) {
	if c := s.p.clients[id]; c != nil {
		return c, nil
	}
	return nil, oidc.ErrInvalidClient()
}

func (s storage) AuthorizeClientIDSecret(_ context.Context, id, secret string) error {
	if c := s.p.clients[id]; c != nil && c.secretIs(secret) {
		return nil
	}
	return oidc.ErrInvalidClient()
}

// What follows is required by the library's interface and not reached: the front
// does not let the requests through that would call it.

func (storage) Health(context.Context) error { return errors.ErrUnsupported }

func (storage) TerminateSession(context.Context, string, string) error { return errors.ErrUnsupported }

func (storage) SetUserinfoFromToken(context.Context, *oidc.UserInfo, string, string, string) error {
	return errors.ErrUnsupported
}

func (storage) SetIntrospectionFromToken(context.Context, *oidc.IntrospectionResponse, string, string, string) error {
	return errors.ErrUnsupported
}

func (storage) GetPrivateClaimsFromScopes(context.Context, string, string, []string) (map[string]any, error) {
	return nil, errors.ErrUnsupported
}

func (storage) GetKeyByIDAndClientID(context.Context, string, string) (*jose.JSONWebKey, error) {
	return nil, errors.ErrUnsupported
}

func (storage) ValidateJWTProfileScopes(context.Context, string, []string) ([]string, error) {
	return nil, errors.ErrUnsupported
}
