package ownrouter

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

type router interface{ gin.IRoutes }

func Routes() {
	r := gin.New()
	var b router = r.Group("/b")
	mount(r.Group("/a"))
	mount(b)
}

func mount(g router) { g.GET("/x", get) }

func get(c *gin.Context) { api.OK(c, 1) }
