package oidc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
)

// The front stands before the library and enforces what the library leaves open.
// The design document lists what the library does by itself.

const (
	maxQuery   = 16 << 10
	maxBody    = 64 << 10
	retryAfter = "5" // seconds
)

// maxParam bounds what /authorize stores, in bytes.
var maxParam = map[string]int{"state": 512, "nonce": 512, "login_hint": 256, "scope": 1024, "redirect_uri": 2048,
	"prompt": 64, "acr_values": 512, "code_challenge": 128}

// paramName matches every parameter of the protocol.
var paramName = regexp.MustCompile(`^[a-z_]+$`)

// s256 is what a SHA-256 looks like in base64url.
var s256 = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// call is one request to an endpoint. It travels in the context, because the
// library calls storage several times for one request and hands on only its own types.
type call struct {
	arrived time.Time   // when all of it was here
	browser string      // the cookie's value
	request *requestRow // of /authorize/callback
	grant   *Grant      // whose tokens are being issued
	claims  TokenClaims // of the service, for this grant
	// err is why storage refused or failed, when the library's answer to the error
	// would be wrong: it turns a failure of ours into invalid_grant or access_denied.
	err error
}

type callKey struct{}

func callFrom(ctx context.Context) *call {
	c, _ := ctx.Value(callKey{}).(*call)
	return c
}

// fail records a failure of our own. It is logged here and answered without details.
func (p *Provider) fail(ctx context.Context, err error) *oidc.Error {
	slog.ErrorContext(ctx, "oidc: request failed", "error", err)
	if c := callFrom(ctx); c != nil {
		c.err = err
	}
	return oidc.ErrServerError()
}

// Mount registers the protocol's endpoints at the root of r, which must be the
// root of the issuer.
func (p *Provider) Mount(r gin.IRouter) {
	cached := func(h gin.HandlerFunc) gin.HandlerFunc {
		return func(c *gin.Context) { c.Writer.Header().Del("Cache-Control"); h(c) }
	}
	r.Any("/.well-known/openid-configuration", p.endpoint(cached(func(c *gin.Context) {
		c.Data(http.StatusOK, "application/json", p.discovery)
	}), "GET", "HEAD"))
	r.Any("/keys", p.endpoint(cached(p.library), "GET", "HEAD"))
	r.Any("/authorize", p.endpoint(p.authorize, "GET", "POST"))
	r.Any("/authorize/callback", p.endpoint(p.callback, "GET"))
	r.Any("/oauth/token", p.endpoint(noQuery(p.token), "POST"))
	r.Any("/userinfo", p.endpoint(noQuery(p.userinfo), "GET", "POST"))
	r.Any("/revoke", p.endpoint(noQuery(p.revoke), "POST"))
	if p.device {
		r.Any("/device_authorization", p.endpoint(noQuery(p.clientOnly), "POST"))
	}
}

// endpoint checks what holds for every request and parses its form.
func (p *Provider) endpoint(next gin.HandlerFunc, methods ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		cl := &call{}
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		if !slices.Contains(methods, c.Request.Method) {
			c.Header("Allow", strings.Join(methods, ", "))
			refuse(c, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
			return
		}
		if len(c.Request.URL.RawQuery) > maxQuery {
			refuse(c, http.StatusBadRequest, "invalid_request", "query too long")
			return
		}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), callKey{}, cl))
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBody)
		if err := c.Request.ParseForm(); err != nil {
			var tooLong *http.MaxBytesError
			if errors.As(err, &tooLong) {
				refuse(c, http.StatusRequestEntityTooLarge, "invalid_request", "body too long")
				return
			}
			refuse(c, http.StatusBadRequest, "invalid_request", "malformed parameters")
			return
		}
		// Not before the body was read: the sender decides how long that takes, and
		// could otherwise use an old refresh token as if it had come in time.
		cl.arrived = p.time()
		for name, values := range c.Request.Form {
			// The library reads "Prompt" as prompt too, and would see what the checks
			// here do not. An unknown parameter is ignored, as the protocol wants.
			if !paramName.MatchString(name) {
				delete(c.Request.Form, name)
				delete(c.Request.PostForm, name)
				continue
			}
			if len(values) > 1 {
				refuse(c, http.StatusBadRequest, "invalid_request", "a parameter is repeated")
				return
			}
			if limit, ok := maxParam[name]; ok && len(values[0]) > limit {
				refuse(c, http.StatusBadRequest, "invalid_request", name+" is too long")
				return
			}
		}
		next(c)
	}
}

