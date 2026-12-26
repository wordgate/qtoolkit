package routestwice

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	mount(r.Group("/a"))
	mount(r.Group("/b").Use(func(*gin.Context) {}))
}

func mount(g gin.IRoutes) { g.GET("/x", get) }

func get(c *gin.Context) { api.OK(c, 1) }
