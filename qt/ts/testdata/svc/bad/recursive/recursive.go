package recursive

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

type Category struct {
	Name   string    `json:"name"`
	Parent *Category `json:"parent"`
}

func Routes() {
	r := gin.New()
	r.POST("/x", post)
}

func post(c *gin.Context) {
	var in Category
	_ = api.Bind(c, &in)
	api.OK(c, nil)
}
