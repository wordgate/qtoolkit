package auth

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/wordgate/qtoolkit/api"
)

// Principal is who a request acts for, as the access token states it.
type Principal struct {
	UserID    string
	SessionID string
	MFA       bool
	AuthTime  time.Time
}

type claims struct {
	SessionID string `json:"sid"`
	AuthTime  int64  `json:"auth_time"`
	MFA       bool   `json:"mfa"`
}

// keys signs access tokens and lists the public keys of every configured key.
type keys struct {
	issuer, audience string
	ttl              time.Duration
	signer           jose.Signer
	public           jose.JSONWebKeySet
}

// newKeys prepares the issuing side from config: it needs signing_key to name
// one of keys.
func newKeys(c *config) (*keys, error) {
	kids, byKID, err := c.parseKeys()
	if err != nil {
		return nil, err
	}
	signing, ok := byKID[c.SigningKey]
	if !ok {
		return nil, fmt.Errorf("auth.signing_key %q is not the kid of any entry in auth.keys", c.SigningKey)
	}
	signer, err := jose.NewSigner(
		jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: signing, KeyID: c.SigningKey, Algorithm: string(jose.ES256)}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		return nil, errors.New("auth.signing_key cannot sign")
	}
	k := &keys{issuer: c.Issuer, audience: c.Audience, ttl: c.AccessTTL, signer: signer}
	for _, kid := range kids {
		k.public.Keys = append(k.public.Keys, jose.JSONWebKey{
			Key: &byKID[kid].PublicKey, KeyID: kid, Algorithm: string(jose.ES256), Use: "sig",
		})
	}
	return k, nil
}

// sign issues an access token valid from now for the configured lifetime.
func (k *keys) sign(p Principal, now time.Time) (string, error) {
	return jwt.Signed(k.signer).
		Claims(jwt.Claims{
			Issuer:   k.issuer,
			Subject:  p.UserID,
			Audience: jwt.Audience{k.audience},
			IssuedAt: jwt.NewNumericDate(now),
			Expiry:   jwt.NewNumericDate(now.Add(k.ttl)),
		}).
		Claims(claims{SessionID: p.SessionID, AuthTime: p.AuthTime.Unix(), MFA: p.MFA}).
		Serialize()
}

// jwks is the public key set to serve at /.well-known/jwks.json.
func (k *keys) jwks() jose.JSONWebKeySet { return k.public }

// Verifier checks access tokens against local keys or a remote JWKS.
type Verifier struct {
	v *oidc.IDTokenVerifier
}

var (
	errInvalidToken    = api.NewError(http.StatusUnauthorized, "invalid token")
	errKeysUnavailable = api.NewError(http.StatusServiceUnavailable, "signing keys unavailable")

	// jwksTimeout bounds one fetch of the remote JWKS.
	jwksTimeout = 10 * time.Second
)

type unavailableKey struct{}

// remoteKeys marks, per Verify call, that the JWKS could not be fetched: the
// token may be fine, so the caller must not answer 401. go-oidc reports this
// only as an error string, and the verifier flattens errors to text, hence the
// flag in the context; TestRemote_UnreachableIs503 fails if the text changes.
type remoteKeys struct{ *oidc.RemoteKeySet }

func (r remoteKeys) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	payload, err := r.RemoteKeySet.VerifySignature(ctx, jwt)
	if err != nil && strings.HasPrefix(err.Error(), "fetching keys") {
		if flag, ok := ctx.Value(unavailableKey{}).(*bool); ok {
			*flag = true
		}
	}
	return payload, err
}

// NewVerifier reads auth.* from viper. auth.keys gives a fixed key set,
// auth.jwks_url a remote one that is refetched when an unknown kid shows up.
func NewVerifier() (*Verifier, error) {
	c, err := loadConfig()
	if err != nil {
		return nil, err
	}
	var set oidc.KeySet
	switch {
	case len(c.Keys) > 0:
		kids, byKID, err := c.parseKeys()
		if err != nil {
			return nil, err
		}
		static := &oidc.StaticKeySet{}
		for _, kid := range kids {
			static.PublicKeys = append(static.PublicKeys, crypto.PublicKey(&byKID[kid].PublicKey))
		}
		set = static
	case c.JWKSURL != "":
		ctx := oidc.ClientContext(context.Background(), &http.Client{Timeout: jwksTimeout})
		set = remoteKeys{oidc.NewRemoteKeySet(ctx, c.JWKSURL)}
	default:
		return nil, errors.New("auth.keys or auth.jwks_url is required to verify tokens")
	}
	return &Verifier{v: oidc.NewVerifier(c.Issuer, set, &oidc.Config{
		ClientID:             c.Audience,
		SupportedSigningAlgs: []string{string(jose.ES256)},
	})}, nil
}

// Verify checks signature, algorithm, issuer, audience and expiry. Every bad
// token gets the same 401, so the response says nothing about the cause. A 503
// means that the remote keys could not be fetched.
func (v *Verifier) Verify(ctx context.Context, raw string) (Principal, error) {
	unavailable := false
	tok, err := v.v.Verify(context.WithValue(ctx, unavailableKey{}, &unavailable), raw)
	if unavailable {
		return Principal{}, errKeysUnavailable
	}
	if err != nil || tok.Subject == "" {
		return Principal{}, errInvalidToken
	}
	var c claims
	if err := tok.Claims(&c); err != nil {
		return Principal{}, errInvalidToken
	}
	return Principal{UserID: tok.Subject, SessionID: c.SessionID, MFA: c.MFA, AuthTime: time.Unix(c.AuthTime, 0).UTC()}, nil
}
