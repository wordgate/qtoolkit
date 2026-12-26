package assignedtwice

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	g := r.Group("/a")
	g.GET("/x", getA)
	g = r.Group("/b")
	g.GET("/x", getB)
}

func getA(c *gin.Context) { api.OK(c, 1) }
func getB(c *gin.Context) { api.OK(c, 1) }
