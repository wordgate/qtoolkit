package db

import (
	"bytes"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/spf13/viper"
	"gorm.io/gorm"
)

// reset forgets the handle and the last failure, so each test starts like a new process.
func reset() {
	if g := handle.Swap(nil); g != nil {
		if sqlDB, err := g.DB(); err == nil {
			sqlDB.Close()
		}
	}
	failure = nil
}

// setUp configures dsn for one test and restores the package's state after it.
func setUp(t *testing.T, dsn string) {
	connect, retry := connectTimeout, retryAfter
	reset()
	viper.Reset()
	viper.Set("database.dsn", dsn)
	t.Cleanup(func() {
		connectTimeout, retryAfter = connect, retry
		reset()
		viper.Reset()
	})
}

func testDSN(t *testing.T) *mysql.Config {
	dsn := os.Getenv("QTOOLKIT_TEST_DSN")
	if dsn == "" {
		t.Skip("QTOOLKIT_TEST_DSN is not set")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// get is Get with its panic as a value.
func get() (g *gorm.DB, panicked any) {
	defer func() { panicked = recover() }()
	return Get(), nil
}

func panicText(t *testing.T, panicked any) string {
	t.Helper()
	err, ok := panicked.(error)
	if !ok {
		t.Fatalf("want a panic with an error, got %#v", panicked)
	}
	return err.Error()
}

// proxy stands between Get and the database, to make outages.
type proxy struct {
	listener     net.Listener
	network, dst string

	mu      sync.Mutex
	refuse  bool
	stallAt []byte // the server never gets a packet with this in it, nor any later one
	conns   []net.Conn
}

// newProxy returns the proxy and the DSN that leads through it.
func newProxy(t *testing.T) (*proxy, string) {
	cfg := testDSN(t)
	p := &proxy{listener: listen(t), network: cfg.Net, dst: cfg.Addr}
	cfg.Net, cfg.Addr = "tcp", p.listener.Addr().String()
	go p.serve()
	t.Cleanup(p.close)
	return p, cfg.FormatDSN()
}

func listen(t *testing.T) net.Listener {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func (p *proxy) serve() {
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.refuse {
			client.Close()
		} else if server, err := net.Dial(p.network, p.dst); err != nil {
			client.Close()
		} else {
			p.conns = append(p.conns, client, server)
			go p.forward(server, client, p.stallAt)
			go func() { _, _ = io.Copy(client, server); client.Close() }()
		}
		p.mu.Unlock()
	}
}

func (p *proxy) forward(server, client net.Conn, stallAt []byte) {
	defer server.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := client.Read(buf)
		if err != nil {
			return
		}
		if stallAt != nil && bytes.Contains(buf[:n], stallAt) {
			_, _ = io.Copy(io.Discard, client)
			return
		}
		if _, err := server.Write(buf[:n]); err != nil {
			return
		}
	}
}

// stall makes connections from now on go silent at the packet that holds at.
func (p *proxy) stall(at string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stallAt = []byte(at)
}

// cut drops every connection and refuses new ones until open.
func (p *proxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refuse = true
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

func (p *proxy) open() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refuse = false
}

func (p *proxy) close() {
	p.listener.Close()
	p.cut()
}

// eventually polls until ok or the deadline.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

func selectOne(g *gorm.DB) bool {
	var n int
	return g.Raw("SELECT 1").Scan(&n).Error == nil && n == 1
}

func TestGetNamesTheMissingKey(t *testing.T) {
	setUp(t, "")
	_, panicked := get()
	if got := panicText(t, panicked); got != "database.dsn is required" {
		t.Errorf("panic: %q", got)
	}
}

func TestGetTriesAgainAfterAFailedStart(t *testing.T) {
	p, dsn := newProxy(t)
	setUp(t, dsn)
	retryAfter = 300 * time.Millisecond

	p.cut()
	_, first := get()
	if got := panicText(t, first); !strings.HasPrefix(got, "database: ") {
		t.Errorf("panic: %q", got)
	}
	p.open()
	// the failure holds for retryAfter
	if _, again := get(); again != first {
		t.Errorf("right after the failure: %v", again)
	}
	var g *gorm.DB
	eventually(t, "Get works again", func() bool {
		g, _ = get()
		return g != nil
	})
	if !selectOne(g) {
		t.Error("SELECT 1 failed")
	}
}

func TestOutageDoesNotQueueCallers(t *testing.T) {
	silent := listen(t) // the kernel accepts, nobody ever answers
	t.Cleanup(func() { silent.Close() })
	setUp(t, "user:pw@tcp("+silent.Addr().String()+")/db")
	// shorter than an attempt: the failure must be dated from its end
	connectTimeout, retryAfter = 200*time.Millisecond, 150*time.Millisecond

	panics := make(chan any, 20)
	for range cap(panics) {
		go func() {
			_, panicked := get()
			panics <- panicked
		}()
	}
	deadline := time.After(time.Second)
	for i := range cap(panics) {
		select {
		case panicked := <-panics:
			panicText(t, panicked)
		case <-deadline:
			// closing the listener ends the attempts, so no caller outlives the test
			silent.Close()
			for range cap(panics) - i {
				<-panics
			}
			t.Fatalf("%d of %d callers panicked within 1 s", i, cap(panics))
		}
	}
}

// gorm asks the server for its version after the ping: that has to end with the attempt too.
func TestAttemptEndsWhenTheServerStallsAfterThePing(t *testing.T) {
	p, dsn := newProxy(t)
	p.stall("SELECT VERSION()")
	setUp(t, dsn)
	connectTimeout = 500 * time.Millisecond

	done := make(chan any, 1)
	go func() {
		_, panicked := get()
		done <- panicked
	}()
	select {
	case panicked := <-done:
		if got := panicText(t, panicked); !strings.HasPrefix(got, "database: ") {
			t.Errorf("panic: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Error("Get still waits for the version")
		p.close()
		<-done
	}
}

func TestConnectTimeoutDoesNotStayOnTheHandle(t *testing.T) {
	for _, debug := range []bool{false, true} {
		setUp(t, testDSN(t).FormatDSN())
		viper.Set("database.debug", debug)
		connectTimeout = 300 * time.Millisecond
		g := Get()

		var slept int
		if err := g.Raw("SELECT SLEEP(0.5)").Row().Scan(&slept); err != nil || slept != 0 {
			t.Errorf("debug %v: a query longer than connectTimeout: %d %v", debug, slept, err)
		}
		if err := g.Transaction(func(tx *gorm.DB) error { return tx.Exec("DO SLEEP(0.5)").Error }); err != nil {
			t.Errorf("debug %v: a long transaction: %v", debug, err)
		}
		if _, err := g.DB(); err != nil {
			t.Errorf("debug %v: DB(): %v", debug, err)
		}
	}
}

// Guards and plugins live in the callbacks of the handle: there must never be a second one.
func TestHandleSurvivesAnOutage(t *testing.T) {
	p, dsn := newProxy(t)
	setUp(t, dsn)

	kept := Get()
	ran := 0
	if err := kept.Callback().Row().Before("gorm:row").Register("test:count", func(*gorm.DB) { ran++ }); err != nil {
		t.Fatal(err)
	}
	p.cut()
	if selectOne(kept) {
		t.Fatal("the outage did not reach the handle")
	}
	p.open()
	for name, g := range map[string]*gorm.DB{"a new Get": Get(), "the kept handle": kept} {
		eventually(t, name+" answers", func() bool { return selectOne(g) })
		before := ran
		if !selectOne(g) || ran != before+1 {
			t.Errorf("%s: the callback did not run", name)
		}
	}
}

func TestGetReturnsOneHandle(t *testing.T) {
	setUp(t, testDSN(t).FormatDSN())

	handles := make(chan *gorm.DB, 20)
	for range cap(handles) {
		go func() {
			g, _ := get()
			handles <- g
		}()
	}
	first := <-handles
	if first == nil {
		t.Error("no handle")
	}
	for range cap(handles) - 1 {
		if g := <-handles; g != first {
			t.Errorf("two handles: %p %p", first, g)
		}
	}
}

func TestPanicHoldsNoPassword(t *testing.T) {
	const password = "s3cret-pw-91"
	// without the @ the driver takes user and password for the network's name
	for name, dsn := range map[string]string{
		"no address":      "user:" + password + "/db",
		"unknown network": "user:" + password + "tcp(127.0.0.1:1)/db",
		"no slash":        "user:" + password + "@tcp(127.0.0.1:1)",
	} {
		t.Run(name, func(t *testing.T) {
			setUp(t, dsn)
			_, panicked := get()
			got := panicText(t, panicked)
			if !strings.HasPrefix(got, "database: ") || strings.Contains(got, password) || strings.Contains(got, dsn) {
				t.Errorf("panic: %q", got)
			}
		})
	}
	t.Run("wrong password", func(t *testing.T) {
		cfg := testDSN(t)
		cfg.Passwd = password
		setUp(t, cfg.FormatDSN())
		_, panicked := get()
		got := panicText(t, panicked)
		leaked := strings.Contains(got, password) || strings.Contains(got, cfg.FormatDSN())
		if !strings.HasPrefix(got, "database: ") || leaked {
			t.Errorf("panic: %q", got)
		}
	})
}

type withDefault struct {
	ID    uint64
	Name  string
	State string `gorm:"size:20;default:concat('n','ew')"` // gorm copies a literal default itself
}

// gorm reads defaults back only when it knows the server is a MariaDB that can return them.
func TestCreateReadsBackDefaults(t *testing.T) {
	setUp(t, testDSN(t).FormatDSN())
	g := Get()
	if err := g.AutoMigrate(&withDefault{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Migrator().DropTable(&withDefault{}) })

	row := withDefault{Name: "a"}
	if err := g.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.State != "new" {
		t.Errorf("state after Create: %q", row.State)
	}
}
