package main

import (
	"context"
	"strconv"

	"github.com/wordgate/qtoolkit/auth"
	"github.com/wordgate/qtoolkit/example/internal/access"
	"github.com/wordgate/qtoolkit/mail"
	"gorm.io/gorm"
)

// findAccount, storePassword and mailCode are the whole of the service's part in
// signing in and in setting a new password: the kit's handlers do the rest.
func findAccount(g *gorm.DB) auth.FindAccount {
	return func(ctx context.Context, login string) (*auth.Account, error) {
		var u access.User
		if err := g.WithContext(ctx).Where("email = ?", login).Limit(1).Find(&u).Error; err != nil || u.ID == 0 {
			return nil, err
		}
		// here the login name is the address; with user names it is a column of its own
		return &auth.Account{ID: strconv.FormatUint(u.ID, 10), Login: u.Email, Email: u.Email, PasswordHash: u.PasswordHash}, nil
	}
}

// storePassword compares and stores in one statement, so that nothing can change in between.
func storePassword(g *gorm.DB) auth.StorePassword {
	return func(ctx context.Context, was auth.Account, hash string) (bool, error) {
		res := g.WithContext(ctx).Model(&access.User{}).
			Where("id = ? AND email = ? AND password_hash = ?", was.ID, was.Email, was.PasswordHash).
			Update("password_hash", hash)
		return res.RowsAffected == 1, res.Error
	}
}

func mailCode(subject string) func(ctx context.Context, to auth.Account, code string) error {
	return func(ctx context.Context, to auth.Account, code string) error {
		return mail.Send(ctx, &mail.Message{To: to.Email, Subject: subject, Body: "Your code is " + code + ". It is good for 10 minutes."})
	}
}