// noQuery refuses parameters in the URL, where logs and proxies keep them.
func noQuery(next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.URL.RawQuery != "" {
			refuse(c, http.StatusBadRequest, "invalid_request", "this endpoint takes no parameters in the URL")
			return
		}
		next(c)
	}
}

// refuse answers with an OAuth error.
func refuse(c *gin.Context, status int, code, description string) {
	body := gin.H{"error": code}
	if description != "" {
		body["error_description"] = description
	}
	c.AbortWithStatusJSON(status, body)
}

func unavailable(c *gin.Context) {
	c.Header("Retry-After", retryAfter)
	refuse(c, http.StatusServiceUnavailable, "temporarily_unavailable", "")
}

// authorize checks a request before the library stores it. Until client and
// redirect URI are known to belong together nothing is redirected.
func (p *Provider) authorize(c *gin.Context) {
	q := c.Request.Form
	cl := p.clients[q.Get("client_id")]
	if cl == nil {
		refuse(c, http.StatusBadRequest, "invalid_request", "This program is not registered here.")
		return
	}
	uri := q.Get("redirect_uri")
	if !cl.redirects(uri) {
		refuse(c, http.StatusBadRequest, "invalid_request", "The redirect_uri is not registered for this program.")
		return
	}
	if c.Request.Method == http.MethodPost {
		// A browser does not send the cookie with a POST from another site. After a
		// redirect it does, and the cookie of the other open requests is kept.
		c.Redirect(http.StatusSeeOther, p.issuer+"/authorize?"+q.Encode())
		return
	}
	if code, description := p.checkAuthorize(q, cl); code != "" {
		c.Redirect(http.StatusFound, errorRedirect(uri, q.Get("state"), code, description))
		return
	}
	b := callFrom(c.Request.Context())
	if b.browser = browserOf(c.Request); b.browser == "" {
		b.browser = newBrowser(c)
	}
	p.library(c)
}

func (p *Provider) checkAuthorize(q url.Values, cl *client) (code, description string) {
	challenge, method := q.Get("code_challenge"), q.Get("code_challenge_method")
	switch {
	case q.Has("request"):
		return "request_not_supported", ""
	case q.Has("request_uri"):
		return "request_uri_not_supported", ""
	case q.Get("response_type") == "":
		return "invalid_request", "response_type is missing"
	case q.Get("response_type") != "code":
		return "unsupported_response_type", ""
	case q.Get("response_mode") != "" && q.Get("response_mode") != "query":
		return "invalid_request", "response_mode must be query"
	case challenge == "" && method == "" && cl.public():
		return "invalid_request", "PKCE is required"
	case (challenge != "" || method != "") && (method != "S256" || !s256.MatchString(challenge)):
		return "invalid_request", "PKCE needs an S256 code_challenge"
	case !slices.Contains(strings.Split(q.Get("scope"), " "), "openid"):
		return "invalid_scope", "the scope openid is missing"
	case q.Get("prompt") == "none" && cl.public():
		// Any program on the computer can claim to be this one (RFC 8252, 8.6), so a
		// person must see a page.
		return "login_required", ""
	}
	return "", ""
}

