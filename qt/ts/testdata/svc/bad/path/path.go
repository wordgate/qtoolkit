package path

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

var where = "/x"

func Routes() {
	r := gin.New()
	r.GET(where, get)
}

func get(c *gin.Context) { api.OK(c, 1) }
