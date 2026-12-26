package asynq

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/robfig/cron/v3"
)

// replica returns a tick function as one process has it: a client of its own.
func replica(t *testing.T, taskType string) func(tick int64) tickOutcome {
	t.Helper()
	client := cronClient(t)
	return func(tick int64) tickOutcome {
		t.Helper()
		outcome, err := enqueueTick(context.Background(), client, crons[taskType], time.Unix(tick, 0))
		if err != nil {
			t.Errorf("tick %d: %v", tick, err)
		}
		return outcome
	}
}

func cronClient(t *testing.T) *asynq.Client {
	t.Helper()
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	rdb := newCronRedis(cfg)
	t.Cleanup(func() { rdb.Close() })
	return asynq.NewClientFromRedisClient(rdb)
}

func wantOutcome(t *testing.T, got, want tickOutcome) {
	t.Helper()
	if got != want {
		t.Fatalf("outcome %d, want %d", got, want)
	}
}

func wantLast(t *testing.T, rdb *redis.Client, want string) {
	t.Helper()
	if got, _ := rdb.Get(t.Context(), "asynq:{default}:cron:job").Result(); got != want {
		t.Fatalf("last tick %q, want %q", got, want)
	}
}

func TestTickMakesOneTask(t *testing.T) {
	rdb := useRedis(t, nil)
	Cron(never, "job", nil)
	var created atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		tick := replica(t, "job")
		wg.Go(func() {
			if tick(1000) == tickCreated {
				created.Add(1)
			}
		})
	}
	wg.Wait()
	if created.Load() != 1 {
		t.Errorf("%d replicas created a task, want 1", created.Load())
	}
	tasks, err := inspect(rdb).ListPendingTasks("default")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != "job:1000" {
		t.Fatalf("pending: %v, want one task job:1000", tasks)
	}
	wantLast(t, rdb, "1000")
}

func TestSecondReplicaAfterTheTaskEnded(t *testing.T) {
	rdb := useRedis(t, nil)
	var runs atomic.Int32
	Handle("job", func(context.Context, []byte) error { runs.Add(1); return nil })
	Cron(never, "job", nil)
	wantOutcome(t, replica(t, "job")(1000), tickCreated)
	startRun(t)
	eventually(t, "the task ran and is gone", func() bool {
		return runs.Load() == 1 && stateOf(t, rdb, "job:1000") == "gone"
	})
	wantOutcome(t, replica(t, "job")(1000), tickExists)
	if s := stateOf(t, rdb, "job:1000"); s != "gone" {
		t.Fatalf("the late replica made the task again: %s", s)
	}
}

func TestTickSkippedWhileUnfinished(t *testing.T) {
	rdb := useRedis(t, nil)
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	release := make(chan struct{})
	Handle("job", func(context.Context, []byte) error { <-release; return errors.New("failed") })
	Cron(never, "job", nil)
	tick := replica(t, "job")
	wantOutcome(t, tick(1000), tickCreated)

	skipped := func(state string) {
		t.Helper()
		waitState(t, rdb, "job:1000", state)
		out.Reset()
		wantOutcome(t, tick(2000), tickBlocked)
		wantLast(t, rdb, "1000")
		if s := stateOf(t, rdb, "job:2000"); s != "gone" {
			t.Fatalf("a second task while the first is %s: %s", state, s)
		}
		line := out.String()
		for _, part := range []string{"job", time.Unix(2000, 0).UTC().Format(time.RFC3339), "job:1000"} {
			if !strings.Contains(line, part) {
				t.Errorf("log line %q does not name %s", line, part)
			}
		}
	}
	skipped("pending")
	startRun(t)
	skipped("active")
	close(release)
	skipped("retry")
}

func TestTickAfterASkippedOne(t *testing.T) {
	rdb := useRedis(t, nil)
	Cron(never, "job", nil)
	tick := replica(t, "job")
	wantOutcome(t, tick(1000), tickCreated)
	wantOutcome(t, tick(2000), tickBlocked)
	wantOutcome(t, tick(3000), tickBlocked)
	if err := inspect(rdb).DeleteTask("default", "job:1000"); err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, tick(4000), tickCreated)
	wantLast(t, rdb, "4000")
}

