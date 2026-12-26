package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
)

// BroadcastMessage is one frame of a subscriber, and the message in Redis.
type BroadcastMessage struct {
	Channel   string `json:"channel"`
	Timestamp int64  `json:"timestamp"` // Unix milliseconds
	Payload   any    `json:"payload"`
}

// subscriber is one WebSocket of this process.
type subscriber struct {
	ch chan *BroadcastMessage // never closed: the loop may be sending to it

	// hangUp writes the close frame and closes the socket. It may block, so it gets its own goroutine.
	hangUp func(code int, reason string)
	reason string        // why Broadcast ended the subscription; set before done is closed
	done   chan struct{} // closed when Broadcast ended the subscription
}

// errNotSubscribed: a message published now would not reach the client.
var errNotSubscribed = errors.New("redis: broadcast has no confirmed subscription")

// BroadcastOption is an option of NewBroadcast.
type BroadcastOption func(*Broadcast)

// WithSubscriberBuffer sets how many messages wait for a slow subscriber before it is closed (default 64).
func WithSubscriberBuffer(n int) BroadcastOption {
	return func(b *Broadcast) {
		if n > 0 {
			b.subscriberBuffer = n
		}
	}
}

// WithCheckOrigin sets the check of the Origin header at the WebSocket handshake (default: all pass).
func WithCheckOrigin(fn func(*http.Request) bool) BroadcastOption {
	return func(b *Broadcast) {
		if fn != nil {
			b.checkOrigin = fn
		}
	}
}

// WithSubscribedFrame makes payload the first frame of every subscription. A client that has read
// it gets every later message of its channel or is closed, so it can fetch the current state then
// without a gap between the fetch and the subscription. The frame does not go through Redis.
func WithSubscribedFrame(payload any) BroadcastOption {
	return func(b *Broadcast) {
		b.subscribedFrame = payload
	}
}

// Broadcast sends messages to the WebSocket subscribers of a channel, on every replica.
type Broadcast struct {
	rds              *redis.Client
	key              string // of the Redis pub/sub channel that carries all our channels
	subscriberBuffer int
	checkOrigin      func(*http.Request) bool
	subscribedFrame  any // nil: none

	// The WebSocket side.
	pingInterval time.Duration
	pongWait     time.Duration // without a frame for this long the client is gone
	writeWait    time.Duration

	// The Redis side.
	redisPing    time.Duration // shorter than redisTimeout: a healthy connection never times out
	redisTimeout time.Duration
	retryWait    time.Duration // after a start that Redis did not confirm

	mu        sync.Mutex
	running   bool
	confirmed bool // Redis confirmed the subscription, and it is not known to be lost
	channels  map[string]map[*subscriber]struct{}
}

// NewBroadcast makes the broadcast of a namespace: replicas with the same one share messages, and
// services on the same Redis need different ones. It panics on an empty namespace.
func NewBroadcast(namespace string, opts ...BroadcastOption) *Broadcast {
	if namespace == "" {
		panic("redis: NewBroadcast requires a namespace")
	}
	b := &Broadcast{
		rds:              Client(),
		key:              "broadcast:" + namespace,
		subscriberBuffer: 64,
		checkOrigin:      func(*http.Request) bool { return true },
		pingInterval:     30 * time.Second,
		pongWait:         70 * time.Second,
		writeWait:        10 * time.Second,
		redisPing:        5 * time.Second,
		redisTimeout:     10 * time.Second,
		retryWait:        time.Second,
		channels:         make(map[string]map[*subscriber]struct{}),
	}
	for _, opt := range opts {
		opt(b)
	}
	return b
}

func (b *Broadcast) isConfirmed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.confirmed
}

func (b *Broadcast) confirm() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.confirmed = true
}

// lose ends all subscriptions, since a message may be missing. Clearing the flag in the same
// critical section matters: a subscriber that registers in between would stay, with a gap.
func (b *Broadcast) lose() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.confirmed = false
	for channel, subs := range b.channels {
		for sub := range subs {
			b.end(channel, sub, websocket.CloseServiceRestart, "resubscribe")
		}
	}
}

// end removes a registered subscriber and closes it. The caller holds the mutex.
func (b *Broadcast) end(channel string, sub *subscriber, code int, reason string) {
	b.remove(channel, sub)
	sub.reason = reason
	close(sub.done)
	go sub.hangUp(code, reason)
}

// remove does nothing for a subscriber that is gone. The caller holds the mutex.
func (b *Broadcast) remove(channel string, sub *subscriber) {
	delete(b.channels[channel], sub)
	if len(b.channels[channel]) == 0 {
		delete(b.channels, channel)
	}
}

// subscribe registers a subscriber, or returns nil when Redis has not confirmed our subscription.
// The check, the registration and the frame are one critical section, see lose.
func (b *Broadcast) subscribe(channel string, hangUp func(code int, reason string)) *subscriber {
	sub := &subscriber{
		ch:     make(chan *BroadcastMessage, b.subscriberBuffer),
		hangUp: hangUp,
		done:   make(chan struct{}),
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.confirmed {
		return nil
	}
	if b.subscribedFrame != nil {
		sub.ch <- newMessage(channel, b.subscribedFrame)
	}
	if b.channels[channel] == nil {
		b.channels[channel] = make(map[*subscriber]struct{})
	}
	b.channels[channel][sub] = struct{}{}
	return sub
}

func (b *Broadcast) unsubscribe(channel string, sub *subscriber) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.remove(channel, sub)
}

// deliver never blocks: a subscriber with a full buffer is closed.
func (b *Broadcast) deliver(message *BroadcastMessage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.channels[message.Channel] {
		select {
		case sub.ch <- message:
		default:
			log.Printf("broadcast %s: slow subscriber of %q closed", b.key, message.Channel)
			b.end(message.Channel, sub, websocket.CloseTryAgainLater, "slow consumer")
		}
	}
}

