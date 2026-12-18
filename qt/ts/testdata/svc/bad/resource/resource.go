package resource

import (
	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/crud"
	"gorm.io/gorm"
)

type Course struct{ ID int64 }

func Routes(db *gorm.DB) {
	r := gin.New()
	crud.New[Course]().Mount(r, "/courses", db)
}
