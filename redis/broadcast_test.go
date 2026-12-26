package redis

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/spf13/viper"
)

// useMiniredis starts a miniredis and points the package singleton client at it.
func useMiniredis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	mr := miniredis.RunT(t)

	clientOnce = sync.Once{}
	defaultClient = nil
	viper.Set("redis.addr", mr.Addr())
	viper.Set("redis.password", "")
	viper.Set("redis.db", 0)

	t.Cleanup(func() {
		if defaultClient != nil {
			defaultClient.Close()
		}
		clientOnce = sync.Once{}
		defaultClient = nil
	})
	return mr
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for: %s", timeout, what)
}

func dial(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	resp.Body.Close()
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestBroadcast_WebSocketEndToEnd(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("e2e")
	startRun(t, b)
	wsURL := wsServer(t, b)

	conn := dial(t, wsURL("room-1"))
	eventually(t, 2*time.Second, "subscriber registered", func() bool {
		return b.SubscriberCount("room-1") == 1
	})
	if n := b.SubscriberCount("other-room"); n != 0 {
		t.Errorf("SubscriberCount(other-room) = %d, want 0", n)
	}

	if err := b.Pub(context.Background(), "room-1", map[string]any{"text": "hello", "n": 7}); err != nil {
		t.Fatalf("Pub: %v", err)
	}

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	var got struct {
		Channel   string         `json:"channel"`
		Timestamp int64          `json:"timestamp"`
		Payload   map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal %q: %v", data, err)
	}
	if got.Channel != "room-1" {
		t.Errorf("channel = %q, want room-1", got.Channel)
	}
	if got.Payload["text"] != "hello" || got.Payload["n"] != float64(7) {
		t.Errorf("payload = %v", got.Payload)
	}
	if got.Timestamp == 0 {
		t.Error("timestamp not set")
	}
}

func TestBroadcast_CheckOrigin(t *testing.T) {
	useMiniredis(t)
	hdr := http.Header{"Origin": []string{"https://evil.example"}}

	// default: allow all
	open := NewBroadcast("origin-open")
	startRun(t, open)
	openURL := wsServer(t, open)
	conn, resp, err := websocket.DefaultDialer.Dial(openURL("room"), hdr)
	if err != nil {
		t.Fatalf("default CheckOrigin rejected a cross-origin handshake: %v", err)
	}
	resp.Body.Close()
	conn.Close()

	strict := NewBroadcast("origin-strict", WithCheckOrigin(func(r *http.Request) bool {
		return r.Header.Get("Origin") == "https://good.example"
	}))
	startRun(t, strict)
	strictURL := wsServer(t, strict)
	_, resp, err = websocket.DefaultDialer.Dial(strictURL("room"), hdr)
	if err == nil {
		t.Fatal("WithCheckOrigin did not reject a disallowed origin")
	}
	if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("rejected handshake status = %v, want 403", resp)
	}
	if n := strict.SubscriberCount("room"); n != 0 {
		t.Errorf("rejected handshake left %d subscribers", n)
	}
	conn, resp, err = websocket.DefaultDialer.Dial(strictURL("room"),
		http.Header{"Origin": []string{"https://good.example"}})
	if err != nil {
		t.Fatalf("allowed origin rejected: %v", err)
	}
	resp.Body.Close()
	conn.Close()
}

func TestBroadcast_ClientCloseCleansUpSubscription(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("close")
	startRun(t, b)
	wsURL := wsServer(t, b)

	for name, closeFn := range map[string]func(*websocket.Conn){
		"close frame": func(c *websocket.Conn) {
			c.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		},
		"abrupt tcp close": func(c *websocket.Conn) { c.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			conn := dial(t, wsURL("room"))
			eventually(t, 2*time.Second, "subscriber registered", func() bool {
				return b.SubscriberCount("room") == 1
			})
			closeFn(conn)
			eventually(t, 3*time.Second, "subscription cleaned up after client close", func() bool {
				return b.SubscriberCount("room") == 0
			})
		})
	}
}

