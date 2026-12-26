package asynq

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/robfig/cron/v3"
)

const (
	tickRetryFor       = time.Minute
	tickAttemptTimeout = 5 * time.Second
)

var tickRetryEvery = 2 * time.Second // a variable for the tests

type cronTask struct {
	taskType string
	schedule cron.Schedule
	payload  []byte
	opts     []Option
}

// Cron makes a task of the given type at every tick of spec, once for all replicas. Call it before Run.
//
// spec has five fields (minute, hour, day, month, weekday) or is @hourly, @daily, @weekly, @monthly or @yearly. Its
// time zone is the server's, or the one in front of it: "CRON_TZ=Asia/Singapore 0 9 * * *".
//
// A tick is skipped, with a log line, while the task of the last one is waiting, running or retrying. A task that
// failed for good does not hold later ticks back.
//
// Cron panics on what cannot work: an invalid spec, @every (replicas share no tick time), a second cron for the type,
// and the options Unique, TaskID, ProcessIn, ProcessAt and Group, which the tick decides.
func Cron(spec, taskType string, payload any, opts ...Option) {
	fail := func(reason any) { panic(fmt.Sprintf("asynq: cron %s (%s): %v", taskType, spec, reason)) }
	schedule, err := cron.ParseStandard(spec)
	if err != nil {
		fail(err)
	}
	if _, ok := schedule.(*cron.SpecSchedule); !ok {
		fail("@every has no tick time that replicas share")
	}
	if schedule.Next(time.Now()).IsZero() {
		fail("the date never comes")
	}
	for _, opt := range opts {
		switch opt.Type() {
		case asynq.UniqueOpt, asynq.TaskIDOpt, asynq.ProcessInOpt, asynq.ProcessAtOpt, asynq.GroupOpt:
			fail(opt.String() + " is not for a cron: the tick decides it")
		}
	}
	data, err := marshal(payload)
	if err != nil {
		fail(err)
	}
	registry.Lock()
	defer registry.Unlock()
	if _, ok := crons[taskType]; ok {
		fail("the type has a cron already")
	}
	crons[taskType] = cronTask{taskType, schedule, data, opts}
}

// runCron fires the ticks of one cron until ctx ends. The ticks that passed before it started are not made up for.
func runCron(ctx context.Context, client *asynq.Client, c cronTask) {
	tick := c.schedule.Next(time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(tick)):
		}
		until := time.Now().Add(tickRetryFor)
		if next := c.schedule.Next(tick); next.Before(until) {
			until = next
		}
		fireTick(ctx, client, c, tick, until)
		tick = nextTick(c.schedule, tick, time.Now())
	}
}

// nextTick is the tick after the given one. When several are due by now it is the newest of them: after retries that
// ran into the next tick that one still fires, after a long stall the missed ones do not all follow.
func nextTick(s cron.Schedule, tick, now time.Time) time.Time {
	next := s.Next(tick)
	for later := s.Next(next); !later.After(now); later = s.Next(later) {
		next = later
	}
	return next
}

// fireTick enqueues the task of a tick. While redis does not answer it tries again until the given time: a second run
// of the script changes nothing.
func fireTick(ctx context.Context, client *asynq.Client, c cronTask, tick, until time.Time) {
	for {
		attempt, cancel := context.WithTimeout(ctx, tickAttemptTimeout)
		_, err := enqueueTick(attempt, client, c, tick)
		cancel()
		if err == nil || ctx.Err() != nil {
			return
		}
		if time.Now().Add(tickRetryEvery).After(until) {
			log.Printf("asynq: cron %s: tick %s is lost: %v", c.taskType, tick.UTC().Format(time.RFC3339), err)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(tickRetryEvery):
		}
	}
}

// tickOutcome is what the script did. The numbers are those in tickScript.
type tickOutcome int64

const (
	tickCreated tickOutcome = 1
	tickExists  tickOutcome = 2 // the task of this tick was enqueued before
	tickOlder   tickOutcome = 3 // a newer tick was enqueued before
	tickBlocked tickOutcome = 4 // the task of the last tick is unfinished
)

// tickRun goes with the context through asynq to the hook, and brings the outcome back.
type tickRun struct {
	taskType string
	tick     string
	outcome  tickOutcome
	last     string // the last tick enqueued, before this run
}

type tickRunKey struct{}

// enqueueTick makes the task of a tick, unless the script finds a reason against it.
func enqueueTick(ctx context.Context, client *asynq.Client, c cronTask, tick time.Time) (tickOutcome, error) {
	cfg, err := loadConfig()
	if err != nil {
		return 0, err
	}
	run := &tickRun{taskType: c.taskType, tick: strconv.FormatInt(tick.Unix(), 10)}
	task := asynq.NewTask(c.taskType, c.payload, withTaskDefaults(cfg, c.opts)...)
	_, err = client.EnqueueContext(context.WithValue(ctx, tickRunKey{}, run), task, TaskID(c.taskType+":"+run.tick))
	if err != nil && !errors.Is(err, asynq.ErrTaskIDConflict) {
		return 0, err
	}
	if run.outcome == 0 {
		return 0, errors.New("asynq did not run its enqueue script: compare its version with tickScript")
	}
	if run.outcome == tickBlocked {
		log.Printf("asynq: cron %s: tick %s skipped: task %s:%s is unfinished",
			c.taskType, tick.UTC().Format(time.RFC3339), c.taskType, run.last)
	}
	return run.outcome, nil
}

