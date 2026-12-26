package fieldtwice

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

type server struct{ g *gin.RouterGroup }

func Routes() {
	r := gin.New()
	s := &server{g: r.Group("/a")}
	s.g = r.Group("/b")
	s.g.GET("/x", get)
}

func get(c *gin.Context) { api.OK(c, 1) }
