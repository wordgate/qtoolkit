package literal

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	r.GET("/x", func(c *gin.Context) { api.OK(c, 1) })
}