// errorRedirect is the answer to the program when there is no code.
func errorRedirect(redirectURI, state, code, description string) string {
	u, err := url.Parse(redirectURI) // registered, so it parses
	if err != nil {
		return redirectURI
	}
	q := u.Query()
	q.Set("error", code)
	if description != "" {
		q.Set("error_description", description)
	}
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// callback is where Approve sends the browser: the library makes the code.
func (p *Provider) callback(c *gin.Context) {
	row, err := p.loadRequest(c, c.Request.Form.Get("id"))
	if err != nil {
		p.refusePage(c, err)
		return
	}
	callFrom(c.Request.Context()).request = row
	p.library(c)
}

func (p *Provider) token(c *gin.Context) {
	grantType := oidc.GrantType(c.Request.PostForm.Get("grant_type"))
	switch {
	case grantType == "":
		refuse(c, http.StatusBadRequest, "invalid_request", "grant_type is missing")
		return
	case grantType != oidc.GrantTypeCode && grantType != oidc.GrantTypeRefreshToken && grantType != oidc.GrantTypeDeviceCode:
		refuse(c, http.StatusBadRequest, "unsupported_grant_type", "")
		return
	}
	cl := p.authenticate(c)
	if cl == nil {
		return
	}
	if !op.ValidateGrantType(cl, grantType) {
		refuse(c, http.StatusBadRequest, "unauthorized_client", "")
		return
	}
	p.library(c)
}

// revoke does not stop when the program hangs up: many do not wait for the answer.
func (p *Provider) revoke(c *gin.Context) {
	c.Request = c.Request.WithContext(context.WithoutCancel(c.Request.Context()))
	p.clientOnly(c)
}

// clientOnly lets an authenticated client through to the library.
func (p *Provider) clientOnly(c *gin.Context) {
	if p.authenticate(c) != nil {
		p.library(c)
	}
}

// authenticate identifies the client, or answers 401 and returns nil. The library
// looks a code up, and so uses it up, before it looks at the client. Afterwards
// the request says who the client is in one way only, which the library reads
// alike at every endpoint.
func (p *Provider) authenticate(c *gin.Context) *client {
	r := c.Request
	id, secret := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	ok := !r.PostForm.Has("client_assertion") && !r.PostForm.Has("client_assertion_type")
	if r.Header.Get("Authorization") != "" {
		user, password, basic := r.BasicAuth()
		user, err1 := url.QueryUnescape(user)
		password, err2 := url.QueryUnescape(password)
		ok = ok && basic && err1 == nil && err2 == nil && secret == "" && (id == "" || id == user)
		id, secret = user, password
	}
	cl := p.clients[id]
	if !ok || cl == nil || cl.public() != (secret == "") || !cl.public() && !cl.secretIs(secret) {
		c.Header("WWW-Authenticate", `Basic realm="oauth"`)
		refuse(c, http.StatusUnauthorized, "invalid_client", "")
		return nil
	}
	for _, form := range []url.Values{r.Form, r.PostForm} {
		form.Set("client_id", id)
		form.Del("client_secret")
		// With access_token the library does not look for a refresh token at /revoke.
		form.Del("token_type_hint")
	}
	r.Header.Del("Authorization")
	if !cl.public() {
		r.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	}
	return cl
}

// library passes the request on and corrects the answer.
func (p *Provider) library(c *gin.Context) {
	b := &buffer{header: http.Header{}, status: http.StatusOK}
	p.op.ServeHTTP(b, c.Request)
	redirected := b.status == http.StatusFound
	var refusal *oidc.Error
	switch err := callFrom(c.Request.Context()).err; {
	case errors.As(err, &refusal):
		refuse(c, http.StatusBadRequest, string(refusal.ErrorType), refusal.Description)
	case err != nil && !redirected: // a redirect carries server_error
		unavailable(c)
	case b.status >= 500:
		slog.ErrorContext(c.Request.Context(), "oidc: the library failed", "path", c.Request.URL.Path, "answer", b.String())
		unavailable(c)
	case b.status >= 400 && !strings.HasPrefix(b.header.Get("Content-Type"), "application/json"):
		refuse(c, b.status, "invalid_request", strings.TrimSpace(b.String()))
	default:
		for name, values := range b.header {
			for _, v := range values {
				c.Writer.Header().Add(name, v)
			}
		}
		c.Status(b.status)
		_, _ = c.Writer.Write(b.Bytes())
	}
}

// buffer keeps an answer, all of which are small, until it was looked at.
type buffer struct {
	bytes.Buffer
	header http.Header
	status int
}

func (b *buffer) Header() http.Header    { return b.header }
func (b *buffer) WriteHeader(status int) { b.status = status }

// refusePage answers the browser at an endpoint with an error of loadRequest.
func (p *Provider) refusePage(c *gin.Context, err error) {
	var e *api.Error
	if errors.As(err, &e) {
		refuse(c, e.Code, "invalid_request", e.Message)
		return
	}
	p.fail(c.Request.Context(), err)
	unavailable(c)
}
