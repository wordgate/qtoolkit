package mountedtwice

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	mount(r.Group("/a"))
	mount(r.Group("/b"))
}

func mount(g gin.IRouter) { inner(g.Group("/in")) }

func inner(g gin.IRouter) { g.GET("/x", get) }

func get(c *gin.Context) { api.OK(c, 1) }
