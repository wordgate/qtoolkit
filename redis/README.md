# redis

The service's Redis client, a JSON cache, and a broadcast to WebSocket clients across replicas.

```bash
go get github.com/wordgate/qtoolkit/redis
```

## Configuration

Read from viper on the first use, see `redis_config.yml`. Without `redis.addr`, `Client` panics with
`redis.addr is required`.

```yaml
redis:
  addr: "localhost:6379"
  password: ""
  db: 0
```

## Client and cache

```go
redis.Client() // *redis.Client of go-redis, for everything that is not below

err := redis.CacheSet(ctx, "user:1", user, time.Hour) // as JSON; 0 = no expiry
found, err := redis.CacheGet(ctx, "user:1", &user)
found, err := redis.CacheGetDel(ctx, "code:1", &code)            // of many callers one gets it
found, err := redis.CacheGetEx(ctx, "session:1", &s, time.Hour)  // and a new expiry
err := redis.CacheDel(ctx, "user:1")
```

A ttl below 1 ms is an error: `CacheSet(ctx, key, val, 60)` means 60 ns, not 60 s.

## Broadcast

```go
b := redis.NewBroadcast("chat", redis.WithSubscribedFrame(gin.H{"type": "subscribed"}))
go b.Run(ctx) // returns ctx.Err() when ctx ends

router.GET("/ws/:room", func(c *gin.Context) {
	if err := b.WsSubChannel(c, c.Param("room")); err != nil {
		slog.Info("subscriber left", "err", err)
	}
})

err := b.Pub(ctx, "room-42", gin.H{"text": "hello"}) // from any replica
b.SubscriberCount("room-42")                         // in this process only
```

A client reads frames of the form `{"channel": "room-42", "timestamp": 1766707200000, "payload": {...}}`.

Replicas with the same namespace share messages through the Redis channel `broadcast:<namespace>`. Redis pub/sub
ignores `redis.db`, so services on one Redis need different namespaces.

| Option | Default |
|---|---|
| `WithSubscribedFrame(payload)`: the first frame of every subscription | none |
| `WithSubscriberBuffer(n)`: messages that wait for a slow client before it is closed | 64 |
| `WithCheckOrigin(fn)`: check of the `Origin` header | all pass |

### What a client can rely on

After the subscribed frame a client gets every message of its channel, or its socket is closed. It never stays open
with a gap. So a client fetches the current state after that frame, and on any close it reconnects, with a backoff and
jitter, and fetches the state again.

| Answer | Meaning |
|---|---|
| HTTP 503 before the upgrade | Redis has not confirmed our subscription: `Run` does not run, or Redis is down |
| Close code 1012 | A message may have been lost, or `Run` has ended |
| Close code 1013 | The client reads too slowly and its buffer is full |

When Redis drops the connection, all clients of the service get 1012 at about the same time. A half-open connection to
Redis is found within 15 s. That limit covers only finding it: go-redis dials again before it reports the error, so
while the Redis host cannot be reached at all, the clients are closed only when that dial has failed. Its timeout is 5 s
by default, so expect about 5 s more; that is from reading go-redis v9.23.0, not measured.

A client that answers no ping (sent every 30 s) for 70 s is closed, and so is one that blocks a write for 10 s.

The algorithm is modelled in `spec/Broadcast.tla`; change it together with the code.

## Tests

They run against miniredis and a scripted server. One needs a real Redis and is skipped without
`QTOOLKIT_TEST_REDIS=host:port`; it drops all pub/sub connections of that server.