func TestArchivedTaskDoesNotBlock(t *testing.T) {
	rdb := useRedis(t, nil)
	Handle("job", func(context.Context, []byte) error { return errors.New("failed for good") })
	Cron(never, "job", nil, MaxRetry(0))
	tick := replica(t, "job")
	wantOutcome(t, tick(1000), tickCreated)
	cancel, done := startRun(t)
	waitState(t, rdb, "job:1000", "archived")
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, tick(2000), tickCreated)
	wantLast(t, rdb, "2000")
}

func TestDeletedTaskDoesNotBlock(t *testing.T) {
	rdb := useRedis(t, nil)
	Cron(never, "job", nil)
	tick := replica(t, "job")
	wantOutcome(t, tick(1000), tickCreated)
	if err := inspect(rdb).DeleteTask("default", "job:1000"); err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, tick(2000), tickCreated)
	wantLast(t, rdb, "2000")
}

// Only a redis that lost keys gets here. The next tick must see the task again.
func TestLostLastTickIsRestored(t *testing.T) {
	rdb := useRedis(t, nil)
	Cron(never, "job", nil)
	tick := replica(t, "job")
	wantOutcome(t, tick(1000), tickCreated)
	rdb.Del(t.Context(), "asynq:{default}:cron:job")
	wantOutcome(t, tick(1000), tickExists)
	wantLast(t, rdb, "1000")
	wantOutcome(t, tick(2000), tickBlocked)
}

func TestOlderTickIsDropped(t *testing.T) {
	rdb := useRedis(t, nil)
	Cron(never, "job", nil)
	tick := replica(t, "job")
	wantOutcome(t, tick(5000), tickCreated)
	if err := inspect(rdb).DeleteTask("default", "job:5000"); err != nil {
		t.Fatal(err)
	}
	wantOutcome(t, tick(4000), tickOlder)
	wantLast(t, rdb, "5000")
	if s := stateOf(t, rdb, "job:4000"); s != "gone" {
		t.Fatalf("the old tick made a task: %s", s)
	}
}

func TestCronTaskKeepsItsOptions(t *testing.T) {
	rdb := useRedis(t, map[string]any{"asynq.default_max_retry": 4, "asynq.default_timeout": "11m"})
	Cron(never, "own", map[string]int{"n": 1}, Queue("low"), MaxRetry(7), Timeout(2*time.Minute))
	Cron(never, "plain", nil)
	wantOutcome(t, replica(t, "own")(1000), tickCreated)
	wantOutcome(t, replica(t, "plain")(1000), tickCreated)

	own, err := inspect(rdb).GetTaskInfo("low", "own:1000")
	if err != nil {
		t.Fatal(err)
	}
	if own.MaxRetry != 7 || own.Timeout != 2*time.Minute || string(own.Payload) != `{"n":1}` {
		t.Errorf("own: retry %d, timeout %s, payload %s", own.MaxRetry, own.Timeout, own.Payload)
	}
	plain, err := inspect(rdb).GetTaskInfo("default", "plain:1000")
	if err != nil {
		t.Fatal(err)
	}
	if plain.MaxRetry != 4 || plain.Timeout != 11*time.Minute {
		t.Errorf("plain: retry %d, timeout %s, want 4 and 11m", plain.MaxRetry, plain.Timeout)
	}
	// -1: the key has no expiry.
	if ttl := rdb.TTL(t.Context(), "asynq:{low}:cron:own").Val(); ttl != -1 {
		t.Errorf("TTL of the last tick: %d, want -1", ttl)
	}
}

// recorder keeps the commands that go through a client.
type recorder struct{ cmds [][]any }

func (r *recorder) DialHook(next redis.DialHook) redis.DialHook { return next }
func (r *recorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (r *recorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		r.cmds = append(r.cmds, cmd.Args())
		return next(ctx, cmd)
	}
}

