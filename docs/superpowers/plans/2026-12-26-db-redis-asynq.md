# db, redis, asynq rebuild: implementation plan

**Goal:** the redesign of `docs/superpowers/specs/2026-12-26-db-redis-asynq-design.md`, in code.

**Spec:** that file. Read all of it before you start; this plan only adds the decisions it leaves open.

**Shape:** three tasks without shared files, each built at the same time in its own worktree and branch. The
orchestrator merges them, runs all suites and the example.

## Global constraints

- Go 1.26.0. No new dependency beyond what a task names. `os.Getenv` only in tests.
- No compatibility: delete old functions and their tests; no deprecated wrappers.
- Touch only the files your task lists. Never push. Commit messages carry no AI attribution.
- English in files. Comments say why, in short sentences. Lines of Markdown and Go comments: at most 120 columns.
- TDD: write the test, run it, see it fail for the expected reason, then the code. A test that cannot compile yet
  because the function is missing counts as failing only once a stub makes it compile and fail on its assertion.
- Tests never run on the Mac. Use the `labtest` MCP tools with the absolute path of your worktree:
  `test_run(path, suites="kits", args="<module>")`, then `test_wait(job)`. One test:
  `args="<module> -- -run TestName"`. `kits` gives a real MariaDB and a private Redis, runs with `-race`, and fails on
  any skipped test. The `go` suite runs `-short` without either. So a test that needs a server reads
  `QTOOLKIT_TEST_DSN` or `QTOOLKIT_TEST_REDIS` and skips when it is empty.
- No fixed `sleep` to wait for something: poll with a deadline. A test takes seconds, not minutes: make intervals
  unexported fields or variables that tests shorten.
- At the end: `gofmt`, `go mod tidy` in the module, README and `<module>_config.yml` updated, suites green, committed.

## Review focus

1. Tenant isolation after a database outage: the handle that a guard was put on is the only one there is (task 1).
2. A message published between the loss of a subscription and its discovery: the subscriber is closed (task 2).
3. A cron task that failed for good: the next tick runs (task 3).
4. An upgrade of asynq that changes its enqueue script: an error, never an unguarded enqueue (task 3).
5. A handler that enqueues while the worker drains: it still works (task 3).

## Task 1: db

**Files:** `db/*`, `example/*` (only the `db` calls), `plugin/skills/login/SKILL.md` (its `db.MustGet`), other README
files that name a deleted function.

**Produces:** `func Get() *gorm.DB`. Gone: `MustGet`, `GetError`, `Close`, `Reset`. `Config` becomes unexported.

- Under one mutex: return the handle if there is one; if the last failure is younger than `retryAfter` (1 s), panic with
  the same error; else try. An attempt: `sql.Open`, pool settings, `PingContext` with `connectTimeout` (5 s), then
  `gorm.Open(mysql.New(mysql.Config{Conn: sqlDB, DSN: dsn}), ...)` with today's `gorm.Config`. Close the `sql.DB` when
  the attempt fails. A caller with a handle must not wait for the mutex behind another caller's attempt.
- Panic value: an `error`. A missing key: `database.dsn is required`. A failed attempt: `database: ` and the cause; it
  must hold neither the password nor the DSN.

Tests, `db/get_test.go`; the outage is a local TCP proxy in the test, in front of `QTOOLKIT_TEST_DSN`, that can refuse:

| Test | Asserts |
|---|---|
| `TestGetNamesTheMissingKey` | no DSN: the panic is an error with text `database.dsn is required` |
| `TestGetTriesAgainAfterAFailedStart` | proxy refuses: `Get` panics; proxy opens, `retryAfter` passes: `Get` works and `SELECT 1` gives 1 |
| `TestOutageDoesNotQueueCallers` | a listener that accepts and never answers, `connectTimeout` 200 ms: 20 callers at once all panic within 1 s |
| `TestHandleSurvivesAnOutage` | a callback registered on the first `Get` still runs, on a new `Get` and on the kept handle, after the proxy cut every connection and opened again |
| `TestGetReturnsOneHandle` | 20 concurrent first calls get the same pointer |
| `TestPanicHoldsNoPassword` | wrong password: the panic text has neither it nor the DSN |
| `TestCreateReadsBackDefaults` | a model with a `default:` column has the default in the struct after `Create` (MariaDB) |

Keep the pool and log tests. Final suites: `kits` and `kits-10.6` with `args="db example"`.

## Task 2: redis

**Files:** `redis/*`, except `redis/spec/*.matrix` and `.mutations`. Read `redis/spec/Broadcast.tla` first: its actions
are the algorithm, its header holds what go-redis was measured to do.

**Produces:**

