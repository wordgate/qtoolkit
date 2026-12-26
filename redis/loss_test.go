package redis

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	goredis "github.com/redis/go-redis/v9"
)

// fakeRedis speaks enough RESP2 for a subscription and misbehaves on demand.
type fakeRedis struct {
	t  *testing.T
	ln net.Listener

	mu    sync.Mutex
	conns map[net.Conn]*fakeConn
	deaf  int // so many of the next connections get no answer to SUBSCRIBE
	dials int
	pings int // answered ones
}

type fakeConn struct {
	subscribed, deaf bool
	silent           bool // answers nothing, but the connection stays open
}

func startFakeRedis(t *testing.T, deaf int) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeRedis{t: t, ln: ln, conns: map[net.Conn]*fakeConn{}, deaf: deaf}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.dials++
			f.conns[c] = &fakeConn{deaf: f.deaf > 0}
			f.deaf = max(f.deaf-1, 0)
			f.mu.Unlock()
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close(); f.cut() })
	return f
}

func (f *fakeRedis) serve(c net.Conn) {
	defer func() {
		c.Close()
		f.mu.Lock()
		delete(f.conns, c)
		f.mu.Unlock()
	}()
	r := bufio.NewReader(c)
	for {
		args, err := readCommand(r)
		if err != nil {
			return
		}
		f.mu.Lock()
		if conn := f.conns[c]; conn != nil && !conn.silent {
			switch name := strings.ToLower(args[0]); {
			case name == "subscribe" && conn.deaf:
			case name == "subscribe":
				conn.subscribed = true
				io.WriteString(c, resp("subscribe", args[1])+":1\r\n")
			case name == "ping" && conn.subscribed:
				f.pings++
				io.WriteString(c, "*2\r\n$4\r\npong\r\n$0\r\n\r\n")
			case name == "ping":
				f.pings++
				io.WriteString(c, "+PONG\r\n")
			default: // HELLO too: go-redis falls back to RESP2
				io.WriteString(c, "-ERR unknown command\r\n")
			}
		}
		f.mu.Unlock()
	}
}

func readCommand(r *bufio.Reader) ([]string, error) {
	length := func() (int, error) {
		line, err := r.ReadString('\n')
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSpace(line[1:]))
	}
	n, err := length()
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := range args {
		size, err := length()
		if err != nil {
			return nil, err
		}
		buf := make([]byte, size+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:size])
	}
	return args, nil
}

// resp starts an array of three with two strings; the caller adds the third element.
func resp(a, b string) string {
	return fmt.Sprintf("*3\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(a), a, len(b), b)
}

func respMessage(key string, payload any) string {
	data := fmt.Sprintf(`{"channel":"room","timestamp":1,"payload":%v}`, payload)
	return resp("message", key) + fmt.Sprintf("$%d\r\n%s\r\n", len(data), data)
}

// send writes raw to every subscribed connection that is not silent.
func (f *fakeRedis) send(raw string, silence bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c, conn := range f.conns {
		if conn.subscribed && !conn.silent {
			io.WriteString(c, raw)
			conn.silent = silence
		}
	}
}

// cut closes every connection.
func (f *fakeRedis) cut() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c := range f.conns {
		c.Close()
		delete(f.conns, c)
	}
}

func (f *fakeRedis) count() (dials, pings int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials, f.pings
}

// broadcast makes a Broadcast on f with short intervals.
func (f *fakeRedis) broadcast(opts ...BroadcastOption) *Broadcast {
	f.t.Helper()
	useMiniredis(f.t) // NewBroadcast needs a configured client; b gets its own below
	b := NewBroadcast("loss", opts...)
	b.rds = goredis.NewClient(&goredis.Options{Addr: f.ln.Addr().String()})
	f.t.Cleanup(func() { b.rds.Close() })
	b.redisPing = 100 * time.Millisecond
	b.redisTimeout = 500 * time.Millisecond
	b.retryWait = 10 * time.Millisecond
	return b
}

