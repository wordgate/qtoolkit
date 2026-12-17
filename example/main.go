// Command example is a small service on the kits: login (auth), one resource
// (crud), one tenant per row (tenant) and one permission.
//
//	go run . add ann@example.com 1 admin   # prints the password of a new user
//	go run .
package main

import (
	"context"
	"flag"
	"fmt"
	"log"

	"github.com/gin-gonic/gin"
	"github.com/spf13/viper"
	"github.com/wordgate/qtoolkit/db"
	"github.com/wordgate/qtoolkit/example/internal/access"
	"github.com/wordgate/qtoolkit/example/internal/course"
	"github.com/wordgate/qtoolkit/tenant"
	"gorm.io/gorm"
)

func main() {
	config := flag.String("config", "config.yml", "config file, see example_config.yml")
	addr := flag.String("addr", "localhost:8080", "listen address")
	flag.Parse()
	viper.SetConfigFile(*config)
	if err := viper.ReadInConfig(); err != nil {
		log.Fatal(err)
	}
	r, s, err := service()
	if err != nil {
		log.Fatal(err)
	}
	if flag.Arg(0) == "add" { // email, tenant, role
		password, err := access.Add(context.Background(), s, flag.Arg(1), flag.Arg(2), flag.Arg(3))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("added; password of a new user:", password)
		return
	}
	log.Fatal(r.Run(*addr))
}

// service updates the tables and returns the routes and the guarded handle.
func service() (*gin.Engine, *gorm.DB, error) {
	g := db.MustGet() // shared: migrations, sessions, users
	if err := g.AutoMigrate(&access.User{}, &access.Member{}, &course.Course{}); err != nil {
		return nil, nil, err
	}
	s, err := tenant.Guard(g) // guarded: everything with a tenant; g refuses it from now on
	if err != nil {
		return nil, nil, err
	}
	r := gin.Default()
	kit, err := signIn(r, g)
	if err != nil {
		return nil, nil, err
	}
	t := r.Group("/tenants/:tenant", kit.Required(), tenant.Bind(access.Tenant(s)))
	course.Resource.Mount(t, "/courses", s)
	return r, s, nil
}
