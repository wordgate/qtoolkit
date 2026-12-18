// Command example is an account service with one user: the sign-in page and the
// page for device codes, on the kits auth and auth/oidc.
//
//	go run ./example -config config.yml -dsn 'user:password@tcp(127.0.0.1:3306)/example?parseTime=true&loc=UTC'
//
// config.yml has the keys of auth_config.yml and oidc_config.yml. Both pages are
// here: login_url is <issuer>/signin, device_url is <issuer>/device.
package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"errors"
	"flag"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"slices"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/auth/gormstore"
	"github.com/wordgate/qtoolkit/auth/oidc"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// userID is never reused and never changes: programs know the person by it.
const userID = "user-1"

//go:embed pages.html
var pages string

type service struct {
	kit            *auth.Kit
	op             *oidc.Provider
	name, password string
}

func main() {
	config := flag.String("config", "config.yml", "config file")
	dsn := flag.String("dsn", "", "MariaDB DSN")
	addr := flag.String("addr", "localhost:8080", "listen address")
	s := &service{}
	flag.StringVar(&s.name, "user", "jane", "name of the user")
	flag.StringVar(&s.password, "password", "secret", "password of the user")
	flag.Parse()
	viper.SetConfigFile(*config)
	if err := viper.ReadInConfig(); err != nil {
		log.Fatal(err)
	}
	db, err := gorm.Open(mysql.Open(*dsn), &gorm.Config{})
	if err != nil {
		log.Fatal(err)
	}
	r, err := s.routes(db)
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(r.Run(*addr))
}

func (s *service) routes(db *gorm.DB) (*gin.Engine, error) {
	sessions := gormstore.New(db)
	var err error
	if s.kit, err = auth.New(sessions); err != nil {
		return nil, err
	}
	if s.op, err = oidc.New(db, sessions, oidc.Users{Tokens: s.tokens, UserInfo: s.userInfo}); err != nil {
		return nil, err
	}
	if err := errors.Join(sessions.Migrate(), s.op.Migrate()); err != nil {
		return nil, err
	}

	r := gin.New() // without the logger: it writes user codes and request IDs
	r.Use(gin.Recovery())
	r.SetHTMLTemplate(template.Must(template.New("").Parse(pages)))
	s.op.Mount(r)
	p := r.Group("", s.kit.Optional())
	p.GET("/signin", s.signInPage)
	p.POST("/signin", s.signIn)
	p.POST("/signin/approve", s.approve)
	p.POST("/signin/deny", s.deny)
	p.GET("/device", s.devicePage)
	p.POST("/device/approve", s.device(func(c *gin.Context, code string) error { return s.op.ApproveDevice(c, code, "pwd") }, "You can go back to the program."))
	p.POST("/device/deny", s.device(s.op.DenyDevice, "The program was refused."))
	p.POST("/signout", s.signOut)
	r.GET("/api/me", s.op.Required("api"), func(c *gin.Context) {
		g, _ := oidc.From(c.Request.Context())
		api.OK(c, g.UserID)
	})
	return r, nil
}

// tokens runs before every token is issued. A real service looks the person up and
// returns oidc.ErrDenied if the account is closed.
func (s *service) tokens(_ context.Context, g oidc.Grant) (oidc.TokenClaims, error) {
	return oidc.TokenClaims{ID: s.claims(g)}, nil
}

func (s *service) userInfo(_ context.Context, g oidc.Grant) (map[string]any, error) {
	return s.claims(g), nil
}

func (s *service) claims(g oidc.Grant) map[string]any {
	claims := map[string]any{}
	if slices.Contains(g.Scopes, "email") {
		claims["email"], claims["email_verified"] = s.name+"@example.com", true
	}
	if slices.Contains(g.Scopes, "profile") {
		claims["name"] = s.name
	}
	return claims
}

func (s *service) signInPage(c *gin.Context) {
	req, err := s.op.Request(c, c.Query("request"))
	switch {
	case err != nil:
		failed(c, err)
	case req.Silent:
		s.approve(c)
	case req.SignIn:
		c.HTML(http.StatusOK, "signin", gin.H{"User": req.LoginHint, "Request": c.Query("request")})
	default:
		c.HTML(http.StatusOK, "continue", gin.H{"Client": req.ClientName, "Scopes": req.Scopes, "Request": c.Query("request")})
	}
}

// signIn is the place of the auth kit's PasswordLogin or CodeLogin, which limit
// the attempts. It goes back to the page it came from.
func (s *service) signIn(c *gin.Context) {
	if c.PostForm("user") != s.name || subtle.ConstantTimeCompare([]byte(c.PostForm("password")), []byte(s.password)) != 1 {
		c.HTML(http.StatusUnauthorized, "signin", gin.H{"User": c.PostForm("user"),
			"Request": c.Query("request"), "Code": c.Query("user_code"), "Wrong": true})
		return
	}
	tokens, err := s.kit.Login(c.Request.Context(), userID)
	if err == nil {
		err = s.kit.SetCookies(c, tokens)
	}
	if err != nil {
		failed(c, err)
		return
	}
	back := "/signin?request=" + url.QueryEscape(c.Query("request"))
	if code := c.Query("user_code"); code != "" {
		back = "/device?user_code=" + url.QueryEscape(code)
	}
	c.Redirect(http.StatusSeeOther, back)
}

func (s *service) approve(c *gin.Context) {
	to, err := s.op.Approve(c, c.Query("request"), nil, "pwd")
	if err != nil {
		failed(c, err)
		return
	}
	c.Redirect(http.StatusSeeOther, to)
}

func (s *service) deny(c *gin.Context) {
	to, err := s.op.Deny(c, c.Query("request"))
	if err != nil {
		failed(c, err)
		return
	}
	c.Redirect(http.StatusSeeOther, to)
}

// devicePage asks before it approves, also when the code came with the address:
// the link may be somebody else's. A real service limits the attempts, for example
// with auth.Limiter.
func (s *service) devicePage(c *gin.Context) {
	code := c.Query("user_code")
	if code == "" {
		c.HTML(http.StatusOK, "code", nil)
		return
	}
	if _, ok := auth.From(c.Request.Context()); !ok {
		c.HTML(http.StatusOK, "signin", gin.H{"Code": code})
		return
	}
	d, err := s.op.Device(c, code)
	if err != nil {
		failed(c, err)
		return
	}
	c.HTML(http.StatusOK, "device", gin.H{"Client": d.ClientName, "Scopes": d.Scopes, "Code": code})
}

func (s *service) device(answer func(c *gin.Context, code string) error, done string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := answer(c, c.Query("user_code")); err != nil {
			failed(c, err)
			return
		}
		c.HTML(http.StatusOK, "message", done)
	}
}

// signOut ends every session of the person, and with them what programs got. Do
// the same after a password change.
func (s *service) signOut(c *gin.Context) {
	who, ok := auth.From(c.Request.Context())
	if !ok {
		c.HTML(http.StatusOK, "message", "You are not signed in.")
		return
	}
	if err := s.kit.RevokeUser(c.Request.Context(), who.UserID); err != nil {
		failed(c, err)
		return
	}
	c.HTML(http.StatusOK, "message", "You are signed out everywhere.")
}

// failed shows an error of the kits, which is written for the person.
func failed(c *gin.Context, err error) {
	var e *api.Error
	if !errors.As(err, &e) {
		log.Print(err)
		e = api.NewError(http.StatusInternalServerError, "something went wrong")
	}
	c.HTML(e.Code, "message", e.Message)
}
