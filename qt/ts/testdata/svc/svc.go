// Package svc is the service the tests write TypeScript for.
package svc

import (
	"encoding/json"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

type Role string

const (
	Owner  Role = "owner"
	Member Role = "member"
)

// Tag has no constants: any string.
type Tag string

type Base struct {
	ID        string    `json:"id"`
	CreatedAt time.Time `json:"createdAt"`
}

type Audit struct {
	By string `json:"by"`
}

// Price writes itself: its JSON cannot be read from the struct.
type Price struct{ cents int64 }

func (p Price) MarshalJSON() ([]byte, error) { return json.Marshal(p.cents) }

type Account struct {
	Base
	*Audit
	Name     string         `json:"name"`
	Role     Role           `json:"role"`
	Tags     []Tag          `json:"tags"`
	Avatar   []byte         `json:"avatar"`
	Manager  *Account       `json:"manager"`
	Note     string         `json:"note,omitempty"`
	Extra    map[string]int `json:"extra"`
	Meta     any            `json:"meta"`
	Price    Price          `json:"price"`
	Password string         `json:"-"`
	secret   string
	Plain    bool
}

// Profile is both a body and an answer.
type Profile struct {
	Name  string  `json:"name" binding:"required,max=50"`
	Bio   string  `json:"bio"`
	Phone *string `json:"phone"`
}

// Wrap is generic: each instance is its own type.
type Wrap[T any] struct {
	Data T `json:"data"`
}

func New() *gin.Engine {
	r := gin.New()
	r.GET("/healthz", health()) // made by a call, like the handlers of a kit: not seen
	Mount(r.Group("/v1"))
	return r
}

func Mount(g gin.IRouter) {
	g.GET("/accounts", listAccounts)
	acc := g.Group("/accounts/:account")
	acc.GET("", auth, getAccount)
	acc.PUT("/profile", putProfile)
	acc.DELETE("/files/:file", deleteFile)
	g.POST("/search", search)
	g.GET("/wrap/a", wrapA)
	g.GET("/wrap/b", wrapB)
}

func health() gin.HandlerFunc { return func(c *gin.Context) { c.Status(204) } }

func auth(c *gin.Context) { c.Next() }

func listAccounts(c *gin.Context) {
	p := api.PageFrom(c)
	var rows []Account
	api.List(c, rows, p)
}

func getAccount(c *gin.Context) { answer(c) }

func answer(c *gin.Context) { api.Answer(c, &Account{}, nil) }

func putProfile(c *gin.Context) {
	var p Profile
	if err := api.Bind(c, &p); err != nil {
		api.Fail(c, err)
		return
	}
	api.OK(c, p)
}

func deleteFile(c *gin.Context) { api.OK(c, nil) }

func search(c *gin.Context) {
	var in struct {
		Q    string `json:"q" binding:"required"`
		Tags []Tag  `json:"tags"`
	}
	if err := api.Bind(c, &in); err != nil {
		api.Fail(c, err)
		return
	}
	api.OK(c, gin.H{"total": 3, "hits": []string{}})
}

func wrapA(c *gin.Context) { api.OK(c, Wrap[Profile]{}) }

func wrapB(c *gin.Context) { api.OK(c, Wrap[int]{}) }
