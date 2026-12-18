// Package social signs users in with Google, Microsoft and GitHub.
//
// Verified against the providers' documentation and discovery documents on
// 2026-12-17 (measured with curl for Google and Microsoft): Microsoft's
// discovery issuer is the template https://login.microsoftonline.com/{tenantid}/v2.0,
// so the issuer of a token is checked against its own tid claim.
package social

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"golang.org/x/oauth2"

	"github.com/wordgate/qtoolkit/api"
)

// Identity is what a provider says about the user who signed in. Subject is
// the stable key; Email may be empty. Google is authoritative for the address,
// so a service may sign the person in to the existing account of that address,
// when EmailVerified and (the address is @gmail.com or HostedDomain is set).
// Any other verified address (other Google ones, Microsoft, GitHub) does not
// prove present ownership: link only after the person proved it.
type Identity struct {
	Provider      string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	// HostedDomain is the hd of Google's ID token: the Workspace or Cloud domain of the user, empty otherwise.
	HostedDomain string
}

const (
	cookieName      = "auth_social"
	flowTTL         = 10 * time.Minute
	providerTimeout = 8 * time.Second // the user waits for this: stay under 10 s
)

type endpoints struct {
	Auth, Token, Keys, Issuer, API string
}

// provider is one configured login method. identity turns a token response
// into an Identity; nonce is the one the flow started with.
type provider struct {
	name     string
	oauth    oauth2.Config
	identity func(ctx context.Context, tok *oauth2.Token, nonce string) (Identity, error)
	oidc     bool // sends a nonce
}

// Mount adds GET /auth/social/:provider and /auth/social/:provider/callback
// for the providers configured under auth.social. onLogin must write the
// response; returnTo is a local path.
func Mount(r gin.IRouter, onLogin func(c *gin.Context, id Identity, returnTo string)) error {
	var ps []*provider
	for _, name := range []string{"google", "microsoft", "github"} {
		prefix := "auth.social." + name + "."
		id, secret := viper.GetString(prefix+"client_id"), viper.GetString(prefix+"client_secret")
		if id == "" && secret == "" {
			continue
		}
		if id == "" {
			return fmt.Errorf("%sclient_id is required", prefix)
		}
		if secret == "" {
			return fmt.Errorf("%sclient_secret is required", prefix)
		}
		switch name {
		case "google":
			ps = append(ps, newGoogle(id, secret, googleEndpoints))
		case "github":
			ps = append(ps, newGitHub(id, secret, githubEndpoints))
		case "microsoft":
			tenant := viper.GetString(prefix + "tenant")
			if tenant == "" {
				tenant = "common"
			}
			if !validTenant(tenant) {
				return fmt.Errorf("%stenant must be common, organizations, consumers or a tenant id (GUID), not a domain name", prefix)
			}
			ps = append(ps, newMicrosoft(id, secret, tenant, microsoftEndpoints(tenant)))
		}
	}
	if len(ps) == 0 {
		return nil
	}
	base := strings.TrimRight(viper.GetString("auth.issuer"), "/")
	if base == "" {
		return errors.New("auth.issuer is required: it is the public base of the callback URL")
	}
	return mount(r, ps, base, providerTimeout, onLogin)
}

func mount(r gin.IRouter, ps []*provider, base string, timeout time.Duration, onLogin func(*gin.Context, Identity, string)) error {
	byName := map[string]*provider{}
	for _, p := range ps {
		byName[p.name] = p
	}
	h := &handler{byName: byName, base: base, timeout: timeout, onLogin: onLogin, secure: strings.HasPrefix(base, "https://")}
	r.GET("/auth/social/:provider", h.start)
	r.GET("/auth/social/:provider/callback", h.callback)
	return nil
}

type handler struct {
	byName  map[string]*provider
	base    string
	timeout time.Duration
	onLogin func(*gin.Context, Identity, string)
	secure  bool
}

func (h *handler) lookup(c *gin.Context) *provider {
	p := h.byName[c.Param("provider")]
	if p == nil {
		api.Fail(c, api.NewError(http.StatusNotFound, "unknown provider"))
	}
	return p
}

// flow is the state of one login, kept in a cookie on the browser that began it.
type flow struct {
	Provider string `json:"p"`
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	ReturnTo string `json:"r"`
}