// SubscriberCount returns the number of subscribers of the channel in this process.
func (b *Broadcast) SubscriberCount(channel string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.channels[channel])
}

// WsSubChannel subscribes the request's WebSocket to the channel and returns when it is closed.
// While Redis has not confirmed our subscription it answers 503 and returns an error. When a
// message may have been lost it closes the socket with 1012, and a client that reads too slowly
// with 1013: the client reconnects and fetches the current state.
func (b *Broadcast) WsSubChannel(c *gin.Context, channel string) error {
	if !b.isConfirmed() {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return errNotSubscribed
	}
	upgrader := websocket.Upgrader{CheckOrigin: b.checkOrigin}
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return err
	}
	defer ws.Close()

	// The write loop below may hang in a write to a client that does not read: wait 1 s for it,
	// then close the socket under it.
	hungUp := make(chan struct{})
	hangUp := func(code int, reason string) {
		defer close(hungUp)
		ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
		ws.Close()
	}
	sub := b.subscribe(channel, hangUp)
	if sub == nil { // lost during the upgrade
		hangUp(websocket.CloseServiceRestart, "resubscribe")
		return errNotSubscribed
	}
	defer b.unsubscribe(channel, sub)

	// What the client sends is dropped. Reading finds out that it is gone and handles its pongs.
	ws.SetReadDeadline(time.Now().Add(b.pongWait))
	ws.SetPongHandler(func(string) error {
		return ws.SetReadDeadline(time.Now().Add(b.pongWait))
	})
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			if _, _, err := ws.NextReader(); err != nil {
				return
			}
			ws.SetReadDeadline(time.Now().Add(b.pongWait))
		}
	}()

	ticker := time.NewTicker(b.pingInterval)
	defer ticker.Stop()
	for {
		select {
		case msg := <-sub.ch:
			data, err := json.Marshal(msg)
			if err != nil {
				return err
			}
			ws.SetWriteDeadline(time.Now().Add(b.writeWait))
			if err := ws.WriteMessage(websocket.TextMessage, data); err != nil {
				return err
			}
		case <-ticker.C:
			ws.SetWriteDeadline(time.Now().Add(b.writeWait))
			if err := ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return err
			}
		case <-sub.done:
			<-hungUp // our deferred Close must not overtake the close frame
			return fmt.Errorf("redis: subscriber of %q closed: %s", channel, sub.reason)
		case <-readDone:
			return nil
		case <-c.Done():
			return nil
		}
	}
}

func newMessage(channel string, payload any) *BroadcastMessage {
	return &BroadcastMessage{Channel: channel, Timestamp: time.Now().UnixMilli(), Payload: payload}
}

// Pub sends payload, as JSON, to the subscribers of the channel on all replicas.
func (b *Broadcast) Pub(ctx context.Context, channel string, payload any) error {
	data, err := json.Marshal(newMessage(channel, payload))
	if err != nil {
		return err
	}
	return b.rds.Publish(ctx, b.key, data).Err()
}

// Run receives the messages from Redis until ctx ends, and returns ctx.Err(). Subscriptions are
// accepted only while it runs. It is an error to run it twice at the same time.
//
// The algorithm is modelled in spec/Broadcast.tla: change the two together.
func (b *Broadcast) Run(ctx context.Context) error {
	b.mu.Lock()
	running := b.running
	b.running = true
	b.mu.Unlock()
	if running {
		return errors.New("redis: this Broadcast is running already")
	}
	defer func() {
		b.mu.Lock()
		b.running = false
		b.mu.Unlock()
	}()

	for {
		err := b.receive(ctx)
		started := b.isConfirmed()
		b.lose()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("broadcast %s: subscription lost, starting again: %v", b.key, err)
		if !started {
			select {
			case <-ctx.Done():
			case <-time.After(b.retryWait):
			}
		}
	}
}

// receive reads one subscription until it is lost, and returns why. It reads the connection
// itself because Channel of go-redis resubscribes without telling anyone.
//
// go-redis also reconnects inside ReceiveTimeout and Ping, sometimes without an error, so more
// than an error is a loss. The PubSub is not used again after one.
func (b *Broadcast) receive(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pubsub := b.rds.Subscribe(ctx, b.key)
	// A blocked read does not see ctx, only the close. Close may wait for a Ping that is dialing,
	// so nobody waits for it.
	context.AfterFunc(ctx, func() { pubsub.Close() })
	go b.ping(ctx, pubsub)

	for {
		reply, err := pubsub.ReceiveTimeout(ctx, b.redisTimeout)
		if err != nil { // a timeout too: the part of a reply that was read before it is gone
			return err
		}
		switch reply := reply.(type) {
		case *redis.Subscription:
			if b.isConfirmed() {
				return errors.New("go-redis has replaced the connection")
			}
			b.confirm()
		case *redis.Pong:
			if !b.isConfirmed() { // go-redis drops the error of a SUBSCRIBE that it could not send
				return errors.New("the connection is not subscribed")
			}
		case *redis.Message:
			message := &BroadcastMessage{}
			if err := json.Unmarshal([]byte(reply.Payload), message); err != nil {
				log.Printf("broadcast %s: message skipped: %v", b.key, err)
				continue
			}
			b.deliver(message)
		}
	}
}

// ping makes Redis answer more often than redisTimeout, so that only a dead connection is silent
// for that long. Its errors need no handling: ReceiveTimeout meets the same connection.
func (b *Broadcast) ping(ctx context.Context, pubsub *redis.PubSub) {
	ticker := time.NewTicker(b.redisPing)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pubsub.Ping(ctx)
		}
	}
}
