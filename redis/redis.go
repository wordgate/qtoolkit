// Package redis has the service's one Redis client, a JSON cache on it, and Broadcast, which
// sends messages to the WebSocket clients of all replicas.
//
//	redis.CacheSet(ctx, "user:1", user, time.Hour)
//	found, err := redis.CacheGet(ctx, "user:1", &user)
//	redis.Client().SetNX(ctx, "alert:disk", 1, time.Hour) // everything else is go-redis
//
// The keys redis.addr, redis.password and redis.db come from viper on the first use.
package redis

import (
	"sync"

	"github.com/redis/go-redis/v9"
	"github.com/spf13/viper"
)

var (
	defaultClient *redis.Client
	clientOnce    sync.Once
)

// Client returns the client of redis.addr. It panics when that key is missing.
func Client() *redis.Client {
	clientOnce.Do(func() {
		if addr := viper.GetString("redis.addr"); addr != "" {
			defaultClient = redis.NewClient(&redis.Options{
				Addr:     addr,
				Password: viper.GetString("redis.password"),
				DB:       viper.GetInt("redis.db"),
			})
		}
	})
	if defaultClient == nil {
		panic("redis.addr is required")
	}
	return defaultClient
}
