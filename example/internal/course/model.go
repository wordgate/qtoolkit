package course

import (
	"time"

	"gorm.io/gorm"
)

// Course is a row of the courses resource. A client may write only the
// fields tagged crud:"write" (create and update) or crud:"create" (create
// only); validation rules go in the binding tag.
type Course struct {
	ID        uint64         `json:"id" gorm:"column:id;primaryKey"`
	CreatedAt time.Time      `json:"createdAt" gorm:"column:created_at;index:idx_courses_created_at,priority:2"`
	UpdatedAt time.Time      `json:"updatedAt" gorm:"column:updated_at"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"column:deleted_at;index"`
	TenantID  uint64         `json:"-" gorm:"column:tenant_id;not null;index:idx_courses_created_at,priority:1"`
	Title     string         `json:"title" gorm:"column:title;size:200;not null" crud:"write" binding:"required,max=200"`
	Credits   int            `json:"credits" gorm:"column:credits;not null" crud:"write" binding:"min=0"`
}
