package samename

import (
	"example.com/svc/bad/samename/a"
	"example.com/svc/bad/samename/b"
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	r.GET("/a", getA)
	r.GET("/b", getB)
}

func getA(c *gin.Context) { api.OK(c, a.Item{}) }

func getB(c *gin.Context) { api.OK(c, b.Item{}) }
