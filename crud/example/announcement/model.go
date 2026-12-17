package announcement

import (
	"time"

	"gorm.io/gorm"
)

type Announcement struct {
	ID        uint64         `json:"id" gorm:"primaryKey"`
	CreatedAt time.Time      `json:"createdAt" gorm:"index"`
	UpdatedAt time.Time      `json:"updatedAt"`
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`

	Message    string `json:"message" gorm:"size:500;not null" crud:"write" binding:"required,max=500"`
	LinkURL    string `json:"linkUrl" gorm:"size:1024;not null;default:''" crud:"write" binding:"max=1024"`
	LinkText   string `json:"linkText" gorm:"size:100;not null;default:''" crud:"write" binding:"max=100"`
	OpenMode   string `json:"openMode" gorm:"size:20;not null;default:external" crud:"write" binding:"oneof=external webview"`
	AuthMode   string `json:"authMode" gorm:"size:20;not null;default:none" crud:"write" binding:"oneof=none ott"`
	Priority   int    `json:"priority" gorm:"not null;default:0" crud:"write"`
	MinVersion string `json:"minVersion" gorm:"size:20;not null;default:''" crud:"write" binding:"max=20"` // empty = any
	MaxVersion string `json:"maxVersion" gorm:"size:20;not null;default:''" crud:"write" binding:"max=20"` // empty = any
	ExpiresAt  int64  `json:"expiresAt" gorm:"not null;default:0" crud:"write"`                            // Unix seconds, 0 = never
	IsActive   bool   `json:"isActive" gorm:"not null;default:false;index"`
	Brand      string `json:"brand" gorm:"size:20;not null;index" crud:"create" binding:"required,oneof=kaitu overleap"`
}
