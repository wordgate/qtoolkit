package asynq

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynqmon"
)

// Mount serves the asynqmon UI under path. It starts no worker, and has no login of its own: give it a router group
// behind the service's.
//
//	asynq.Mount(r.Group("/admin", requireAdmin), "/asynqmon")
func Mount(r gin.IRouter, path string) {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	basePath := path
	if rg, ok := r.(*gin.RouterGroup); ok && rg.BasePath() != "/" {
		basePath = rg.BasePath() + path
	}
	cfg, err := loadConfig()
	if err != nil {
		panic(err)
	}
	h := asynqmon.New(asynqmon.Options{RootPath: basePath, RedisConnOpt: cfg.redis, ReadOnly: cfg.Monitor.ReadOnly})
	r.Any(path, gin.WrapH(h))
	r.Any(path+"/*any", gin.WrapH(h))
}
