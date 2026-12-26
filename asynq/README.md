# asynq

Background and scheduled tasks on Redis, on top of [hibiken/asynq](https://github.com/hibiken/asynq).

```go
asynq.Handle("email:send", sendEmail)
asynq.Cron("0 3 * * *", "report:daily", nil)
asynq.Enqueue(ctx, "email:send", payload, asynq.ProcessIn(time.Minute))
asynq.Mount(router, "/asynqmon") // the UI, nothing else
err := asynq.Run(ctx)            // worker and cron; after ctx ends it waits for running tasks
```

## A service

Only `Run` starts work. It installs no signal handler: cancel its context, and wait until it returns before the
process exits.

```go
func main() {
	viper.SetConfigFile("config.yml")
	if err := viper.ReadInConfig(); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	asynq.Handle("email:send", func(ctx context.Context, payload []byte) error {
		var mail Mail
		if err := asynq.Unmarshal(payload, &mail); err != nil {
			return err
		}
		return send(ctx, mail)
	})

	r := gin.Default()
	asynq.Mount(r.Group("/admin", requireAdmin), "/asynqmon")
	srv := &http.Server{Addr: ":8080", Handler: r}
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Print(err)
			stop()
		}
	}()

	if err := asynq.Run(ctx); err != nil { // blocks until ctx ends and the tasks are done
		log.Print(err)
	}
	srv.Shutdown(context.Background())
}
```

A process that only enqueues does not call `Run`. A process that only works needs no HTTP server.

When the context ends, `Run` stops the crons, takes no new task and waits up to 30 s for the running ones. The context
of a handler is not cancelled by that, and a handler can still call `Enqueue`. A task that is still running after 30 s
goes back to the queue and runs again later. Give the process more than 40 s before it is killed.

A task can run twice: its worker died, it did not end in time, or someone ran it again in the UI. Handlers must bear it.

## Cron

`Cron(spec, type, payload, opts...)`, called before `Run`, makes one task per tick, however many replicas run.

- `spec` has five fields, or is `@hourly`, `@daily`, `@weekly`, `@monthly` or `@yearly`. The time zone is the server's;
  `CRON_TZ=Asia/Singapore 0 9 * * *` sets another.
- A tick is skipped, with a log line, while the task of the last tick is waiting, running or retrying. A task that
  failed for good does not hold later ticks back. With the defaults a task that keeps failing blocks for about 2 h; more
  retries or a longer timeout move that limit.
- While Redis does not answer, a tick is tried again for up to a minute. After that it is lost, with a log line.
- Ticks that pass while no replica runs are not made up for.
- `Cron` panics on an invalid spec, on a date that never comes, on `@every` (replicas share no tick time), on a second
  cron for the same type, on a payload that JSON cannot encode, and on the options `Unique`, `TaskID`, `ProcessIn`,
  `ProcessAt` and `Group`: the tick decides these.

Redis holds the last tick of a cron under `asynq:{<queue>}:cron:<type>`. If that key is evicted or lost, one task too
many can be made. Moving a cron to another queue has the same effect, because the new queue knows no last tick: around
that deploy a tick can make a second task, or one that overlaps a task still in the old queue.

The check of the last tick and asynq's enqueue are one Lua script. It holds a copy of asynq's script, so an upgrade of
hibiken/asynq that changes it makes every tick fail with an error; `TestEnqueueScriptIsTheOneWeCopied` finds that first.
The algorithm is checked in [spec/CronTick.tla](spec/CronTick.tla): change the model with the code.

## Configuration

The connection is `redis.addr` (required), `redis.password` and `redis.db`. All other keys are optional and described in
[asynq_config.yml](asynq_config.yml).

Without `redis.addr`, `Enqueue` and `Run` return `redis.addr is required`, and `Mount` panics with it.