```go
func Client() *redis.Client
func CacheGet(ctx context.Context, key string, val any) (bool, error)
func CacheSet(ctx context.Context, key string, val any, ttl time.Duration) error   // 0 = no expiry
func CacheDel(ctx context.Context, key string) error
func CacheGetDel(ctx context.Context, key string, val any) (bool, error)
func CacheGetEx(ctx context.Context, key string, val any, ttl time.Duration) (bool, error)
func NewBroadcast(namespace string, opts ...BroadcastOption) *Broadcast            // panics on ""
func (b *Broadcast) Run(ctx context.Context) error                                 // returns ctx.Err()
func (b *Broadcast) Pub(ctx context.Context, channel string, payload any) error
func (b *Broadcast) WsSubChannel(c *gin.Context, channel string) error
func (b *Broadcast) SubscriberCount(channel string) int
// options kept: WithSubscriberBuffer, WithCheckOrigin, WithSubscribedFrame
```

Everything else exported goes, except the `BroadcastMessage` and `BroadcastOption` types. The wire format of a message
and the Redis key `broadcast:<namespace>` stay.

- A positive ttl below 1 ms is an error: `CacheSet(ctx, k, v, 60)`, left over from the seconds of today, is 60 ns.
- `Client` panics with `redis.addr is required`.
- One mutex guards `confirmed`, the subscribers and their registration. Loss: under it, clear the flag and mark every
  subscriber closed (1012, reason `resubscribe`); write the close frames outside it, as `onKick` does today.
- Not confirmed when the request comes: 503 before the upgrade, and `WsSubChannel` returns an error. Lost during the
  upgrade: close with 1012.
- Registration puts the "subscribed" frame into the buffer under the same lock; the buffer holds at least that frame.
- `Run`: a new pubsub, `ReceiveTimeout` of 10 s, a goroutine that pings every 5 s. What counts as a loss is in the spec
  and the model. After a loss close the pubsub and start again at once; after a failed start wait 1 s. A payload that is
  not JSON is logged and skipped. A second `Run` at the same time returns an error.
- `Pub` returns the error of a payload that cannot be encoded.

Tests: keep those of `broadcast_test.go` that still apply (end to end, slow reader, namespace, origin, pong, client
close, frame, race), on the new API. Move the cache tests to miniredis. New, in `redis/loss_test.go`; `real` means
`QTOOLKIT_TEST_REDIS`, `script` a scripted RESP2 server in the test:

| Test | Asserts |
|---|---|
| `TestNoSubscriptionBeforeRedisConfirms` | no `Run`: 503, no upgrade; `SubscriberCount` 0 |
| `TestKilledConnectionClosesSubscribers` (real) | `CLIENT KILL TYPE pubsub`: every client reads close code 1012; a new subscription works again and gets the next `Pub` |
| `TestHalfOpenConnectionIsFound` (script) | the server goes silent: 1012 within ping interval plus timeout (shortened) |
| `TestReplyCutOffIsALoss` (script) | half of a message, then a stall past the timeout: 1012, although the connection lives |
| `TestSecondSubscriptionReplyIsALoss` (script) | an extra subscribe reply while confirmed: 1012 |
| `TestPongWithoutSubscriptionStartsAgain` (script) | first connection answers only pings: `Run` makes a new one and confirms |
| `TestNobodyRegistersDuringALoss` | with `-race`, 200 registrations against repeated losses: afterwards each is refused, closed, or gets the next message |
| `TestRunEndClosesSubscribers` | cancel: 1012 to every client, then 503 |
| `TestOldSecondsAreRefused` | `CacheSet(ctx, "k", 1, 60)` is an error, nothing is stored |

Update the header of `Broadcast.tla` last: the source files with line ranges, and that it now describes code.
Final suites: `kits` with `args="redis"`, and `args="redis -- -run Test -count=5"` once for flakiness.

## Task 3: asynq

**Files:** `asynq/*`, except `asynq/spec/*.matrix` and `.mutations`. Read `asynq/spec/CronTick.tla` first: its `Script`
action is the script, its header what hibiken/asynq does and where.

**Produces:**

```go
func Handle(taskType string, h HandlerFunc)
func Cron(spec, taskType string, payload any, opts ...Option)
func Enqueue(ctx context.Context, taskType string, payload any, opts ...Option) (*TaskInfo, error)
func Mount(r gin.IRouter, path string)
func Run(ctx context.Context) error
// kept as they are: HandlerFunc, TaskInfo, Option, the option variables, Unmarshal, GetTaskID
```