// subscribed dials the room until it is accepted and returns the connection, registered.
func subscribed(t *testing.T, b *Broadcast, url string) *websocket.Conn {
	t.Helper()
	before := b.SubscriberCount("room")
	var conn *websocket.Conn
	eventually(t, 5*time.Second, "subscription accepted", func() bool {
		c, resp, err := websocket.DefaultDialer.Dial(url, nil)
		if err != nil {
			if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("dial: %v", err)
			}
			return false
		}
		conn = c
		return true
	})
	t.Cleanup(func() { conn.Close() })
	eventually(t, 2*time.Second, "subscriber registered", func() bool { return b.SubscriberCount("room") > before })
	return conn
}

func wantClose(t *testing.T, conn *websocket.Conn, code int, within time.Duration) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(within))
	if _, data, err := conn.ReadMessage(); !websocket.IsCloseError(err, code) {
		t.Fatalf("read %q, %v; want close code %d within %v", data, err, code, within)
	}
}

func TestNoSubscriptionBeforeRedisConfirms(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("no-run")
	gin.SetMode(gin.TestMode)
	r := gin.New()
	errs := make(chan error, 1)
	r.GET("/", func(c *gin.Context) { errs <- b.WsSubChannel(c, "room") })
	srv := httptest.NewServer(r)
	defer srv.Close()

	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err == nil {
		conn.Close()
		t.Fatal("the WebSocket was accepted although nothing is subscribed to Redis")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("response = %v, want 503", resp)
	}
	if err := <-errs; err == nil {
		t.Error("WsSubChannel returned no error")
	}
	if n := b.SubscriberCount("room"); n != 0 {
		t.Errorf("SubscriberCount = %d, want 0", n)
	}
}

// The origin check runs between the first look at the flag and the registration.
func TestLossDuringTheUpgradeCloses(t *testing.T) {
	useMiniredis(t)
	var b *Broadcast
	b = NewBroadcast("upgrade", WithCheckOrigin(func(*http.Request) bool { b.lose(); return true }))
	b.confirm()
	conn := dial(t, wsServer(t, b)("room"))
	wantClose(t, conn, websocket.CloseServiceRestart, 2*time.Second)
	if n := b.SubscriberCount("room"); n != 0 {
		t.Errorf("SubscriberCount = %d, want 0", n)
	}
}

func TestKilledConnectionClosesSubscribers(t *testing.T) {
	addr := os.Getenv("QTOOLKIT_TEST_REDIS")
	if addr == "" {
		t.Skip("QTOOLKIT_TEST_REDIS is not set")
	}
	useMiniredis(t)
	b := NewBroadcast("killed")
	b.rds = goredis.NewClient(&goredis.Options{Addr: addr})
	defer b.rds.Close()
	defer startRun(t, b)()
	url := wsServer(t, b)("room")

	var conns []*websocket.Conn
	for range 5 {
		conns = append(conns, subscribed(t, b, url))
	}
	if n, err := b.rds.ClientKillByFilter(context.Background(), "TYPE", "pubsub").Result(); n == 0 || err != nil {
		t.Fatalf("CLIENT KILL = %d, %v", n, err)
	}
	for _, conn := range conns {
		wantClose(t, conn, websocket.CloseServiceRestart, 3*time.Second)
	}

	conn := subscribed(t, b, url)
	if err := b.Pub(context.Background(), "room", "again"); err != nil {
		t.Fatalf("Pub: %v", err)
	}
	if got := readPayload(t, conn); got != "again" {
		t.Errorf("after the reconnect got %v", got)
	}
}

