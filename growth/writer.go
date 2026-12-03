package growth

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wordgate/qtoolkit/db"
	"gorm.io/gorm/clause"
)

const (
	queueCap      = 10000
	batchSize     = 100
	flushInterval = 2 * time.Second
	seenCap       = 10000
)

var (
	queue     = make(chan eventRow, queueCap)
	flushReq  = make(chan chan struct{})
	startOnce sync.Once
	dropped   atomic.Int64

	seenMu sync.Mutex
	seen   = map[[2]string]struct{}{} // (anon, user) pairs already linked
)

// Track records an event from the server. It never blocks: when the queue is
// full the event is dropped and false is returned. Unknown event names are
// rejected. At defaults to now and is stored as given (backfills keep their time).
func Track(ctx context.Context, e Event) bool {
	if !eventRegistered(e.Name) {
		return false
	}
	now := time.Now()
	if e.At.IsZero() {
		e.At = now
	}
	return enqueue(toRow(&e, now))
}

func enqueue(r eventRow) bool {
	startOnce.Do(func() { go run() })
	select {
	case queue <- r:
		return true
	default:
		if dropped.Add(1)%1000 == 1 {
			slog.Warn("growth: queue full, dropping events", "dropped", dropped.Load())
		}
		return false
	}
}

// run is the single writer goroutine; a panic in one pass is logged and the loop restarts.
func run() {
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("growth: writer panic", "panic", r)
				}
			}()
			loop()
		}()
	}
}

func loop() {
	batch := make([]eventRow, 0, batchSize)
	tick := time.NewTicker(flushInterval)
	defer tick.Stop()
	write := func() {
		if len(batch) > 0 {
			writeBatch(batch)
			batch = batch[:0]
		}
	}
	for {
		select {
		case r := <-queue:
			batch = append(batch, r)
			if len(batch) == batchSize {
				write()
			}
		case <-tick.C:
			write()
		case ack := <-flushReq:
			for drained := false; !drained; {
				select {
				case r := <-queue:
					batch = append(batch, r)
					if len(batch) == batchSize {
						write()
					}
				default:
					drained = true
				}
			}
			write()
			close(ack)
		}
	}
}

// writeBatch inserts events and their anon→user links. Duplicate eids and links
// are ignored. A failure drops the batch with one log line: analytics never
// affects the product.
func writeBatch(rows []eventRow) {
	g := db.Get()
	if g == nil {
		slog.Warn("growth: database unavailable, dropping events", "count", len(rows), "err", db.GetError())
		return
	}
	if err := g.Clauses(clause.Insert{Modifier: "IGNORE"}).CreateInBatches(rows, batchSize).Error; err != nil {
		slog.Warn("growth: write failed, dropping events", "count", len(rows), "err", err)
		return
	}
	var links []linkRow
	seenMu.Lock()
	for i := range rows {
		r := &rows[i]
		if r.AnonID == "" || r.UserID == "" {
			continue
		}
		k := [2]string{r.AnonID, r.UserID}
		if _, ok := seen[k]; ok {
			continue
		}
		if len(seen) >= seenCap {
			seen = map[[2]string]struct{}{}
		}
		seen[k] = struct{}{}
		links = append(links, linkRow{AnonID: r.AnonID, UserID: r.UserID, Scope: r.Scope, CreatedAt: r.ReceivedAt})
	}
	seenMu.Unlock()
	if len(links) > 0 {
		if err := db.Get().Clauses(clause.Insert{Modifier: "IGNORE"}).Create(&links).Error; err != nil {
			slog.Warn("growth: link write failed", "count", len(links), "err", err)
			seenMu.Lock()
			for _, l := range links {
				delete(seen, [2]string{l.AnonID, l.UserID})
			}
			seenMu.Unlock()
		}
	}
}

// Close writes everything queued so far. Call it from the application's
// shutdown path; Track still works afterwards.
func Close(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	startOnce.Do(func() { go run() })
	ack := make(chan struct{})
	select {
	case flushReq <- ack:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ack:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func resetSeen() {
	seenMu.Lock()
	seen = map[[2]string]struct{}{}
	seenMu.Unlock()
}
