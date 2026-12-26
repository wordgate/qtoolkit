package asynq

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
)

func noServer(t *testing.T, rdb *redis.Client) {
	t.Helper()
	servers, err := inspect(rdb).Servers()
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 0 {
		t.Fatal("a worker is running")
	}
}

func TestEnqueueStartsNothing(t *testing.T) {
	rdb := useRedis(t, nil)
	Handle("job", func(context.Context, []byte) error { return nil })
	info, err := Enqueue(t.Context(), "job", nil)
	if err != nil {
		t.Fatal(err)
	}
	// A worker would register at once and take the task within 1.5 s.
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		noServer(t, rdb)
		if s := stateOf(t, rdb, info.ID); s != "pending" {
			t.Fatalf("the task is %s", s)
		}
	}
}

func TestEnqueueUsesItsContext(t *testing.T) {
	rdb := useRedis(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Enqueue(ctx, "job", nil, TaskID("x")); err == nil {
		t.Error("a cancelled context is ignored")
	}
	if s := stateOf(t, rdb, "x"); s != "gone" {
		t.Errorf("the task is %s", s)
	}
}

func TestRunWaitsForRunningTasks(t *testing.T) {
	rdb := useRedis(t, nil)
	started := make(chan struct{})
	var ended, cut atomic.Bool
	Handle("job", func(ctx context.Context, _ []byte) error {
		close(started)
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			cut.Store(true)
		}
		ended.Store(true)
		return nil
	})
	info, err := Enqueue(t.Context(), "job", nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel, done := startRun(t)
	<-started
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	if !ended.Load() {
		t.Error("Run returned while the handler was working")
	}
	if cut.Load() {
		t.Error("the end of Run's context cut the handler off")
	}
	if s := stateOf(t, rdb, info.ID); s != "gone" {
		t.Errorf("the task is %s, want gone", s)
	}
}

func TestDrainIsBounded(t *testing.T) {
	rdb := useRedis(t, nil)
	old := drainTimeout
	drainTimeout = 200 * time.Millisecond
	t.Cleanup(func() { drainTimeout = old })
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	Handle("job", func(context.Context, []byte) error { close(started); <-release; return nil })
	info, err := Enqueue(t.Context(), "job", nil)
	if err != nil {
		t.Fatal(err)
	}
	cancel, done := startRun(t)
	<-started
	cancel()
	begin := time.Now()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("the drain took %s", took)
	}
	if s := stateOf(t, rdb, info.ID); s != "pending" {
		t.Errorf("the task is %s, want pending again", s)
	}
}

func TestHandlerCanEnqueueDuringTheDrain(t *testing.T) {
	rdb := useRedis(t, nil)
	started, cancelled := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	Handle("job", func(ctx context.Context, _ []byte) error {
		close(started)
		<-cancelled
		time.Sleep(200 * time.Millisecond) // into the drain
		_, err := Enqueue(ctx, "later", nil, TaskID("later"), ProcessIn(time.Hour))
		result <- err
		return nil
	})
	if _, err := Enqueue(t.Context(), "job", nil); err != nil {
		t.Fatal(err)
	}
	cancel, done := startRun(t)
	<-started
	cancel()
	close(cancelled)
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("Run returned before the handler enqueued")
	}
	if s := stateOf(t, rdb, "later"); s != "scheduled" {
		t.Errorf("the new task is %s", s)
	}
}

func TestRunWithoutHandlers(t *testing.T) {
	useRedis(t, nil)
	ctx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	err := Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "no handlers") {
		t.Fatalf("error %v", err)
	}
}

func TestRunTwice(t *testing.T) {
	rdb := useRedis(t, nil)
	Handle("job", func(context.Context, []byte) error { return nil })
	up := func() bool { s, err := inspect(rdb).Servers(); return err == nil && len(s) == 1 }
	cancel, done := startRun(t)
	eventually(t, "the worker is up", up)

	ctx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := Run(ctx); err == nil || !strings.Contains(err.Error(), "already") {
		t.Errorf("second Run: %v", err)
	}
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	cancel, done = startRun(t)
	eventually(t, "it runs again after its end", up)
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestMissingAddr(t *testing.T) {
	const want = "redis.addr is required"
	useConfig(t, map[string]any{"asynq.redis_addr": "127.0.0.1:1"}) // the old key is not read
	Handle("job", func(context.Context, []byte) error { return nil })
	if _, err := Enqueue(t.Context(), "job", nil); err == nil || err.Error() != want {
		t.Errorf("Enqueue: %v", err)
	}
	ctx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := Run(ctx); err == nil || err.Error() != want {
		t.Errorf("Run: %v", err)
	}
	defer func() {
		if err, ok := recover().(error); !ok || err.Error() != want {
			t.Errorf("Mount: %v", err)
		}
	}()
	Mount(gin.New(), "/asynqmon")
}

func TestMountServesTheUIOnly(t *testing.T) {
	rdb := useRedis(t, nil)
	Handle("job", func(context.Context, []byte) error { return nil })
	if _, err := Enqueue(t.Context(), "job", nil, TaskID("x")); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	Mount(r.Group("/admin"), "asynqmon")
	for path, part := range map[string]string{
		"/admin/asynqmon":            "<html",
		"/admin/asynqmon/api/queues": `"default"`,
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), part) {
			t.Errorf("%s: %d without %s", path, w.Code, part)
		}
	}
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		noServer(t, rdb)
	}
}

// The configured defaults were once read but never given to asynq, which then used its own 25 retries.
// So these tests look at the stored task.
func TestDefaultsReachTheTask(t *testing.T) {
	for _, c := range []struct {
		name        string
		config      map[string]any
		opts        []Option
		wantRetry   int
		wantTimeout time.Duration
	}{
		{"nothing configured", nil, nil, 3, 30 * time.Minute},
		{"configured", map[string]any{"asynq.default_max_retry": 2, "asynq.default_timeout": "7m"}, nil, 2, 7 * time.Minute},
		{"the caller wins", map[string]any{"asynq.default_max_retry": 2, "asynq.default_timeout": "7m"},
			[]Option{MaxRetry(7), Timeout(90 * time.Second)}, 7, 90 * time.Second},
		{"zero retries is a value", map[string]any{"asynq.default_max_retry": 0}, nil, 0, 30 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			rdb := useRedis(t, c.config)
			if _, err := Enqueue(t.Context(), "job", nil, append(c.opts, TaskID("x"))...); err != nil {
				t.Fatal(err)
			}
			info, err := inspect(rdb).GetTaskInfo("default", "x")
			if err != nil {
				t.Fatal(err)
			}
			if info.MaxRetry != c.wantRetry || info.Timeout != c.wantTimeout {
				t.Errorf("retry %d, timeout %s, want %d and %s", info.MaxRetry, info.Timeout, c.wantRetry, c.wantTimeout)
			}
		})
	}
}

// asynq reads a timeout of zero as "not set": the option is left out, a task keeps the 30 min of asynq.
func TestZeroTimeoutIsNotGiven(t *testing.T) {
	for _, o := range withTaskDefaults(&config{DefaultMaxRetry: 3}, nil) {
		if o.Type() == asynq.TimeoutOpt {
			t.Error("a zero timeout is given to asynq")
		}
	}
}

func TestInvalidConfigIsAnError(t *testing.T) {
	useConfig(t, map[string]any{"redis.addr": "127.0.0.1:1", "asynq.default_timeout": "soon"})
	if _, err := Enqueue(t.Context(), "job", nil); err == nil || !strings.Contains(err.Error(), "default_timeout") {
		t.Fatalf("error %v", err)
	}
}
