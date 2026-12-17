package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	"gorm.io/gorm"
)

// What Request, Approve, Deny and their device twins answer. They are *api.Error,
// so api.Fail shows them to the person.
var (
	errUnknownRequest = api.NewError(http.StatusNotFound, "unknown request: start again in the program")
	errExpired        = api.NewError(http.StatusGone, "the request has expired: start again in the program")
	errAnswered       = api.NewError(http.StatusConflict, "the request has been answered already")
	errSignIn         = api.NewError(http.StatusUnauthorized, "sign in first")
	errForbidden      = api.NewError(http.StatusForbidden, "this account may not use the program")
)

// browserCookie binds a request to the browser that started it. Otherwise
// somebody could start one, have another person approve it by a link and redeem
// the code. It lives as long as the browser and is shared by its requests.
const browserCookie = "__Host-oidc-browser"

func browserOf(r *http.Request) string {
	c, err := r.Cookie(browserCookie)
	if err != nil || len(c.Value) != len(rand.Text()) {
		return ""
	}
	return c.Value
}

func newBrowser(c *gin.Context) string {
	value := rand.Text()
	http.SetCookie(c.Writer, &http.Cookie{Name: browserCookie, Value: value, Path: "/",
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return value
}

func hash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

// CreateAuthRequest stores a request that the front has checked. user is the
// person in the id_token_hint, if there was one.
func (s storage) CreateAuthRequest(ctx context.Context, a *oidc.AuthRequest, user string) (op.AuthRequest, error) {
	cl, call := s.p.clients[a.ClientID], callFrom(ctx)
	row := &requestRow{
		ID: rand.Text(), ClientID: cl.ID, BrowserHash: hash(call.browser),
		CreatedAt: call.arrived, ExpiresAt: call.arrived.Add(requestTTL),
		Params: params{
			RedirectURI: a.RedirectURI, State: a.State, Nonce: a.Nonce, Scopes: cl.grant(a.Scopes),
			Challenge: a.CodeChallenge, Silent: slices.Contains(a.Prompt, oidc.PromptNone),
			MaxAge: a.MaxAge, LoginHint: a.LoginHint, UserID: user,
		},
	}
	if cl.Reauthenticate {
		row.Params.MaxAge = oidc.NewMaxAge(0)
	}
	if err := s.p.db.WithContext(ctx).Create(row).Error; err != nil {
		return nil, s.p.fail(ctx, err)
	}
	return &authRequest{row: row}, nil
}

// loadRequest reads the request of this browser.
func (p *Provider) loadRequest(c *gin.Context, id string) (*requestRow, error) {
	var row requestRow
	err := p.db.WithContext(c.Request.Context()).Where("id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, errUnknownRequest
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(hash(browserOf(c.Request)), row.BrowserHash) != 1 {
		return nil, errUnknownRequest
	}
	if !p.time().Before(row.ExpiresAt) {
		return nil, errExpired
	}
	return &row, nil
}

func (r *requestRow) answered() bool { return r.GrantID != nil || r.DeniedAt != nil }

// Request is what a sign-in page needs to know.
type Request struct {
	ClientID, ClientName string
	// LoginHint is the name that the program proposes for the sign-in form. Anybody
	// can have written it.
	LoginHint string
	// Scopes are those the program will get.
	Scopes []string
	// Silent: the program asked not to show a page. Call Approve at once: it answers
	// the program either way.
	Silent bool
	// SignIn: the person must sign in, now or again, before Approve accepts them.
	SignIn bool
}

// Request returns the authorization request that the sign-in page was opened with,
// as ?request=<id>. Run the auth kit's Optional before it. The error is for
// api.Fail: 404 in another browser, 410 after 10 minutes, 409 once answered.
func (p *Provider) Request(c *gin.Context, id string) (Request, error) {
	row, err := p.loadRequest(c, id)
	if err != nil {
		return Request{}, err
	}
	if row.answered() {
		return Request{}, errAnswered
	}
	s, err := p.session(c)
	if err != nil {
		return Request{}, err
	}
	return Request{ClientID: row.ClientID, ClientName: p.name(row.ClientID), LoginHint: row.Params.LoginHint,
		Scopes: row.Params.Scopes, Silent: row.Params.Silent, SignIn: !p.recent(row, s)}, nil
}

func (p *Provider) name(clientID string) string {
	if cl := p.clients[clientID]; cl != nil {
		return cl.Name
	}
	return clientID
}

// session is the live session of the auth kit that this request came with, or nil.
func (p *Provider) session(c *gin.Context) (*auth.Session, error) {
	who, ok := auth.From(c.Request.Context())
	if !ok {
		return nil, nil
	}
	return p.liveSession(c.Request.Context(), who.SessionID)
}

// liveSession returns nil if the session has ended.
func (p *Provider) liveSession(ctx context.Context, id string) (*auth.Session, error) {
	s, err := p.sessions.Session(ctx, id)
	if err != nil || s == nil || s.RevokedAt != nil || !p.now().Before(s.ExpiresAt) {
		return nil, err
	}
	return s, nil
}

// recent reports whether the person's sign-in is enough for the request.
func (p *Provider) recent(r *requestRow, s *auth.Session) bool {
	if s == nil || r.Params.UserID != "" && r.Params.UserID != s.UserID {
		return false
	}
	switch age := r.Params.MaxAge; {
	case age == nil:
		return true
	case *age == 0: // sign in again: after the request was made
		return s.AuthTime.After(r.CreatedAt)
	default:
		return p.now().Sub(s.AuthTime).Seconds() <= float64(*age)
	}
}

// authRequest is a stored request as the library sees it.
type authRequest struct {
	*tokenRequest // nil until it is approved
	row           *requestRow
}

func (r *authRequest) GetID() string                      { return r.row.ID }
func (r *authRequest) GetACR() string                     { return "" }
func (r *authRequest) GetClientID() string                { return r.row.ClientID }
func (r *authRequest) GetNonce() string                   { return r.row.Params.Nonce }
func (r *authRequest) GetRedirectURI() string             { return r.row.Params.RedirectURI }
func (r *authRequest) GetResponseType() oidc.ResponseType { return oidc.ResponseTypeCode }
func (r *authRequest) GetResponseMode() oidc.ResponseMode { return oidc.ResponseModeQuery }
func (r *authRequest) GetState() string                   { return r.row.Params.State }
func (r *authRequest) Done() bool                         { return r.row.GrantID != nil }

func (r *authRequest) GetCodeChallenge() *oidc.CodeChallenge {
	if r.row.Params.Challenge == "" {
		return nil
	}
	return &oidc.CodeChallenge{Challenge: r.row.Params.Challenge, Method: oidc.CodeChallengeMethodS256}
}

// tokenRequest is a grant as the library sees it while it issues tokens.
type tokenRequest struct {
	*Grant
	aud []string
}

func (r *tokenRequest) GetSubject() string     { return r.UserID }
func (r *tokenRequest) GetAudience() []string  { return r.aud }
func (r *tokenRequest) GetScopes() []string    { return r.Scopes }
func (r *tokenRequest) GetAMR() []string       { return r.AMR }
func (r *tokenRequest) GetAuthTime() time.Time { return r.AuthTime }