func TestHalfOpenConnectionIsFound(t *testing.T) {
	f := startFakeRedis(t, 0)
	b := f.broadcast()
	startRun(t, b)
	url := wsServer(t, b)("room")
	conn := subscribed(t, b, url)

	// Idle for more than two timeouts: the pings keep a healthy connection.
	_, before := f.count()
	eventually(t, 5*time.Second, "answered pings", func() bool { _, pings := f.count(); return pings >= before+12 })
	if dials, _ := f.count(); dials != 1 || b.SubscriberCount("room") != 1 {
		t.Fatalf("a healthy connection was given up: %d dials, %d subscribers", dials, b.SubscriberCount("room"))
	}

	f.send("", true)
	// One second more than the design's limit, for a loaded machine.
	wantClose(t, conn, websocket.CloseServiceRestart, b.redisPing+b.redisTimeout+time.Second)

	conn = subscribed(t, b, url)
	f.send(respMessage(b.key, 1), false)
	if got := readPayload(t, conn); got != 1.0 {
		t.Errorf("after the reconnect got %v", got)
	}
}

// The connection lives on, but the part of the message that was read before the timeout is gone.
func TestReplyCutOffIsALoss(t *testing.T) {
	f := startFakeRedis(t, 0)
	b := f.broadcast()
	startRun(t, b)
	url := wsServer(t, b)("room")
	conn := subscribed(t, b, url)

	// Cut between two elements: the rest reads as two pongs, so no later error shows the loss.
	msg := respMessage(b.key, 1)
	half := strings.Index(msg, "message\r\n") + len("message\r\n")
	f.send(msg[:half], true)
	rest := time.AfterFunc(b.redisTimeout*3/2, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for c, conn := range f.conns {
			if conn.silent {
				conn.silent = false
				io.WriteString(c, msg[half:])
			}
		}
	})
	defer rest.Stop()
	wantClose(t, conn, websocket.CloseServiceRestart, 3*time.Second)

	conn = subscribed(t, b, url)
	f.send(respMessage(b.key, 2), false)
	if got := readPayload(t, conn); got != 2.0 {
		t.Errorf("after the reconnect got %v", got)
	}
}

// go-redis can replace the connection without an error; the second reply is all that shows it.
func TestSecondSubscriptionReplyIsALoss(t *testing.T) {
	f := startFakeRedis(t, 0)
	b := f.broadcast()
	startRun(t, b)
	conn := subscribed(t, b, wsServer(t, b)("room"))

	f.send(resp("subscribe", b.key)+":1\r\n", false)
	wantClose(t, conn, websocket.CloseServiceRestart, 2*time.Second)
	eventually(t, 2*time.Second, "a new connection", func() bool { dials, _ := f.count(); return dials > 1 })
	eventually(t, 2*time.Second, "confirmed again", b.isConfirmed)
}

func TestPongWithoutSubscriptionStartsAgain(t *testing.T) {
	f := startFakeRedis(t, 1)
	b := f.broadcast()
	startRun(t, b)
	if dials, _ := f.count(); dials < 2 {
		t.Errorf("%d connections, want a second one", dials)
	}
}