// A peer that vanishes without closing (never answers pings) is reaped by the
// read deadline; a healthy peer that answers pings is kept past that deadline.
func TestBroadcast_PongKeepsAliveAndDeadPeerIsReaped(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("ping")
	b.pingInterval = 50 * time.Millisecond
	b.pongWait = 400 * time.Millisecond
	startRun(t, b)
	wsURL := wsServer(t, b)

	healthy := dial(t, wsURL("healthy"))
	go func() { // reading is what makes gorilla answer pings
		for {
			if _, _, err := healthy.ReadMessage(); err != nil {
				return
			}
		}
	}()
	dial(t, wsURL("dead")) // never reads => never pongs

	eventually(t, 2*time.Second, "both registered", func() bool {
		return b.SubscriberCount("healthy") == 1 && b.SubscriberCount("dead") == 1
	})
	eventually(t, 5*time.Second, "dead peer reaped by read deadline", func() bool {
		return b.SubscriberCount("dead") == 0
	})
	time.Sleep(3 * b.pongWait)
	if n := b.SubscriberCount("healthy"); n != 1 {
		t.Errorf("healthy peer dropped despite answering pings: SubscriberCount = %d", n)
	}
}

// With WithSubscribedFrame, the first frame on a new WebSocket is the given payload, and it
// is sent only after the subscription is registered: a Pub made after the client has read
// that frame always reaches the client. Without the option no such frame is sent.
func TestBroadcast_SubscribedFrame(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("hello", WithSubscribedFrame(map[string]any{"type": "subscribed"}))
	startRun(t, b)
	wsURL := wsServer(t, b)

	type frame struct {
		Channel string         `json:"channel"`
		Payload map[string]any `json:"payload"`
	}
	read := func(conn *websocket.Conn) frame {
		t.Helper()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ReadMessage: %v", err)
		}
		var f frame
		if err := json.Unmarshal(data, &f); err != nil {
			t.Fatalf("unmarshal %q: %v", data, err)
		}
		return f
	}

	for i := 0; i < 20; i++ {
		conn := dial(t, wsURL("box-1"))
		first := read(conn)
		if first.Channel != "box-1" || first.Payload["type"] != "subscribed" {
			t.Fatalf("first frame = %+v, want the subscribed frame on box-1", first)
		}
		if n := b.SubscriberCount("box-1"); n < 1 {
			t.Fatalf("subscribed frame arrived before registration: SubscriberCount = %d", n)
		}
		if err := b.Pub(context.Background(), "box-1", map[string]any{"type": "pull", "i": i}); err != nil {
			t.Fatalf("Pub: %v", err)
		}
		if got := read(conn); got.Payload["type"] != "pull" || got.Payload["i"] != float64(i) {
			t.Fatalf("after the subscribed frame got %+v, want pull %d", got, i)
		}
		conn.Close()
		eventually(t, 2*time.Second, "subscriber gone", func() bool { return b.SubscriberCount("box-1") == 0 })
	}

	plain := NewBroadcast("plain")
	startRun(t, plain)
	plainURL := wsServer(t, plain)
	conn := dial(t, plainURL("box-2"))
	eventually(t, 2*time.Second, "plain subscriber registered", func() bool { return plain.SubscriberCount("box-2") == 1 })
	if err := plain.Pub(context.Background(), "box-2", map[string]any{"type": "pull"}); err != nil {
		t.Fatalf("Pub: %v", err)
	}
	if got := read(conn); got.Payload["type"] != "pull" {
		t.Fatalf("without the option the first frame = %+v, want the published one", got)
	}
}

// startRun runs b.Run until the test ends or stop is called, and waits until Redis confirmed.
func startRun(t *testing.T, b *Broadcast) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Run = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	t.Cleanup(stop)
	eventually(t, 5*time.Second, "Redis confirmed the subscription", b.isConfirmed)
	return stop
}

// wsServer serves b.WsSubChannel at /ws/:channel.
func wsServer(t *testing.T, b *Broadcast) (wsURL func(channel string) string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/ws/:channel", func(c *gin.Context) { b.WsSubChannel(c, c.Param("channel")) })
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return func(channel string) string {
		return "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/" + channel
	}
}

