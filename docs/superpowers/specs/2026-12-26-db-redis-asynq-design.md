# db, redis, asynq: redesign

Status: approved by the owner on 2026-12-26. Batch 2 of the rebuild (taskboard #15, #18).

## Why

Read in the code at 715ef98 and in the services that use it. Each defect gets a failing test before its fix.

| Module | Defect | What a user sees |
|---|---|---|
| db | The first connection attempt runs in a `sync.Once`; a failure is kept forever and `Get` returns nil or a half-built handle | The database is restarted while a service starts: the service panics on every request until someone restarts it |
| asynq | A cron task that fails all its retries is archived and keeps its `Unique` lock until the TTL ends. k2app uses 25 h on daily tasks | The day after a failed run is skipped without a trace |
| asynq | `Unique` is released when a task ends. Two replicas tick some milliseconds apart, so a short task can end in between | The task runs twice |
| asynq | `Enqueue` and `Mount` start the worker in a goroutine, nobody waits for it, and three goroutines listen for the signal | A deploy kills running tasks; they run again after the lease ends |
| redis | `Broadcast` ignores whether Redis confirmed the subscription, and tells nobody after a reconnect | Messages sent in between are lost while the browser or box believes it is up to date; the "subscribed" frame of k2app promises the opposite |
| redis | The late-message cache writes a struct go-redis cannot encode, and drops the error | It has never stored anything |
| redis | `ReleaseLock` deletes the lock of whoever holds it | No service uses it as a lock |

## Goals and limits

- Each defect above cannot happen, or is an error the caller sees.
- Less API than today. No compatibility: the services move once, after the last batch.
- Not in this batch: the `growth` module's use of `db` (batch 3), and the services themselves.

## Approaches

1. **Fix in place**: keep the API, patch each defect. Smallest diff. But the worker that starts as a side effect cannot
   be waited for without a new call, and `Unique` on a cron stays a trap for each new task.
2. **Redesign the parts that cause the defects, delete what nobody uses** (chosen). The services change some call sites.
3. **Drop the modules, use gorm, go-redis and hibiken/asynq directly.** Fewest lines here, but every service would then
   write its own cron, broadcast and drain logic, where the defects are.

## Design

### db

`Get() *gorm.DB` is the whole API; `MustGet`, `GetError`, `Close` and `Reset` go.

- A missing `database.dsn` panics with the key's name: it is a deployment error.
- There is one handle for the life of the process, and it reconnects by itself. When the server does not answer, `Get`
  panics with the reason and does not remember the failure: the next call tries again. gin's and asynq's recovery turn
  the panic into a failed request or task; at startup the process ends and its supervisor starts it again.
- An attempt takes at most 5 s. For one second after a failure `Get` panics at once, so an outage does not queue every
  request behind a dial.
- Changed on 2026-12-26, before the code: `Get` was to return a reduced handle during an outage and the full one later.
  `tenant.Guard` and gorm plugins live in the callbacks of the handle they were given, so the second handle would have
  had no tenant isolation. Keeping the reduced one is no way out either: without the server's version gorm does not read
  back column defaults on MariaDB.

### redis

- `Client()` stays.
- `CacheGet`, `CacheSet`, `CacheDel`, `CacheGetDel`, `CacheGetEx` take a context and a `time.Duration`.
- Deleted, no caller: `Delete`, `Del`, `Load`, the hash helpers, `Subscribe`, `Publish`, `ReleaseLock`, `HttpSub`,
  `WsSub`, the metrics, the late-message cache. `TryLock` has one caller, an alert window that is never released: it
  becomes `Client().SetNX`.
- `NewBroadcast(namespace, opts...)` is the only constructor; the shared key without a namespace goes.
- A WebSocket subscription is accepted only while Redis has confirmed ours; otherwise it is answered 503.
- When the subscription is lost, every local subscriber is closed with code 1012, so a gap becomes a resync instead of a
  silent loss. The loop reads the connection itself: go-redis' `Channel()` resubscribes without telling anyone.
- go-redis also reconnects inside `Receive` and `Ping`, sometimes without an error. So a loss is each of: a receive
  error; a receive timeout, since the bytes read before it are gone; a second subscription reply; a pong while Redis
  has not confirmed (go-redis drops the error of a failed SUBSCRIBE); the end of `Run`. The pubsub is then thrown away.
- A goroutine pings more often than the receive timeout, so a healthy connection never times out and a half-open one is
  found within 15 s.
- A loss clears "confirmed" and closes the subscribers under one lock; under the same lock a new subscriber is checked,
  added and given its "subscribed" frame. Two steps instead of one leave a subscriber open with a gap.
- A subscriber that reads too slowly is closed with 1013, as today.
- The price: when Redis drops, all clients of that service reconnect at about the same time. Read on 2026-12-26: the
  chat clients, the box agent, meet's webinar and waiting pages and nextpay's phone worker all recover from any close,
  by reconnecting with a backoff or by polling, and fetch the state again. meet's webinar page reconnects without jitter
  and is up to date at its next heartbeat, 30 s at most.

### asynq

```go
asynq.Handle("email:send", send)
asynq.Cron("0 3 * * *", "report:daily", nil)
asynq.Enqueue(ctx, "email:send", payload, asynq.ProcessIn(time.Minute))
asynq.Mount(router, "/asynqmon") // the UI, nothing else
err := asynq.Run(ctx)            // worker and cron; after ctx ends it waits for running tasks
```

- Only `Run` starts work, and it installs no signal handler: the service cancels `ctx` and waits for the return.
- A tick of a cron has one task id, made of the type and the tick's time in UTC. Redis holds, per cron, the last tick
  that was enqueued. One Lua script checks that tick and the state of its task, stores the new tick and creates the
  task. Replicas that tick at different moments therefore make one task, and one that comes late with an older tick
  makes none.
- Why one script: with a check first and asynq's `Enqueue` second, a replica that stalls in between makes a second or an
  overlapping task. asynq has no call for this, so a go-redis hook on the cron's own client puts the check in front of
  asynq's enqueue script. It relies on asynq internals; a test fails when an upgrade of asynq changes that script.
- A tick is skipped, with a log line, while the task of that last tick is waiting, running or retrying. The state asked
  for is that of the last tick *enqueued*, not of the previous tick: that one may itself have been skipped. A run that
  failed for good never blocks a later tick.
- How long a failing run can block: with our defaults (3 retries, 30 min per run) about 2 h, so a daily task never loses
  a day. A cron that sets more retries or a longer timeout moves that limit.
- `Cron` panics at registration on an invalid expression, on the options `Unique` (the defect), `TaskID`, `ProcessIn`,
  `ProcessAt` and `Group` (the tick decides these), on `@every` (no common tick time across replicas; no service
  uses it) and on a second cron for the same type (the two would share task ids; no service has one).
- The time zone stays the server's; `CRON_TZ=` in the expression overrides it, as today.
- When Redis does not answer at a tick, the script is run again for up to a minute; running it twice changes nothing.
- The last-tick key must survive: a Redis that evicts keys or loses its data may make one task too many.
- A run can still happen twice: a worker that loses its lease, or a rerun from the UI. Handlers must bear it, as today.
- The drain is bounded: a task still running at the limit goes back to the queue and runs again after the restart.
- The connection comes from `redis.*` only; `asynq.redis_*` goes. Checked on 2026-12-26: no production config sets it.
- `EnqueueContext`, `EnqueueIn`, `EnqueueAt`, `EnqueueUnique`, `MonitorHandler`, `GetConfig` and `Shutdown` go.

## Verification

- Tests first, against a real MariaDB and Redis on k2ci; the Redis tests drop connections with `CLIENT KILL`.
- TLA+, each property with a planted bug:
  - `asynq/spec/CronTick`: up to three replicas or four ticks, unbounded skew and stalls, worker crash, a lease that
    ends while the handler lives, retries, archive, reruns from the UI. At most one task per tick; no new task while the
    last one is unfinished; a dead run never blocks a later tick. Overlapping runs of one task are allowed.
  - `redis/spec/Broadcast`: two subscribers, three messages, every loss above, a slow reader. A subscriber gets every
    message published after its "subscribed" frame, or is closed in the end.
  - Both were checked against this design before any code. They describe the design; the tests check the code.
- No lock model: the lock is deleted.

## Breaks for the services

| Service | Change |
|---|---|
| k2app | 19 crons lose `Unique`; `Run(ctx)` before exit; about 40 cache calls; one `SetNX` |
| meet | 3 crons lose `Unique`; about 45 cache calls; a namespace for its broadcast; `Run(ctx)` |
| nextpay | 13 crons lose `Unique`; `GetError` goes; `Run(ctx)` |
| platform | `MustGet` becomes `Get` |

In this repository `example` moves in this batch. `growth` pins the published `db` and moves in batch 3; until then no
service can use the new `db` together with `growth`.

## Left to the builder

Decided: the drain waits 30 s.