func TestEnqueueScriptIsTheOneWeCopied(t *testing.T) {
	rdb := useRedis(t, nil)
	rec := &recorder{}
	rdb.AddHook(rec)
	if _, err := asynq.NewClientFromRedisClient(rdb).Enqueue(asynq.NewTask("plain", nil)); err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum([]byte(asynqEnqueueScript))
	want := hex.EncodeToString(sum[:])
	for _, args := range rec.cmds {
		if args[0] == "evalsha" {
			if args[1] != want {
				t.Fatalf("asynq's enqueue script is %v, our copy %s: compare rdb.go with the copy", args[1], want)
			}
			return
		}
	}
	t.Fatal("asynq enqueued without EVALSHA")
}

func TestUnknownScriptIsRefused(t *testing.T) {
	rdb := useRedis(t, nil)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	guarded := newCronRedis(cfg)
	defer guarded.Close()
	client := asynq.NewClientFromRedisClient(guarded)
	const script = `return redis.call("SET", "x", "1")`
	sha := rdb.ScriptLoad(t.Context(), script).Val()

	for name, call := range map[string]func() error{
		"eval":    func() error { return guarded.Eval(t.Context(), script, nil).Err() },
		"evalsha": func() error { return guarded.EvalSha(t.Context(), sha, nil).Err() },
		"pipeline": func() error {
			_, err := guarded.Pipelined(t.Context(), func(p redis.Pipeliner) error {
				p.Eval(t.Context(), script, nil)
				return nil
			})
			return err
		},
		"another script of asynq": func() error {
			_, err := client.Enqueue(asynq.NewTask("job", nil), asynq.ProcessIn(time.Hour))
			return err
		},
		"asynq's enqueue without a tick": func() error {
			_, err := client.Enqueue(asynq.NewTask("job", nil))
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	for _, key := range rdb.Keys(t.Context(), "*").Val() {
		if key != "asynq:queues" { // asynq adds the queue's name before its script
			t.Errorf("a refused script wrote %s", key)
		}
	}
}

func TestTickWorksWithAndWithoutTheScriptInRedis(t *testing.T) {
	rdb := useRedis(t, nil)
	Cron(never, "job", nil)
	tick := replica(t, "job")
	flush := func() {
		t.Helper()
		if err := rdb.ScriptFlush(t.Context()).Err(); err != nil {
			t.Fatal(err)
		}
	}
	end := func(id string) {
		t.Helper()
		if err := inspect(rdb).DeleteTask("default", id); err != nil {
			t.Fatal(err)
		}
	}
	flush()
	wantOutcome(t, tick(1000), tickCreated)
	end("job:1000")
	wantOutcome(t, tick(2000), tickCreated) // cached now
	flush()
	wantOutcome(t, tick(3000), tickBlocked)
	end("job:2000")
	flush()
	wantOutcome(t, tick(4000), tickCreated)
	wantLast(t, rdb, "4000")
}

// gate is a port in front of redis that cuts every connection until it is opened.
type gate struct {
	net.Listener
	open atomic.Bool
	cut  atomic.Int32
}

func newGate(t *testing.T, target string) *gate {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{Listener: l}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			if !g.open.Load() {
				g.cut.Add(1)
				in.Close()
				continue
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				in.Close()
				continue
			}
			go func() { io.Copy(out, in); out.Close() }()
			go func() { io.Copy(in, out); in.Close() }()
		}
	}()
	return g
}

func shortRetries(t *testing.T) {
	old := tickRetryEvery
	tickRetryEvery = 10 * time.Millisecond
	t.Cleanup(func() { tickRetryEvery = old })
}

func TestTickRetriesUntilRedisAnswers(t *testing.T) {
	mr := miniredis.RunT(t)
	g := newGate(t, mr.Addr())
	useConfig(t, map[string]any{"redis.addr": g.Addr().String()})
	shortRetries(t)
	Cron(never, "job", nil)
	client := cronClient(t)

	done := make(chan struct{})
	go func() {
		defer close(done)
		fireTick(context.Background(), client, crons["job"], time.Unix(1000, 0), time.Now().Add(15*time.Second))
	}()
	// More than go-redis would try by itself.
	eventually(t, "many attempts failed", func() bool { return g.cut.Load() >= 30 })
	g.open.Store(true)
	<-done
	if !mr.Exists("asynq:{default}:t:job:1000") {
		t.Fatal("no task after redis came back")
	}
}