func readPayload(t *testing.T, conn *websocket.Conn) any {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var m BroadcastMessage
	if err := conn.ReadJSON(&m); err != nil {
		t.Fatalf("read: %v", err)
	}
	return m.Payload
}

// A subscriber that never reads must not stall delivery to anyone else, and must be closed once
// its buffer is full.
func TestBroadcast_SlowConsumerDoesNotBlock(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("slow", WithSubscriberBuffer(4))
	// Without this the write deadline could close the stalled connection first on a loaded machine.
	b.writeWait = time.Hour
	startRun(t, b)
	wsURL := wsServer(t, b)

	slow := dial(t, wsURL("room")) // never reads
	fast := dial(t, wsURL("room"))
	eventually(t, 2*time.Second, "both subscribers registered", func() bool {
		return b.SubscriberCount("room") == 2
	})

	got := make(chan struct{}, 4096)
	go func() {
		for {
			if _, _, err := fast.ReadMessage(); err != nil {
				return
			}
			got <- struct{}{}
		}
	}()

	payload := strings.Repeat("x", 256*1024) // fills the TCP buffers of the slow one soon
	closedAt := -1
	for i := 0; closedAt < 0 || i < closedAt+5; i++ {
		if i == 600 {
			t.Fatalf("the slow subscriber is still there after %d messages", i)
		}
		if err := b.Pub(context.Background(), "room", payload); err != nil {
			t.Fatalf("Pub %d: %v", i, err)
		}
		select {
		case <-got:
		case <-time.After(15 * time.Second):
			t.Fatalf("the fast subscriber got no message %d", i)
		}
		if closedAt < 0 && b.SubscriberCount("room") == 1 {
			closedAt = i
		}
	}

	slow.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		_, _, err := slow.ReadMessage()
		if err == nil {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatalf("the slow connection was not closed: %v", err)
		}
		break
	}
}

// The full buffer closes only its own subscriber, with 1013.
func TestBroadcast_FullBufferClosesWith1013(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("full", WithSubscriberBuffer(1))
	b.confirm()
	codes := make(chan int, 2)
	hangUp := func(code int, _ string) { codes <- code }
	slow := b.subscribe("room", hangUp)
	fast := b.subscribe("room", hangUp)

	b.deliver(&BroadcastMessage{Channel: "room", Payload: 1})
	<-fast.ch
	b.deliver(&BroadcastMessage{Channel: "room", Payload: 2})

	select {
	case <-slow.done:
	default:
		t.Fatal("the subscriber with the full buffer is still open")
	}
	if code := <-codes; code != websocket.CloseTryAgainLater {
		t.Errorf("close code = %d, want 1013", code)
	}
	if n := b.SubscriberCount("room"); n != 1 || len(fast.ch) != 1 {
		t.Errorf("SubscriberCount = %d, buffered for the fast one %d; want 1 and 1", n, len(fast.ch))
	}
}

func TestBroadcast_NamespaceIsolation(t *testing.T) {
	useMiniredis(t)
	a1 := NewBroadcast("svc-a")
	a2 := NewBroadcast("svc-a") // a second replica
	other := NewBroadcast("svc-b")
	conns := map[*Broadcast]*websocket.Conn{}
	for _, b := range []*Broadcast{a1, a2, other} {
		startRun(t, b)
		conns[b] = dial(t, wsServer(t, b)("room"))
		eventually(t, 2*time.Second, "subscriber registered", func() bool { return b.SubscriberCount("room") == 1 })
	}

	if err := a1.Pub(context.Background(), "room", "from-a"); err != nil {
		t.Fatalf("Pub: %v", err)
	}
	if err := other.Pub(context.Background(), "room", "from-b"); err != nil {
		t.Fatalf("Pub: %v", err)
	}
	// from-b was published last: whoever is to miss from-a reads from-b first.
	for b, want := range map[*Broadcast]string{a1: "from-a", a2: "from-a", other: "from-b"} {
		if got := readPayload(t, conns[b]); got != want {
			t.Errorf("%s got %v, want %s", b.key, got, want)
		}
	}
	if a1.key != "broadcast:svc-a" {
		t.Errorf("key = %q: replicas of the last version listen on broadcast:svc-a", a1.key)
	}
}

