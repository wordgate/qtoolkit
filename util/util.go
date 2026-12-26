// Package util holds the few helpers several services share: invite codes
// (NumEncoder), database error tests, slice helpers, avatar conversion, e-mail
// masking and the config file.
package util

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/spf13/viper"
	"gorm.io/gorm"
)

// SetConfigFile reads the service's config file into viper, or panics. Unless
// is_dev is set, it also puts gin into release mode.
func SetConfigFile(file string) {
	viper.SetConfigFile(file)
	if err := viper.ReadInConfig(); err != nil {
		panic(fmt.Sprintf("Fatal error config file: %v \n", err))
	}
	if !IsDev() {
		gin.SetMode(gin.ReleaseMode)
	}
}

// IsDev reports the is_dev key.
func IsDev() bool {
	return viper.GetBool("is_dev")
}

// DbIsDuplicatedErr reports a broken unique key: gorm's error or MySQL's.
func DbIsDuplicatedErr(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.Is(err, gorm.ErrDuplicatedKey) || errors.As(err, &mysqlErr) && mysqlErr.Number == 1062
}

// DbIsNotFoundErr reports that a query found no record.
func DbIsNotFoundErr(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound)
}

// Filter returns the elements that pass the test.
func Filter[T any](ss []T, test func(T) bool) (ret []T) {
	for _, s := range ss {
		if test(s) {
			ret = append(ret, s)
		}
	}
	return
}

// Map returns get applied to every element.
func Map[T any, R any](ss []T, get func(T) R) (ret []R) {
	for _, s := range ss {
		ret = append(ret, get(s))
	}
	return ret
}

// GenerateUUID returns a new random UUID.
func GenerateUUID() string {
	return uuid.New().String()
}

// SecretEmail masks the name of an address: its first two characters and "***",
// or only "***" for a name of one or two. A string without exactly one "@" is
// returned as it is.
func SecretEmail(email string) string {
	name, domain, found := strings.Cut(email, "@")
	if !found || strings.Contains(domain, "@") {
		return email
	}
	shown := ""
	if runes := []rune(name); len(runes) > 2 {
		shown = string(runes[:2])
	}
	return shown + "***@" + domain
}
