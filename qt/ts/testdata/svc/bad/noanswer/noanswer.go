package noanswer

import "github.com/gin-gonic/gin"

func Routes() {
	r := gin.New()
	r.GET("/x", get)
}

func get(c *gin.Context) { c.JSON(200, gin.H{}) }
