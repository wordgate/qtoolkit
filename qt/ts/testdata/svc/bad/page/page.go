package page

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
)

type Page struct {
	N int `json:"n"`
}

func Routes() {
	r := gin.New()
	r.GET("/x", get)
}

func get(c *gin.Context) { api.OK(c, Page{}) }
