package pairtwice

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	g := r.Group("/a")
	g, name := pair(r)
	g.GET("/x", get)
	_ = name
}

func pair(r *gin.Engine) (*gin.RouterGroup, string) { return r.Group("/b"), "b" }

func get(c *gin.Context) { api.OK(c, 1) }
