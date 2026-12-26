package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// CacheGet decodes the value of key into val. It returns false when there is none.
func CacheGet(ctx context.Context, key string, val any) (bool, error) {
	return decode(Client().Get(ctx, key), val)
}

// CacheSet stores val as JSON. A ttl of 0 means no expiry.
func CacheSet(ctx context.Context, key string, val any, ttl time.Duration) error {
	if err := checkTTL(ttl); err != nil {
		return err
	}
	data, err := json.Marshal(val)
	if err != nil {
		return err
	}
	return Client().Set(ctx, key, data, ttl).Err()
}

// CacheDel deletes key; a missing one is no error.
func CacheDel(ctx context.Context, key string) error {
	return Client().Del(ctx, key).Err()
}

// CacheGetDel is CacheGet and CacheDel in one step: of many callers one gets the value.
func CacheGetDel(ctx context.Context, key string, val any) (bool, error) {
	return decode(Client().GetDel(ctx, key), val)
}

// CacheGetEx is CacheGet and gives the key a new ttl in the same step; 0 removes its expiry.
func CacheGetEx(ctx context.Context, key string, val any, ttl time.Duration) (bool, error) {
	if err := checkTTL(ttl); err != nil {
		return false, err
	}
	return decode(Client().GetEx(ctx, key, ttl), val)
}

// checkTTL refuses what cannot be meant: a bare 60 is 60 ns, not seconds, and
// go-redis stores a key with a negative ttl without expiry.
func checkTTL(ttl time.Duration) error {
	if ttl != 0 && ttl < time.Millisecond {
		return fmt.Errorf("redis: ttl of %v is below 1ms; write 60*time.Second, not 60", ttl)
	}
	return nil
}

func decode(cmd *redis.StringCmd, val any) (bool, error) {
	data, err := cmd.Bytes()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal(data, val)
}
