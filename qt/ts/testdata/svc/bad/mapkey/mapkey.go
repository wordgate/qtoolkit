package mapkey

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	r.GET("/x/:key", get)
}

func get(c *gin.Context) {
	api.OK(c, gin.H{
		"a":            1,
		c.Param("key"): 2,
	})
}
