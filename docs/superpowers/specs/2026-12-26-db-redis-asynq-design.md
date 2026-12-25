# db, redis, asynq: redesign

Status: proposed, waiting for the owner. Batch 2 of the rebuild (taskboard #15, #18).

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
- When the server does not answer, `Get` returns a handle whose every query returns the connection error. The next `Get`
  tries again, at most one attempt per second, so an outage does not queue every request behind a dial.
- After the first success the pool of `database/sql` reconnects by itself, as today.

### redis

- `Client()` stays.
- `CacheGet`, `CacheSet`, `CacheDel`, `CacheGetDel`, `CacheGetEx` take a context and a `time.Duration`.
- Deleted, no caller: the hash helpers, `Subscribe`, `Publish`, `ReleaseLock`, `HttpSub`, `WsSub`, the metrics, the
  late-message cache. `TryLock` has one caller, an alert window that is never released: it becomes `Client().SetNX`.
- `NewBroadcast(namespace, opts...)` is the only constructor; the shared key without a namespace goes.
- A WebSocket subscription is accepted only while Redis has confirmed ours; otherwise it is answered 503.
- When the Redis connection is lost, every local subscriber is closed with code 1012. Clients already reconnect and
  fetch the current state, so a gap becomes a resync instead of a silent loss.

### asynq

```go
asynq.Handle("email:send", send)
asynq.Cron("0 3 * * *", "report:daily", nil)
asynq.Enqueue(ctx, "email:send", payload, asynq.ProcessIn(time.Minute))
asynq.Mount(router, "/asynqmon") // the UI, nothing else
err := asynq.Run(ctx)            // worker and cron; after ctx ends it waits for running tasks
```

- Only `Run` starts work, and it installs no signal handler: the service cancels `ctx` and waits for the return.
- A tick of a cron has one task id, made of the type and the tick's time, kept for an hour after the run. Replicas
  that tick at different moments therefore make one task.
- A tick is skipped, with a log line, while the run of an earlier tick is still waiting, running or retrying. A run that
  failed for good never blocks a later tick.
- `Cron` refuses `Unique` and `@every`: the first is the defect, the second has no common tick time across replicas.
- The connection comes from `redis.*` only; `asynq.redis_*` goes. Checked on 2026-12-26: no production config sets it.
- `EnqueueContext`, `EnqueueIn`, `EnqueueAt`, `EnqueueUnique`, `MonitorHandler`, `GetConfig` and `Shutdown` go.

## Verification

- Tests first, against a real MariaDB and Redis on k2ci; the Redis tests drop connections with `CLIENT KILL`.
- TLA+, each property with a planted bug:
  - cron: two replicas with clock skew, worker crash, retries, archive. At most one task per tick; a dead run never blocks
    a later tick; two runs of one cron never overlap.
  - broadcast: subscribe, connection loss, reconnect, publish. A subscriber either gets a message published after its
    "subscribed" frame, or is closed.
- No lock model: the lock is deleted.

## Breaks for the services

| Service | Change |
|---|---|
| k2app | 18 crons lose `Unique`; `Run(ctx)` before exit; about 40 cache calls; one `SetNX` |
| meet | about 45 cache calls; a namespace for its broadcast; `Run(ctx)` |
| nextpay | 12 crons lose `Unique`; `GetError` goes; `Run(ctx)` |
| platform | `MustGet` becomes `Get` |

## Left to the builder

How `Get` builds the handle for an outage, how a tick finds the state of the earlier run, and the drain time limit
(hibiken's default is 8 s).
