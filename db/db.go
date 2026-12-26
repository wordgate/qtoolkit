package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/spf13/viper"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// Connection-pool defaults, applied via the standard database/sql knobs.
//
// These are the effective values when a field is left unset in config. They are
// tuned for low-traffic services, where the dominant risk is not connection
// exhaustion but a connection sitting idle long enough to be killed server-side
// (MySQL wait_timeout / a proxy idle-cutoff) and then stalling for seconds — or
// failing with "invalid connection" — when reused.
//
//	knob              database/sql   qtoolkit   why
//	────────────────  ─────────────  ─────────  ───────────────────────────────
//	MaxOpenConns      0 (unlimited)  0          unchanged: low traffic won't
//	                                            spike, so a cap stays opt-in.
//	MaxIdleConns      2              5          a small warm pool; low concurrency
//	                                            does not need many idle conns, and
//	                                            fewer idle conns waste fewer of
//	                                            MySQL's connection slots.
//	ConnMaxLifetime   0 (forever)    1h         backstop: recycle a connection by
//	                                            age regardless of use.
//	ConnMaxIdleTime   0 (no timeout) 5m         the key fix: reap idle connections
//	                                            during the long quiet gaps of a
//	                                            low-traffic service, so we never
//	                                            reuse one the server already
//	                                            dropped.
//
// A default of 0 means "do not call the setter" — database/sql keeps its own
// behavior for that knob.
const (
	defaultMaxOpenConns    = 0
	defaultMaxIdleConns    = 5
	defaultConnMaxLifetime = time.Hour
	defaultConnMaxIdleTime = 5 * time.Minute
)

// config is database.* as read from viper
type config struct {
	DSN   string // MySQL DSN connection string
	Debug bool   // Enable debug mode

	// Connection pool tuning (all optional; <= 0 means "use default").
	MaxOpenConns    int // 0 = unlimited (default)
	MaxIdleConns    int // defaults to defaultMaxIdleConns
	ConnMaxLifetime int // seconds; defaults to defaultConnMaxLifetime
	ConnMaxIdleTime int // seconds; 0 = no idle timeout (default)
}

// poolSettings holds the effective pool parameters after defaults are applied.
type poolSettings struct {
	maxOpen     int
	maxIdle     int
	maxLifetime time.Duration
	maxIdleTime time.Duration
}

// resolvePool computes the effective connection-pool settings from cfg,
// applying the defaults above where a field is unset (<= 0). Kept pure
// (no *sql.DB) so the defaults are unit-testable without a live database.
func resolvePool(cfg *config) poolSettings {
	p := poolSettings{
		maxOpen:     defaultMaxOpenConns,
		maxIdle:     defaultMaxIdleConns,
		maxLifetime: defaultConnMaxLifetime,
		maxIdleTime: defaultConnMaxIdleTime,
	}
	if cfg.MaxOpenConns > 0 {
		p.maxOpen = cfg.MaxOpenConns
	}
	if cfg.MaxIdleConns > 0 {
		p.maxIdle = cfg.MaxIdleConns
	}
	if cfg.ConnMaxLifetime > 0 {
		p.maxLifetime = time.Duration(cfg.ConnMaxLifetime) * time.Second
	}
	if cfg.ConnMaxIdleTime > 0 {
		p.maxIdleTime = time.Duration(cfg.ConnMaxIdleTime) * time.Second
	}
	return p
}

var (
	// Variables so that tests can shorten them.
	connectTimeout = 5 * time.Second // the longest an attempt to connect may take
	retryAfter     = time.Second     // how long a failed attempt answers every Get

	handle atomic.Pointer[gorm.DB] // set once, read without the lock

	mu       sync.Mutex // one attempt at a time; guards failure and failedAt
	failure  error
	failedAt time.Time
)

// loadConfig reads database.* from viper.
func loadConfig() (*config, error) {
	cfg := &config{
		DSN:             viper.GetString("database.dsn"),
		Debug:           viper.GetBool("database.debug"),
		MaxOpenConns:    viper.GetInt("database.max_open_conns"),
		MaxIdleConns:    viper.GetInt("database.max_idle_conns"),
		ConnMaxLifetime: viper.GetInt("database.conn_max_lifetime_seconds"),
		ConnMaxIdleTime: viper.GetInt("database.conn_max_idle_time_seconds"),
	}
	if cfg.DSN == "" {
		return nil, errors.New("database.dsn is required")
	}
	return cfg, nil
}

// Get returns the database handle, connecting on the first call. There is one handle
// for the life of the process, and it reconnects by itself: what is registered on it,
// such as tenant.Guard, stays in force.
//
// Get panics with an error when database.dsn is missing or the server does not answer.
// A failure is not kept: a call that comes retryAfter later tries again.
func Get() *gorm.DB {
	if g := handle.Load(); g != nil {
		return g
	}
	mu.Lock()
	defer mu.Unlock()
	if g := handle.Load(); g != nil {
		return g
	}
	// during an outage, callers must not line up behind one dial after another
	if failure != nil && time.Since(failedAt) < retryAfter {
		panic(failure)
	}
	cfg, err := loadConfig()
	if err != nil {
		panic(err)
	}
	g, err := open(cfg)
	if err != nil {
		failure, failedAt = fmt.Errorf("database: %w", err), time.Now()
		panic(failure)
	}
	handle.Store(g)
	return g
}

// boundedPool makes the query for the server's version, which gorm.Open runs without a
// context, end with the attempt.
type boundedPool struct {
	*sql.DB
	ctx context.Context
}

func (p boundedPool) QueryRowContext(_ context.Context, query string, args ...any) *sql.Row {
	return p.DB.QueryRowContext(p.ctx, query, args...)
}

// open makes one attempt to connect, of connectTimeout at most. A readTimeout in the DSN
// would bound it too, but would also end every long query.
func open(cfg *config) (*gorm.DB, error) {
	// The driver's errors can quote a DSN that it cannot read, password included. Without
	// the "@" it takes user and password for the network's name, which the dial error quotes.
	if dsn, err := mysqldriver.ParseDSN(cfg.DSN); err != nil || strings.Contains(dsn.Net, ":") {
		return nil, errors.New("database.dsn is not a valid MySQL DSN")
	}
	sqlDB, err := sql.Open("mysql", cfg.DSN)
	if err != nil {
		return nil, err
	}
	p := resolvePool(cfg)
	if p.maxOpen > 0 {
		sqlDB.SetMaxOpenConns(p.maxOpen)
	}
	sqlDB.SetMaxIdleConns(p.maxIdle)
	sqlDB.SetConnMaxLifetime(p.maxLifetime)
	sqlDB.SetConnMaxIdleTime(p.maxIdleTime)

	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()
	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, err
	}
	dialector := mysql.New(mysql.Config{Conn: boundedPool{sqlDB, ctx}, DSN: cfg.DSN})
	g, err := gorm.Open(dialector, &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
		// "Duplicate entry '<value>'" becomes gorm.ErrDuplicatedKey
		TranslateError:       true,
		Logger:               newLogger(),
		DisableAutomaticPing: true, // done above, with the context
	})
	if err != nil {
		sqlDB.Close()
		return nil, err
	}
	// The attempt is over: from here on every statement has its own context.
	dialector.(*mysql.Dialector).Conn = sqlDB
	g.ConnPool, g.Statement.ConnPool = sqlDB, sqlDB
	if cfg.Debug {
		g = g.Debug()
	}
	return g, nil
}
