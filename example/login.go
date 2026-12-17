package main

import (
	"context"
	"strconv"

	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/example/internal/access"
	"gorm.io/gorm"
)

// findAccount is the whole of the service's part in signing in: the kit's handlers
// (kit.PasswordLogin and friends) do the rest.
func findAccount(g *gorm.DB) auth.FindAccount {
	return func(ctx context.Context, email string) (*auth.Account, error) {
		var u access.User
		if err := g.WithContext(ctx).Where("email = ?", email).Limit(1).Find(&u).Error; err != nil || u.ID == 0 {
			return nil, err
		}
		return &auth.Account{ID: strconv.FormatUint(u.ID, 10), Email: u.Email, PasswordHash: u.PasswordHash}, nil
	}
}
