package social

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// msaTenant is the tenant id of Microsoft personal accounts.
const msaTenant = "9188040d-6c67-4c5b-b112-36a304b66dad"

func microsoftEndpoints(tenant string) endpoints {
	b := "https://login.microsoftonline.com/" + tenant
	return endpoints{
		Auth: b + "/oauth2/v2.0/authorize", Token: b + "/oauth2/v2.0/token",
		Keys: b + "/discovery/v2.0/keys", Issuer: "https://login.microsoftonline.com/%s/v2.0",
	}
}

// newMicrosoft: ep.Issuer holds one %s for the tenant id. For common,
// organizations and consumers the token names its own tenant, so the issuer
// is checked against the token's tid claim instead of one fixed value.
// The e-mail is never reported as verified: a tenant administrator can give
// any account any address. The subject is tid:oid, not sub: sub is another value
// for every client id, so a new app registration would lose its users.
func newMicrosoft(clientID, secret, tenant string, ep endpoints) *provider {
	pinned := !strings.EqualFold(tenant, "common") && tenant != "organizations" && tenant != "consumers"
	return &provider{
		name: "microsoft", oidc: true,
		oauth: oauth2.Config{ClientID: clientID, ClientSecret: secret, Scopes: []string{"openid", "email", "profile"},
			Endpoint: oauth2.Endpoint{AuthURL: ep.Auth, TokenURL: ep.Token, AuthStyle: oauth2.AuthStyleInParams}},
		identity: func(ctx context.Context, tok *oauth2.Token, nonce string) (Identity, error) {
			v := oidc.NewVerifier("", oidc.NewRemoteKeySet(ctx, ep.Keys), &oidc.Config{
				ClientID: clientID, SkipIssuerCheck: true, SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256}})
			idt, err := verifyIDToken(ctx, v, tok, nonce)
			if err != nil {
				return Identity{}, err
			}
			var cl struct {
				Tid               string `json:"tid"`
				Oid               string `json:"oid"`
				Email             string `json:"email"`
				PreferredUsername string `json:"preferred_username"`
				Name              string `json:"name"`
			}
			if err := idt.Claims(&cl); err != nil {
				return Identity{}, err
			}
			if cl.Tid == "" || strings.ContainsAny(cl.Tid, "/?#") || idt.Issuer != fmt.Sprintf(ep.Issuer, cl.Tid) {
				return Identity{}, errors.New("issuer does not match tid")
			}
			// Tenant GUIDs are case-insensitive. organizations and consumers split the
			// account classes: personal accounts all live in one tenant.
			personal := strings.EqualFold(cl.Tid, msaTenant)
			if (pinned && !strings.EqualFold(cl.Tid, tenant)) ||
				(tenant == "organizations" && personal) || (tenant == "consumers" && !personal) {
				return Identity{}, errors.New("token is from a tenant this login does not accept")
			}
			if cl.Oid == "" {
				return Identity{}, errors.New("token has no oid")
			}
			email := cl.Email
			if email == "" && strings.Contains(cl.PreferredUsername, "@") {
				email = cl.PreferredUsername
			}
			return Identity{Provider: "microsoft", Subject: strings.ToLower(cl.Tid + ":" + cl.Oid), Email: email, Name: cl.Name}, nil
		},
	}
}
