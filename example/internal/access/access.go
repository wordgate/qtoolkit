// Package access knows the users, the tenants they belong to and their role there.
package access

import (
	"context"
	"crypto/rand"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/wordgate/qtoolkit/api"
	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/tenant"
	"gorm.io/gorm"
)

type User struct {
	ID           uint64 `gorm:"primaryKey"`
	Email        string `gorm:"size:255;not null;uniqueIndex"`
	PasswordHash string `gorm:"size:255;not null"`
}

// Member puts a user into a tenant. Like every model with a TenantID, it is only
// reachable on the guarded handle.
type Member struct {
	TenantID uint64 `gorm:"primaryKey;autoIncrement:false"`
	UserID   uint64 `gorm:"primaryKey;autoIncrement:false"`
	Role     string `gorm:"size:20;not null"`
}

// Add puts a user into a tenant. If nobody has the address yet, it creates the
// user and returns the new password.
func Add(ctx context.Context, s *gorm.DB, email string, tenantID any, role string) (password string, err error) {
	err = s.WithContext(tenant.With(ctx, tenantID)).Transaction(func(tx *gorm.DB) error {
		var u User
		err := tx.Where("email = ?", email).Limit(1).Find(&u).Error
		if err == nil && u.ID == 0 {
			password = rand.Text()
			u.Email = email
			if u.PasswordHash, err = auth.HashPassword(password); err == nil {
				err = tx.Create(&u).Error
			}
		}
		if err != nil {
			return err
		}
		return tx.Create(&Member{UserID: u.ID, Role: role}).Error
	})
	return password, err
}

const roleKey = "access.role"

// Tenant is the resolver for [tenant.Bind]: the tenant in the path, if the
// signed-in user is a member of it. Any error, also of the database, is a 403.
func Tenant(s *gorm.DB) func(*gin.Context) (any, error) {
	return func(c *gin.Context) (any, error) {
		ctx := c.Request.Context()
		p, _ := auth.From(ctx)
		userID, err := strconv.ParseUint(p.UserID, 10, 64)
		if err != nil {
			return nil, err
		}
		var m Member
		err = s.WithContext(tenant.With(ctx, c.Param("tenant"))).Where("user_id = ?", userID).Take(&m).Error
		As(m.Role)(c)
		return m.TenantID, err
	}
}

// As gives the request a role. Tests use it in place of Tenant.
func As(role string) gin.HandlerFunc {
	return func(c *gin.Context) { c.Set(roleKey, role) }
}

// Require refuses everyone whose role in the tenant is another one.
func Require(role string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetString(roleKey) != role {
			api.Fail(c, api.NewError(http.StatusForbidden, "needs the role "+role))
		}
	}
}
