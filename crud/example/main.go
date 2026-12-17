// Command example serves the announcement resource:
//
//	go run ./example -dsn 'root:pw@tcp(127.0.0.1:3306)/example?parseTime=true'
package main

import (
	"flag"
	"log"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"

	"github.com/wordgate/qtoolkit/crud/example/announcement"
)

func main() {
	dsn := flag.String("dsn", "", "MySQL DSN of an existing database")
	addr := flag.String("addr", "127.0.0.1:8080", "listen address")
	flag.Parse()
	db, err := gorm.Open(mysql.Open(*dsn), &gorm.Config{})
	if err == nil {
		err = db.AutoMigrate(&announcement.Announcement{})
	}
	if err != nil {
		log.Fatal(err)
	}
	r := gin.Default()
	announcement.Resource.Mount(r, "/announcements", db)
	log.Fatal(r.Run(*addr))
}