func (f flow) encode() string {
	b, _ := json.Marshal(f)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeFlow(s string) (f flow, err error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err == nil {
		err = json.Unmarshal(b, &f)
	}
	return f, err
}

// prefix is where the routes are mounted, e.g. "/auth/social".
func prefix(c *gin.Context) string {
	return path.Dir(strings.TrimSuffix(c.FullPath(), "/callback"))
}

func (h *handler) redirectURL(c *gin.Context, name string) string {
	return h.base + prefix(c) + "/" + name + "/callback"
}

// name and path of the flow cookie. Over https it carries the __Host- prefix
// (Secure, Path=/, no Domain), so a browser refuses a copy planted by a sibling
// subdomain, which would sign the user in to the attacker's account. Over plain
// http, local development only, the prefix cannot be used.
func (h *handler) cookieName() string {
	if h.secure {
		return "__Host-" + cookieName
	}
	return cookieName
}

func (h *handler) cookie(c *gin.Context, value string, maxAge int) {
	p := "/"
	if !h.secure {
		p = prefix(c)
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name: h.cookieName(), Value: value, Path: p, MaxAge: maxAge,
		HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (h *handler) start(c *gin.Context) {
	p := h.lookup(c)
	if p == nil {
		return
	}
	f := flow{
		Provider: p.name, State: rand.Text(), Nonce: rand.Text(),
		Verifier: oauth2.GenerateVerifier(), ReturnTo: localPath(c.Query("returnTo")),
	}
	cfg := p.oauth
	cfg.RedirectURL = h.redirectURL(c, p.name)
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(f.Verifier)}
	if p.oidc {
		opts = append(opts, oauth2.SetAuthURLParam("nonce", f.Nonce))
	}
	h.cookie(c, f.encode(), int(flowTTL.Seconds()))
	c.Redirect(http.StatusFound, cfg.AuthCodeURL(f.State, opts...))
}

func (h *handler) callback(c *gin.Context) {
	p := h.lookup(c)
	if p == nil {
		return
	}
	raw, err := c.Cookie(h.cookieName())
	if err != nil {
		reject(c)
		return
	}
	h.cookie(c, "", -1) // a flow is used once
	f, err := decodeFlow(raw)
	state := c.Query("state")
	if err != nil || f.Provider != p.name || f.Verifier == "" || f.State == "" ||
		subtle.ConstantTimeCompare([]byte(state), []byte(f.State)) != 1 ||
		c.Query("error") != "" || c.Query("code") == "" {
		reject(c)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), h.timeout)
	defer cancel()
	down := &watch{base: http.DefaultTransport}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: h.timeout, Transport: down})
	cfg := p.oauth
	cfg.RedirectURL = h.redirectURL(c, p.name)
	tok, err := cfg.Exchange(ctx, c.Query("code"), oauth2.VerifierOption(f.Verifier))
	var id Identity
	if err == nil {
		id, err = p.identity(ctx, tok, f.Nonce)
	}
	if err != nil {
		if down.failed.Load() || ctx.Err() != nil {
			api.Fail(c, api.NewError(http.StatusServiceUnavailable, "login provider unavailable"))
			return
		}
		reject(c)
		return
	}
	h.onLogin(c, id, localPath(f.ReturnTo))
}

func reject(c *gin.Context) {
	api.Fail(c, api.NewError(http.StatusUnauthorized, "login failed"))
}

// localPath returns p when it is a path on this site and "/" otherwise.
// Browsers drop tabs and newlines and read a backslash as a slash, so any of
// them could turn "/x" into a link to another host.
func localPath(p string) string {
	if p == "" || p[0] != '/' || (len(p) > 1 && (p[1] == '/' || p[1] == '\\')) {
		return "/"
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return "/"
		}
	}
	if u, err := url.Parse(p); err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return p
}

// watch notes when the provider itself fails: no answer, or a 5xx. Errors of
// the libraries cannot tell that from a rejected login (go-oidc wraps key
// fetch errors with %v), so the transport does.
type watch struct {
	base   http.RoundTripper
	failed atomic.Bool
}

func (w *watch) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := w.base.RoundTrip(r)
	if err != nil || resp.StatusCode >= 500 {
		w.failed.Store(true)
	}
	return resp, err
}

var guid = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// validTenant: a token names its tenant by id, so a domain name could never match it.
func validTenant(t string) bool {
	return t == "common" || t == "organizations" || t == "consumers" || guid.MatchString(t)
}