Gone: `EnqueueContext`, `EnqueueIn`, `EnqueueAt`, `EnqueueUnique`, `MonitorHandler`, `GetConfig`, `Shutdown`, exported
`Config` types, `asynq.redis_*`. New direct dependencies: `github.com/redis/go-redis/v9` and
`github.com/robfig/cron/v3`, at the versions already in `go.sum`; `github.com/alicebob/miniredis/v2` for tests.

- `redis.addr` missing: `Enqueue` and `Run` return `redis.addr is required`, `Mount` panics with it.
- `Run`: an error without any handler, and when it runs already. Start the server (`ShutdownTimeout` 30 s), then the
  crons. When `ctx` ends: stop the crons and wait for them, then `Shutdown` the server, return nil. The client of
  `Enqueue` stays open. No signal handler.
- One goroutine per cron: `cron.ParseStandard(spec)`, `next = schedule.Next(now)` in `time.Local`, wait, enqueue the
  nominal tick, retry on an error every 2 s until one minute has passed or the next tick is due.
- `Cron` panics as the spec lists; the text names the type.
- Task id `<type>:<tick in Unix seconds>`, queue as given by the options. The last tick is at
  `asynq:{<queue>}:cron:<type>`, same hash tag as asynq's keys, no TTL, Unix seconds.
- The script goes in by a go-redis hook on a client that only the crons use, passed to
  `asynq.NewClientFromRedisClient`. On `EVALSHA` or `EVAL` of asynq's enqueue script, the hook runs ours instead with
  the same keys and arguments plus the last-tick key, the tick and the task-key prefix, and sets the reply on the
  command. Keep a copy of asynq's script as a constant and know it by its SHA-1. Any other script on this client is an
  error: that is what an upgrade of asynq looks like. Hand the tick in, and the outcome (created, already there, older
  than the last, last one unfinished) back, through the context.
- `last one unfinished` is logged with type, tick and the id of the task that blocks it.

Tests, `asynq/cron_test.go` and `asynq/run_test.go`. Those that need asynq's worker or scripts use `QTOOLKIT_TEST_REDIS`
(`FLUSHDB` first, own `redis.db`); call the tick function directly instead of waiting for a minute:

| Test | Asserts |
|---|---|
| `TestTickMakesOneTask` | 10 goroutines, same tick: one created, one pending task with id `<type>:<unix>` |
| `TestSecondReplicaAfterTheTaskEnded` | tick runs and its task is gone; the same tick again creates nothing |
| `TestTickSkippedWhileUnfinished` | last task pending, then active, then retry: each time the next tick creates nothing and the last-tick key stays |
| `TestTickAfterASkippedOne` | tick 1 unfinished, 2 skipped, 3 still skipped; task 1 ends; 4 is created |
| `TestArchivedTaskDoesNotBlock` | the last task is archived: the next tick is created |
| `TestDeletedTaskDoesNotBlock` | the last task was deleted: the next tick is created |
| `TestOlderTickIsDropped` | 5 created, then 4: nothing |
| `TestCronTaskKeepsItsOptions` | queue, max retry and timeout given to `Cron`, and the config defaults without them, are in the stored task |
| `TestEnqueueScriptIsTheOneWeCopied` | a plain asynq client's script has our SHA-1 |
| `TestUnknownScriptIsRefused` | another script through the hooked client is an error and changes nothing |
| `TestTickRetriesUntilRedisAnswers` | the first attempts fail to connect; it is created once Redis is there |
| `TestCronPanics` | table: `Unique`, `TaskID`, `ProcessIn`, `ProcessAt`, `Group`, `@every 5m`, an invalid spec, the same type twice |
| `TestCronTimeZone` | `CRON_TZ=Asia/Singapore 0 9 * * *` has its tick at 01:00 UTC |
| `TestEnqueueStartsNothing` | after `Enqueue` with a handler registered, the task is still pending and no server is registered in Redis |
| `TestRunWaitsForRunningTasks` | cancel while a handler works for 1 s: `Run` returns after it ended, the task is not pending |
| `TestHandlerCanEnqueueDuringTheDrain` | `Enqueue` in a handler after the cancel succeeds |
| `TestRunWithoutHandlers`, `TestRunTwice` | errors |

Keep the defaults tests, without `setTestConfig` if viper does. Update the header of `CronTick.tla` last: the source
files with line ranges, and that it now describes code. Final suites: `kits` with `args="asynq"`, and
`args="asynq -- -run Test -count=5"` once for flakiness.

## Task 4: together (the orchestrator)

- [ ] Merge the three branches; `go work sync`; `kits`, `kits-10.6`, `go`.
- [ ] Rerun matrix and mutations of both models; compare each model action with the code.
- [ ] Run the example and a small program with two replicas of a cron against a real Redis; kill a connection.
- [ ] Update the root README and `CLAUDE.md`; the breaking changes in the commit message.
