package social

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"golang.org/x/oauth2"
)

var githubEndpoints = endpoints{
	Auth:  "https://github.com/login/oauth/authorize",
	Token: "https://github.com/login/oauth/access_token",
	API:   "https://api.github.com",
}

// newGitHub: GitHub has no id_token, so the user comes from its API. Only a
// primary and verified address is reported; without one the e-mail is empty
// and the login still succeeds.
func newGitHub(clientID, secret string, ep endpoints) *provider {
	return &provider{
		name: "github",
		oauth: oauth2.Config{ClientID: clientID, ClientSecret: secret, Scopes: []string{"read:user", "user:email"},
			Endpoint: oauth2.Endpoint{AuthURL: ep.Auth, TokenURL: ep.Token, AuthStyle: oauth2.AuthStyleInParams}},
		identity: func(ctx context.Context, tok *oauth2.Token, _ string) (Identity, error) {
			client := oauth2.NewClient(ctx, oauth2.StaticTokenSource(tok))
			var u struct {
				ID    int64  `json:"id"`
				Login string `json:"login"`
				Name  string `json:"name"`
			}
			if err := getJSON(ctx, client, ep.API+"/user", &u); err != nil {
				return Identity{}, err
			}
			if u.ID == 0 {
				return Identity{}, fmt.Errorf("github user has no id")
			}
			var emails []struct {
				Email    string `json:"email"`
				Primary  bool   `json:"primary"`
				Verified bool   `json:"verified"`
			}
			if err := getJSON(ctx, client, ep.API+"/user/emails", &emails); err != nil {
				return Identity{}, err
			}
			id := Identity{Provider: "github", Subject: strconv.FormatInt(u.ID, 10), Name: u.Name}
			if id.Name == "" {
				id.Name = u.Login
			}
			for _, e := range emails {
				if e.Primary && e.Verified {
					id.Email, id.EmailVerified = e.Email, true
				}
			}
			return id, nil
		},
	}
}

func getJSON(ctx context.Context, c *http.Client, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("github %s: status %d", url, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
