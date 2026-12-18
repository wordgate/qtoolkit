package getbody

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

func Routes() {
	r := gin.New()
	r.GET("/x", get)
}

func get(c *gin.Context) {
	var in struct{ Q string }
	_ = api.Bind(c, &in)
	api.OK(c, in)
}