func TestTickGivesUp(t *testing.T) {
	mr := miniredis.RunT(t)
	g := newGate(t, mr.Addr())
	useConfig(t, map[string]any{"redis.addr": g.Addr().String()})
	shortRetries(t)
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	Cron(never, "job", nil)
	fireTick(context.Background(), cronClient(t), crons["job"], time.Unix(1000, 0), time.Now().Add(100*time.Millisecond))
	if g.cut.Load() < 2 {
		t.Errorf("%d attempts, want more than one", g.cut.Load())
	}
	if !strings.Contains(out.String(), "job") {
		t.Errorf("a lost tick is not logged: %q", out.String())
	}
}

func TestCronPanics(t *testing.T) {
	useConfig(t, nil)
	Cron("0 3 * * *", "twice", nil)
	for _, c := range []struct {
		name, spec, taskType string
		payload              any
		opt                  Option
	}{
		{"Unique", "0 3 * * *", "a:unique", nil, Unique(time.Hour)},
		{"TaskID", "0 3 * * *", "a:taskid", nil, TaskID("x")},
		{"ProcessIn", "0 3 * * *", "a:in", nil, ProcessIn(time.Hour)},
		{"ProcessAt", "0 3 * * *", "a:at", nil, ProcessAt(time.Now())},
		{"Group", "0 3 * * *", "a:group", nil, asynq.Group("g")},
		{"every", "@every 5m", "a:every", nil, nil},
		{"every with a zone", "CRON_TZ=UTC @every 5m", "a:everytz", nil, nil},
		{"invalid", "0 3 * *", "a:invalid", nil, nil},
		{"a date that never comes", "0 0 30 2 *", "a:never", nil, nil},
		{"payload", "0 3 * * *", "a:payload", make(chan int), nil},
		{"same type twice", "0 4 * * *", "twice", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("no panic")
				}
				if text, ok := r.(string); !ok || !strings.Contains(text, c.taskType) {
					t.Errorf("panic %v does not name %s", r, c.taskType)
				}
			}()
			var opts []Option
			if c.opt != nil {
				opts = append(opts, c.opt)
			}
			Cron(c.spec, c.taskType, c.payload, opts...)
		})
	}
}

func TestCronTimeZone(t *testing.T) {
	useConfig(t, nil)
	Cron("CRON_TZ=Asia/Singapore 0 9 * * *", "job", nil)
	got := crons["job"].schedule.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if want := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("tick at %s, want %s", got, want)
	}
}

func TestNextTick(t *testing.T) {
	minutely, err := cron.ParseStandard("* * * * *")
	if err != nil {
		t.Fatal(err)
	}
	at := func(min, sec int) time.Time { return time.Date(2026, 1, 1, 10, min, sec, 0, time.UTC) }
	for _, c := range []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"in time", at(0, 1), at(1, 0)},
		{"the timer was early", at(0, 0).Add(-time.Millisecond), at(1, 0)},
		{"retries ran into the next tick", at(1, 1), at(1, 0)},
		{"stalled for minutes: the newest due tick only", at(5, 30), at(5, 0)},
	} {
		if got := nextTick(minutely, at(0, 0), c.now); !got.Equal(c.want) {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestRunFiresTheCrons(t *testing.T) {
	useRedis(t, nil)
	ids := make(chan string, 100)
	Handle("job", func(ctx context.Context, _ []byte) error { ids <- GetTaskID(ctx); return nil })
	Cron(never, "job", nil)
	c := crons["job"]
	c.schedule = cron.Every(time.Second)
	crons["job"] = c
	cancel, done := startRun(t)
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case id := <-ids:
			if seen[id] || !strings.HasPrefix(id, "job:") {
				t.Fatalf("task id %q after %v", id, seen)
			}
			seen[id] = true
		case <-time.After(15 * time.Second):
			t.Fatal("the cron does not fire")
		}
	}
	cancel()
	if err := waitDone(t, done); err != nil {
		t.Fatal(err)
	}
}
