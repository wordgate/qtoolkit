package samecall

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	r.GET("/a", get)
	r.GET("/b", get)
}

func get(c *gin.Context) { api.OK(c, 1) }
