// Package fixed holds what qt ts once wrote wrong. The program in real serves
// it, and the test compares what qt ts writes with what gin and encoding/json do.
package fixed

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func New() *gin.Engine {
	r := gin.New()
	v1, v2 := r.Group("v1"), r.Group("/v2/")
	noStore(v1)
	noStore(v2)
	r.GET("/", root)
	r.GET("plain", plain)
	v1.GET("", groupRoot)
	v1.GET("relative", relative)
	v1.GET("/slash/", slash)
	v1.Group("deep").GET(":id", param)
	v2.GET("/double", double)

	r.GET("/shadow", shadow)
	r.GET("/tie", tie)
	r.GET("/tagged", tagged)
	r.GET("/keys", keys)
	r.GET("/map", mapKeys)
	r.GET("/quoted", quoted)
	r.GET("/bytes", bytes)
	r.POST("/body", body)
	return r
}

// noStore gets two groups and adds no route: nothing to refuse.
func noStore(g gin.IRouter) { g.Use(func(c *gin.Context) { c.Header("Cache-Control", "no-store") }) }

func root(c *gin.Context)      { api.OK(c, 1) }
func plain(c *gin.Context)     { api.OK(c, 1) }
func groupRoot(c *gin.Context) { api.OK(c, 1) }
func relative(c *gin.Context)  { api.OK(c, 1) }
func slash(c *gin.Context)     { api.OK(c, 1) }
func param(c *gin.Context)     { api.OK(c, c.Param("id")) }
func double(c *gin.Context)    { api.OK(c, 1) }

// Hidden is the type of a shadowed field only: it is not in the JSON.
type Hidden struct{ A int }

type Base struct {
	ID    Hidden `json:"id"`
	Title string `json:"title"`
}

// Outer has an id of its own: encoding/json writes that one.
type Outer struct {
	Base
	ID int `json:"id"`
}

func shadow(c *gin.Context) { api.OK(c, Outer{ID: 1}) }

type Left struct {
	ID   string `json:"id"`
	Size string
	L    int
}

type Right struct {
	ID    int `json:"id"`
	Width int `json:"Size"`
}

// Twin holds two ids at one depth: encoding/json writes neither.
type Twin struct {
	Left
	Right
}

func tie(c *gin.Context) { api.OK(c, Twin{}) }

type (
	untagged struct{ Size string }
	withTag  struct {
		Width int `json:"Size"`
	}
	// Pick has two fields Size at one depth: the one named by its tag wins.
	Pick struct {
		untagged
		withTag
	}
)

func tagged(c *gin.Context) { api.OK(c, Pick{}) }

// Keys has names that are no TypeScript identifier, and one that encoding/json
// does not take: it writes Quote.
type Keys struct {
	UserID int `json:"user-id"`
	Digit  int `json:"2fa"`
	Dash   int `json:"-,"`
	Quote  int `json:"it's"`
	Ref    int `json:"$ref"`
	Name   int `json:"名"`
	Skip   int `json:"-"`
}

func keys(c *gin.Context) { api.OK(c, Keys{}) }

func mapKeys(c *gin.Context) {
	api.OK(c, gin.H{"x-y": 1, "it's": "a", `back\slash`: true, "line\nbreak": 1, "ok": gin.H{"a.b": 1}})
}

type Level string

const (
	Low  Level = "low"
	High Level = "high"
)

// Quoted has the option string where encoding/json follows it and where it does not.
type Quoted struct {
	Int     int64   `json:"int,string"`
	Float   float64 `json:"float,string"`
	Bool    bool    `json:"bool,string"`
	Text    string  `json:"text,string"`
	Level   Level   `json:"level,string"`
	Pointer *int64  `json:"pointer,string"`
	Nil     *int64  `json:"nil,string"`
	Maybe   int     `json:"maybe,omitempty,string"`
	List    []int   `json:"list,string"`
	Other   int     `json:"other,strings"`
}

func quoted(c *gin.Context) {
	n := int64(1) << 60
	api.OK(c, Quoted{Int: n, Level: High, Pointer: &n, List: []int{1}})
}

type Digest [4]byte

type Bytes struct {
	Array  [4]byte    `json:"array"`
	Named  Digest     `json:"named"`
	Nested [2][2]byte `json:"nested"`
	Slice  []byte     `json:"slice"`
	Levels [2]Level   `json:"levels"`
}

func bytes(c *gin.Context) {
	api.OK(c, Bytes{Slice: []byte("ab"), Levels: [2]Level{Low, High}})
}

// body answers with what it bound.
func body(c *gin.Context) {
	var in struct {
		Base
		ID    int     `json:"id,string" binding:"required"`
		Phone string  `json:"phone-number"`
		Pin   [2]byte `json:"pin"`
	}
	if err := api.Bind(c, &in); err != nil {
		api.Fail(c, err)
		return
	}
	api.OK(c, gin.H{"id": in.ID, "phone": in.Phone, "pin": int(in.Pin[1])})
}
