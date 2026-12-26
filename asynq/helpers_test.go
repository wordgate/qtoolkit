package asynq

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/spf13/viper"
)

// testDB is ours alone: the tests empty it.
const testDB = 9

// A date that comes every four years: a cron with it is registered but does not fire during a test.
const never = "0 0 29 2 *"

func resetState() {
	handlers = map[string]HandlerFunc{}
	crons = map[string]cronTask{}
	loadConfig = sync.OnceValues(readConfig)
	enqueueClient = sync.OnceValues(newEnqueueClient)
}

func useConfig(t *testing.T, keys map[string]any) {
	t.Helper()
	reset := func() { viper.Reset(); resetState() }
	reset()
	t.Cleanup(reset)
	for k, v := range keys {
		viper.Set(k, v)
	}
}

// useRedis empties our database of the test server, points the module at it and returns a plain client.
func useRedis(t *testing.T, more map[string]any) *redis.Client {
	t.Helper()
	addr := os.Getenv("QTOOLKIT_TEST_REDIS")
	if addr == "" {
		t.Skip("QTOOLKIT_TEST_REDIS is not set")
	}
	keys := map[string]any{"redis.addr": addr, "redis.db": testDB}
	for k, v := range more {
		keys[k] = v
	}
	useConfig(t, keys)
	rdb := redis.NewClient(&redis.Options{Addr: addr, DB: testDB})
	t.Cleanup(func() { rdb.Close() })
	if err := rdb.FlushDB(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	return rdb
}

func inspect(rdb *redis.Client) *asynq.Inspector { return asynq.NewInspectorFromRedisClient(rdb) }

// stateOf is the state of a task in the default queue, or "gone".
func stateOf(t *testing.T, rdb *redis.Client, id string) string {
	t.Helper()
	info, err := inspect(rdb).GetTaskInfo("default", id)
	if errors.Is(err, asynq.ErrTaskNotFound) || errors.Is(err, asynq.ErrQueueNotFound) {
		return "gone"
	}
	if err != nil {
		t.Fatal(err)
	}
	return info.State.String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not in time: %s", what)
		}
	}
}

func waitState(t *testing.T, rdb *redis.Client, id, want string) {
	t.Helper()
	eventually(t, id+" is "+want, func() bool { return stateOf(t, rdb, id) == want })
}

// startRun runs the worker and returns what cancels it and what it returned.
func startRun(t *testing.T) (cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch, ended := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(ended)
		ch <- Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-ended })
	return cancel, ch
}

func waitDone(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}