// asynqEnqueueScript is enqueueCmd of hibiken/asynq v0.26.0, internal/rdb/rdb.go, to the letter: the hook knows it by
// its SHA-1.
const asynqEnqueueScript = `
if redis.call("EXISTS", KEYS[1]) == 1 then
	return 0
end
redis.call("HSET", KEYS[1],
           "msg", ARGV[1],
           "state", "pending",
           "pending_since", ARGV[3])
redis.call("LPUSH", KEYS[2], ARGV[2])
return 1
`

// tickScript puts the check of the last tick in front of asynq's enqueue script, in one atomic step. It is the action
// Script of spec/CronTick.tla. To the keys and arguments of asynq's script it adds:
//
//	KEYS[3] -> asynq:{<queue>}:cron:<type>, the last tick enqueued
//	ARGV[4] -> the tick, in Unix seconds
//	ARGV[5] -> asynq:{<queue>}:t:<type>:, the key of a tick's task without the tick
//
// The task can only exist there when redis has lost the last tick: then the key is written again.
const tickScript = `
local last = redis.call("GET", KEYS[3])
if last then
	if tonumber(last) == tonumber(ARGV[4]) then
		return {2, last}
	end
	if tonumber(last) > tonumber(ARGV[4]) then
		return {3, last}
	end
	local state = redis.call("HGET", ARGV[5] .. last, "state")
	if state == "pending" or state == "active" or state == "retry" then
		return {4, last}
	end
end
local function enqueue()` + asynqEnqueueScript + `end
local created = enqueue()
redis.call("SET", KEYS[3], ARGV[4])
if created == 0 then
	return {2, last or ""}
end
return {1, last or ""}
`

var (
	asynqEnqueueSHA = sha1Hex(asynqEnqueueScript)
	tickScriptSHA   = sha1Hex(tickScript)
)

func sha1Hex(s string) string {
	sum := sha1.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// newCronRedis is the connection that only the crons use. fireTick does the retries.
func newCronRedis(cfg *config) *redis.Client {
	rdb := redis.NewClient(&redis.Options{
		Addr: cfg.redis.Addr, Password: cfg.redis.Password, DB: cfg.redis.DB,
		MaxRetries: -1, ContextTimeoutEnabled: true,
	})
	rdb.AddHook(tickHook{})
	return rdb
}

// tickHook runs tickScript in place of asynq's enqueue script, and refuses every other script: that is what an asynq
// with another enqueue script looks like, and it must not enqueue without the check.
type tickHook struct{}

func (tickHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (tickHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if !isScript(cmd) {
			return next(ctx, cmd)
		}
		call, ok := cmd.(*redis.Cmd)
		run, _ := ctx.Value(tickRunKey{}).(*tickRun)
		if !ok || run == nil || !isAsynqEnqueue(cmd) {
			return errRefused
		}
		reply, err := runTickScript(ctx, next, run, cmd.Args())
		if err != nil {
			return err
		}
		run.outcome, run.last = reply.outcome, reply.last
		created := int64(0) // asynq: the task id exists
		if run.outcome == tickCreated {
			created = 1
		}
		call.SetVal(created)
		return nil
	}
}

// go-redis sends the setup of a connection through this hook too, so only scripts are refused.
func (tickHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if isScript(cmd) {
				return errRefused
			}
		}
		return next(ctx, cmds)
	}
}

var errRefused = errors.New("a script other than asynq's known enqueue script: compare asynq's version with tickScript")

func isScript(cmd redis.Cmder) bool {
	return strings.HasPrefix(cmd.Name(), "eval") || strings.HasPrefix(cmd.Name(), "fcall")
}

// isAsynqEnqueue: EVALSHA <sha> 2 <keys> <args>, or EVAL with the source.
func isAsynqEnqueue(cmd redis.Cmder) bool {
	args := cmd.Args()
	if len(args) != 8 {
		return false
	}
	script, _ := args[1].(string)
	return cmd.Name() == "evalsha" && script == asynqEnqueueSHA || cmd.Name() == "eval" && script == asynqEnqueueScript
}

type tickReply struct {
	outcome tickOutcome
	last    string
}

func runTickScript(ctx context.Context, next redis.ProcessHook, run *tickRun, asynqArgs []any) (tickReply, error) {
	taskKey, pendingKey := asynqArgs[3].(string), asynqArgs[4]
	queue := strings.TrimSuffix(taskKey, "t:"+run.taskType+":"+run.tick) // asynq:{<queue>}:
	args := []any{3, taskKey, pendingKey, queue + "cron:" + run.taskType}
	args = append(args, asynqArgs[5:]...)
	args = append(args, run.tick, queue+"t:"+run.taskType+":")

	cmd := redis.NewCmd(ctx, append([]any{"evalsha", tickScriptSHA}, args...)...)
	err := next(ctx, cmd)
	if redis.HasErrorPrefix(err, "NOSCRIPT") {
		cmd = redis.NewCmd(ctx, append([]any{"eval", tickScript}, args...)...)
		err = next(ctx, cmd)
	}
	if err != nil {
		return tickReply{}, err
	}
	if reply, ok := cmd.Val().([]any); ok && len(reply) == 2 {
		outcome, ok1 := reply[0].(int64)
		last, ok2 := reply[1].(string)
		if ok1 && ok2 {
			return tickReply{tickOutcome(outcome), last}, nil
		}
	}
	return tickReply{}, fmt.Errorf("unexpected reply of tickScript: %v", cmd.Val())
}