// 200 clients register while the connection to Redis is cut again and again; a refused one tries
// again. A client that has read its frame gets every later message without a gap, or is closed.
func TestNobodyRegistersDuringALoss(t *testing.T) {
	const registrations, losses = 200, 150
	f := startFakeRedis(t, 0)
	b := f.broadcast(WithSubscribedFrame("subscribed"), WithSubscriberBuffer(1000))
	startRun(t, b)
	url := wsServer(t, b)("room")

	var published, refused, closed, current atomic.Int64
	var last atomic.Int64 // the losses are over: a client that has this message or a later one is done
	last.Store(1 << 60)
	client := func() {
		var conn *websocket.Conn
		for conn == nil {
			c, resp, err := websocket.DefaultDialer.Dial(url, nil)
			if err != nil {
				if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
					t.Errorf("dial: %v", err)
					return
				}
				refused.Add(1)
				time.Sleep(time.Millisecond)
			}
			conn = c
		}
		defer conn.Close()
		next := int64(0) // the latest number that the next message may have
		for {
			conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			var m BroadcastMessage
			if err := conn.ReadJSON(&m); err != nil {
				if !websocket.IsCloseError(err, websocket.CloseServiceRestart) {
					t.Errorf("read: %v", err)
				}
				closed.Add(1)
				return
			}
			if m.Payload == "subscribed" {
				next = published.Load() + 1
				continue
			}
			n := int64(m.Payload.(float64))
			if next == 0 || n > next {
				t.Errorf("got message %d, want %d at the latest: a gap, or no frame before it", n, next)
				return
			}
			next = n + 1
			if n >= last.Load() {
				current.Add(1)
				return
			}
		}
	}

	var clients, publisher sync.WaitGroup
	stop := make(chan struct{})
	publisher.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				f.send(respMessage(b.key, published.Add(1)), false)
			}
		}
	})
	slots := make(chan struct{}, 20)
	go func() {
		for closed.Load() < losses && !t.Failed() {
			if b.SubscriberCount("room") > 0 { // so that every cut hits somebody
				f.cut()
			}
			time.Sleep(time.Millisecond)
		}
		last.Store(published.Load() + 1)
	}()
	for range registrations {
		slots <- struct{}{}
		clients.Go(func() {
			defer func() { <-slots }()
			client()
		})
	}
	clients.Wait()
	close(stop)
	publisher.Wait()
	t.Logf("refused %d, closed %d, got the last message %d", refused.Load(), closed.Load(), current.Load())
	if sum := closed.Load() + current.Load(); sum != registrations || current.Load() == 0 {
		t.Errorf("%d of %d clients accounted for, %d got the last message", sum, registrations, current.Load())
	}
}

// Whoever registers while the subscribers are being closed must not be left behind.
func TestLossLeavesNobodyRegistered(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("nobody")
	var clients sync.WaitGroup
	stop := make(chan struct{})
	defer clients.Wait()
	defer close(stop)
	for range 8 {
		clients.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					b.subscribe("room", func(int, string) {})
				}
			}
		})
	}
	for round := range 2000 {
		b.confirm()
		for b.SubscriberCount("room") == 0 {
			runtime.Gosched()
		}
		b.lose()
		if n := b.SubscriberCount("room"); n != 0 {
			t.Fatalf("round %d: %d subscribers are registered after a loss", round, n)
		}
	}
}

func TestRunEndClosesSubscribers(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("end")
	stop := startRun(t, b)
	url := wsServer(t, b)("room")
	conns := []*websocket.Conn{subscribed(t, b, url), subscribed(t, b, url), subscribed(t, b, url)}

	stop()
	for _, conn := range conns {
		wantClose(t, conn, websocket.CloseServiceRestart, 2*time.Second)
	}
	conn, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err == nil {
		conn.Close()
		t.Fatal("a subscription was accepted after Run ended")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("response after Run ended = %v, want 503", resp)
	}
}

func TestOldSecondsAreRefused(t *testing.T) {
	mr := useMiniredis(t)
	ctx := context.Background()
	for _, ttl := range []time.Duration{60, -time.Second} {
		if err := CacheSet(ctx, "k", 1, ttl); err == nil {
			t.Errorf("CacheSet with a ttl of %v returned no error", ttl)
		}
		if mr.Exists("k") {
			t.Errorf("CacheSet with a ttl of %v stored the value", ttl)
			mr.Del("k")
		}
	}
	if err := CacheSet(ctx, "k", 1, time.Minute); err != nil {
		t.Fatalf("CacheSet: %v", err)
	}
	var got int
	if _, err := CacheGetEx(ctx, "k", &got, 60); err == nil {
		t.Error("CacheGetEx with a ttl of 60 ns returned no error")
	}
	if ttl := mr.TTL("k"); ttl != time.Minute {
		t.Errorf("ttl after the refused CacheGetEx = %v, want 1m", ttl)
	}
}
