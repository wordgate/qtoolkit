package twoanswers

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	r.GET("/x", get)
}

func get(c *gin.Context) {
	if c.Query("n") != "" {
		api.OK(c, 1)
		return
	}
	api.OK(c, "one")
}
