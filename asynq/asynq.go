// Package asynq runs background and scheduled tasks on Redis, on top of hibiken/asynq. The connection is redis.*, the
// worker's settings are asynq.*, both from viper.
//
//	asynq.Handle("email:send", sendEmail)
//	asynq.Cron("0 3 * * *", "report:daily", nil)
//	asynq.Enqueue(ctx, "email:send", payload, asynq.ProcessIn(time.Minute))
//	asynq.Mount(admin, "/asynqmon") // the UI, nothing else
//	err := asynq.Run(ctx)           // worker and cron; after ctx ends it waits for running tasks
package asynq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hibiken/asynq"
	"github.com/spf13/viper"
)

// HandlerFunc handles a task. An error makes asynq run the task again later, until its retries are used up. A task can
// also run twice, when its worker dies or from the UI: a handler must bear it.
type HandlerFunc func(ctx context.Context, payload []byte) error

// TaskInfo describes an enqueued task.
type TaskInfo = asynq.TaskInfo

// Option is an option of a task.
type Option = asynq.Option

// The options of hibiken/asynq.
var (
	Queue     = asynq.Queue
	MaxRetry  = asynq.MaxRetry
	Timeout   = asynq.Timeout
	Deadline  = asynq.Deadline
	Unique    = asynq.Unique
	ProcessIn = asynq.ProcessIn
	ProcessAt = asynq.ProcessAt
	Retention = asynq.Retention
	TaskID    = asynq.TaskID
)

type config struct {
	redis asynq.RedisClientOpt

	Concurrency     int            `mapstructure:"concurrency"`
	Queues          map[string]int `mapstructure:"queues"`
	StrictPriority  bool           `mapstructure:"strict_priority"`
	DefaultMaxRetry int            `mapstructure:"default_max_retry"`
	DefaultTimeout  time.Duration  `mapstructure:"default_timeout"`
	Monitor         struct {
		ReadOnly bool `mapstructure:"readonly"`
	} `mapstructure:"monitor"`
}

var loadConfig = sync.OnceValues(readConfig)

func readConfig() (*config, error) {
	cfg := &config{
		redis: asynq.RedisClientOpt{
			Addr:     viper.GetString("redis.addr"),
			Password: viper.GetString("redis.password"),
			DB:       viper.GetInt("redis.db"),
		},
		Concurrency:     10,
		Queues:          map[string]int{"default": 1},
		DefaultMaxRetry: 3,
		DefaultTimeout:  30 * time.Minute,
	}
	if cfg.redis.Addr == "" {
		return nil, errors.New("redis.addr is required")
	}
	if err := viper.UnmarshalKey("asynq", cfg); err != nil {
		return nil, fmt.Errorf("asynq: configuration: %w", err)
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 10
	}
	return cfg, nil
}

var (
	registry sync.Mutex // guards handlers and crons
	handlers = map[string]HandlerFunc{}
	crons    = map[string]cronTask{}

	running      atomic.Bool
	drainTimeout = 30 * time.Second // a variable for the tests
)

// Handle registers the handler of a task type. Call it before Run.
func Handle(taskType string, h HandlerFunc) {
	registry.Lock()
	defer registry.Unlock()
	handlers[taskType] = h
}

// Run works on the tasks and fires the crons until ctx ends. It then takes no new task, waits up to 30 s for the
// running ones and returns nil; a task that is still running goes back to the queue. It installs no signal handler:
// cancel ctx, and wait for Run before the process exits. Handlers can call Enqueue until they return.
func Run(ctx context.Context) error {
	registry.Lock()
	handlers, crons := maps.Clone(handlers), maps.Clone(crons)
	registry.Unlock()
	if len(handlers) == 0 {
		return errors.New("asynq: no handlers registered")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if !running.CompareAndSwap(false, true) {
		return errors.New("asynq: Run is already running")
	}
	defer running.Store(false)

	mux := asynq.NewServeMux()
	for taskType, h := range handlers {
		mux.HandleFunc(taskType, func(ctx context.Context, t *asynq.Task) error { return h(ctx, t.Payload()) })
	}
	server := asynq.NewServer(cfg.redis, asynq.Config{
		Concurrency:     cfg.Concurrency,
		Queues:          cfg.Queues,
		StrictPriority:  cfg.StrictPriority,
		ShutdownTimeout: drainTimeout,
	})
	if err := server.Start(mux); err != nil {
		return err
	}
	defer server.Shutdown()

	rdb := newCronRedis(cfg)
	defer rdb.Close()
	client := asynq.NewClientFromRedisClient(rdb)
	var wg sync.WaitGroup
	for _, c := range crons {
		wg.Go(func() { runCron(ctx, client, c) })
	}
	<-ctx.Done()
	wg.Wait()
	return nil
}

var enqueueClient = sync.OnceValues(newEnqueueClient)

func newEnqueueClient() (*asynq.Client, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	return asynq.NewClient(cfg.redis), nil
}

// Enqueue stores a task for a worker, in this process or another one. The payload is encoded as JSON; []byte and nil
// stay as they are.
func Enqueue(ctx context.Context, taskType string, payload any, opts ...Option) (*TaskInfo, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	client, err := enqueueClient()
	if err != nil {
		return nil, err
	}
	data, err := marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("asynq: payload of %s: %w", taskType, err)
	}
	return client.EnqueueContext(ctx, asynq.NewTask(taskType, data, withTaskDefaults(cfg, opts)...))
}

// withTaskDefaults puts the configured defaults in front: of two options asynq takes the last, so the caller's win.
func withTaskDefaults(cfg *config, opts []Option) []Option {
	defaults := []Option{MaxRetry(cfg.DefaultMaxRetry)}
	if cfg.DefaultTimeout > 0 { // for asynq 0 is "not set"
		defaults = append(defaults, Timeout(cfg.DefaultTimeout))
	}
	return append(defaults, opts...)
}

func marshal(payload any) ([]byte, error) {
	if payload == nil {
		return nil, nil
	}
	if b, ok := payload.([]byte); ok {
		return b, nil
	}
	return json.Marshal(payload)
}

// Unmarshal is a helper to unmarshal task payload in handlers.
func Unmarshal(payload []byte, v any) error {
	return json.Unmarshal(payload, v)
}

// GetTaskID extracts a task ID from a context, if any.
// The ID of a task is guaranteed to be unique.
// The ID of a task doesn't change if the task is being retried.
func GetTaskID(ctx context.Context) string {
	id, ok := asynq.GetTaskID(ctx)
	if !ok {
		return ""
	}
	return id
}