func TestBroadcast_EmptyNamespacePanics(t *testing.T) {
	useMiniredis(t)
	defer func() {
		if recover() == nil {
			t.Error("NewBroadcast(\"\") did not panic")
		}
	}()
	NewBroadcast("")
}

func TestBroadcast_SubscriberBuffer(t *testing.T) {
	useMiniredis(t)
	for want, b := range map[int]*Broadcast{
		64: NewBroadcast("o"),
		3:  NewBroadcast("o", WithSubscriberBuffer(3)),
	} {
		b.confirm()
		if got := cap(b.subscribe("c", nil).ch); got != want {
			t.Errorf("buffer = %d, want %d", got, want)
		}
	}
}

// Delivery, registration, leaving and losses at the same time: no panic, no data race.
func TestBroadcast_ConcurrentDeliverAndUnsubscribe(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("race", WithSubscriberBuffer(1))
	b.confirm()

	deadline := time.Now().Add(300 * time.Millisecond)
	var wg sync.WaitGroup
	loop := func(n int, f func(i int)) {
		for i := range n {
			wg.Go(func() {
				for time.Now().Before(deadline) {
					f(i)
				}
			})
		}
	}
	loop(4, func(int) { b.deliver(&BroadcastMessage{Channel: "room", Payload: "x"}) })
	loop(1, func(int) { b.lose(); b.confirm() })
	loop(8, func(i int) {
		sub := b.subscribe("room", func(int, string) {})
		if sub == nil { // refused
			return
		}
		if i%2 == 0 {
			select {
			case <-sub.ch:
			case <-sub.done:
			case <-time.After(time.Millisecond):
			}
		}
		b.unsubscribe("room", sub)
		b.unsubscribe("room", sub) // again: no effect
	})
	wg.Wait()

	if n := b.SubscriberCount("room"); n != 0 || len(b.channels) != 0 {
		t.Errorf("after all left: %d subscribers, %d channels", n, len(b.channels))
	}
}

// The frame is in the buffer when the subscriber becomes visible to deliver.
func TestBroadcast_FrameIsQueuedAtRegistration(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("frame", WithSubscriberBuffer(1), WithSubscribedFrame("subscribed"))
	b.confirm()
	sub := b.subscribe("room", func(int, string) {})
	if len(sub.ch) != 1 {
		t.Fatalf("%d messages in the buffer after the registration, want the frame", len(sub.ch))
	}
	if m := <-sub.ch; m.Channel != "room" || m.Payload != "subscribed" {
		t.Errorf("first message = %+v, want the frame", m)
	}
}

func TestBroadcast_PubReturnsTheEncodingError(t *testing.T) {
	useMiniredis(t)
	if err := NewBroadcast("encode").Pub(context.Background(), "room", make(chan int)); err == nil {
		t.Error("Pub of a payload that JSON cannot hold returned no error")
	}
}

func TestBroadcast_BadMessageIsSkipped(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("bad")
	startRun(t, b)
	conn := dial(t, wsServer(t, b)("room"))
	eventually(t, 2*time.Second, "subscriber registered", func() bool { return b.SubscriberCount("room") == 1 })

	for _, bad := range []string{`no json`, `{"channel":"room","timestamp":"x","payload":"bad"}`} {
		if err := b.rds.Publish(context.Background(), b.key, bad).Err(); err != nil {
			t.Fatalf("Publish: %v", err)
		}
	}
	if err := b.Pub(context.Background(), "room", "good"); err != nil {
		t.Fatalf("Pub: %v", err)
	}
	if got := readPayload(t, conn); got != "good" {
		t.Errorf("got %v, want the message after the bad ones", got)
	}
}

func TestBroadcast_SecondRunIsAnError(t *testing.T) {
	useMiniredis(t)
	b := NewBroadcast("twice")
	stop := startRun(t, b)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := b.Run(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("second Run = %v, want an error at once", err)
	}
	if !b.isConfirmed() {
		t.Error("the second Run disturbed the first")
	}
	stop()
	startRun(t, b) // after the first has ended it may run again
}
