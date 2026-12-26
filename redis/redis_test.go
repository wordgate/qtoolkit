package redis

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
)

func TestClientNamesTheMissingKey(t *testing.T) {
	useMiniredis(t)
	viper.Set("redis.addr", "")
	clientOnce = sync.Once{}
	defer func() {
		if got := fmt.Sprint(recover()); got != "redis.addr is required" {
			t.Errorf("panic = %q, want %q", got, "redis.addr is required")
		}
	}()
	Client()
}

func TestCacheReadsBackWhatWasSet(t *testing.T) {
	mr := useMiniredis(t)
	ctx := context.Background()
	type user struct {
		Name string
		Age  int
	}

	var got user
	if found, err := CacheGet(ctx, "k", &got); found || err != nil {
		t.Fatalf("CacheGet of a missing key = %v, %v", found, err)
	}
	if err := CacheSet(ctx, "k", user{"test", 25}, time.Minute); err != nil {
		t.Fatalf("CacheSet: %v", err)
	}
	if found, err := CacheGet(ctx, "k", &got); !found || err != nil || got != (user{"test", 25}) {
		t.Errorf("CacheGet = %v, %v, %+v", found, err, got)
	}
	if ttl := mr.TTL("k"); ttl != time.Minute {
		t.Errorf("ttl = %v, want 1m", ttl)
	}

	if err := CacheSet(ctx, "forever", 1, 0); err != nil {
		t.Fatalf("CacheSet without expiry: %v", err)
	}
	if ttl := mr.TTL("forever"); !mr.Exists("forever") || ttl != 0 {
		t.Errorf("ttl 0: exists %v, ttl %v", mr.Exists("forever"), ttl)
	}

	if err := CacheDel(ctx, "k"); err != nil {
		t.Fatalf("CacheDel: %v", err)
	}
	if mr.Exists("k") {
		t.Error("the key is there after CacheDel")
	}
}

func TestCacheGetDelTakesTheValue(t *testing.T) {
	useMiniredis(t)
	ctx := context.Background()
	if err := CacheSet(ctx, "k", "hello", time.Minute); err != nil {
		t.Fatalf("CacheSet: %v", err)
	}
	var got string
	if found, err := CacheGetDel(ctx, "k", &got); !found || err != nil || got != "hello" {
		t.Errorf("CacheGetDel = %v, %v, %q", found, err, got)
	}
	if found, err := CacheGetDel(ctx, "k", &got); found || err != nil {
		t.Errorf("second CacheGetDel = %v, %v", found, err)
	}
}

func TestCacheGetExSetsTheTTL(t *testing.T) {
	mr := useMiniredis(t)
	ctx := context.Background()
	if err := CacheSet(ctx, "k", "world", 2*time.Second); err != nil {
		t.Fatalf("CacheSet: %v", err)
	}
	var got string
	if found, err := CacheGetEx(ctx, "k", &got, time.Minute); !found || err != nil || got != "world" {
		t.Errorf("CacheGetEx = %v, %v, %q", found, err, got)
	}
	if ttl := mr.TTL("k"); ttl != time.Minute {
		t.Errorf("ttl = %v, want 1m", ttl)
	}
	if found, err := CacheGetEx(ctx, "missing", &got, time.Minute); found || err != nil {
		t.Errorf("CacheGetEx of a missing key = %v, %v", found, err)
	}
}
