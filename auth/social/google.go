package social

import (
	"context"
	"errors"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

var googleEndpoints = endpoints{
	Auth:   "https://accounts.google.com/o/oauth2/v2/auth",
	Token:  "https://oauth2.googleapis.com/token",
	Keys:   "https://www.googleapis.com/oauth2/v3/certs",
	Issuer: "https://accounts.google.com",
}

func newGoogle(clientID, secret string, ep endpoints) *provider {
	return &provider{
		name: "google", oidc: true,
		oauth: oauth2.Config{ClientID: clientID, ClientSecret: secret, Scopes: []string{"openid", "email", "profile"},
			Endpoint: oauth2.Endpoint{AuthURL: ep.Auth, TokenURL: ep.Token, AuthStyle: oauth2.AuthStyleInParams}},
		identity: func(ctx context.Context, tok *oauth2.Token, nonce string) (Identity, error) {
			v := oidc.NewVerifier(ep.Issuer, oidc.NewRemoteKeySet(ctx, ep.Keys), &oidc.Config{
				ClientID: clientID, SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256}})
			idt, err := verifyIDToken(ctx, v, tok, nonce)
			if err != nil {
				return Identity{}, err
			}
			var cl struct {
				Email         string `json:"email"`
				EmailVerified bool   `json:"email_verified"`
				Name          string `json:"name"`
				HostedDomain  string `json:"hd"`
			}
			if err := idt.Claims(&cl); err != nil {
				return Identity{}, err
			}
			return Identity{Provider: "google", Subject: idt.Subject, Email: cl.Email,
				EmailVerified: cl.Email != "" && cl.EmailVerified, Name: cl.Name, HostedDomain: cl.HostedDomain}, nil
		},
	}
}

// verifyIDToken checks signature, audience, expiry and the nonce of the id_token in tok.
func verifyIDToken(ctx context.Context, v *oidc.IDTokenVerifier, tok *oauth2.Token, nonce string) (*oidc.IDToken, error) {
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return nil, errors.New("no id_token")
	}
	idt, err := v.Verify(ctx, raw)
	if err != nil {
		return nil, err
	}
	if nonce == "" || idt.Nonce != nonce {
		return nil, errors.New("nonce mismatch")
	}
	return idt, nil
}
