package growth

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wordgate/qtoolkit/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

const (
	queueCap      = 10000
	batchSize     = 100
	flushInterval = 2 * time.Second
)

var (
	queue     = make(chan eventRow, queueCap)
	flushReq  = make(chan chan struct{})
	startOnce sync.Once

	// A variable so that tests can shorten it.
	writeTimeout = 10 * time.Second // the longest one batch may take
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
	startOnce.Do(func() { go loop() })
	select {
	case queue <- r:
		return true
	default:
		if dropQueueFull.Add(1)%1000 == 1 {
			slog.Warn("growth: queue full, dropping events", "dropped", dropQueueFull.Load())
		}
		return false
	}
}

// loop is the single writer goroutine.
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
			// What is queued now, not until the queue is empty: under steady traffic and a slow
			// database it never is. Only this goroutine receives, so these receives do not block.
			for range len(queue) {
				batch = append(batch, <-queue)
				if len(batch) == batchSize {
					write()
				}
			}
			write()
			close(ack)
		}
	}
}

// writeBatch stores the rows in one transaction. A failure of any kind, a panic included,
// loses the batch with one log line and is counted: analytics never affects the product.
func writeBatch(rows []eventRow) {
	var failure any
	defer func() {
		if r := recover(); r != nil {
			failure = r
		}
		if failure != nil {
			dropWriteFailed.Add(int64(len(rows)))
			slog.Warn("growth: write failed, dropping events", "count", len(rows), "err", failure)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	// gorm's own line would repeat the failure with the whole statement.
	g := db.Get().Session(&gorm.Session{Context: ctx, Logger: logger.Discard})
	if err := g.Transaction(func(tx *gorm.DB) error { return writeRows(tx, rows) }, readCommitted); err != nil {
		failure = err
	}
}

// writeRows inserts events and their anon→user links, ignoring eids and links that are
// stored already, then deletes what belongs to forgotten users.
//
// The order matters. An entry of Forget that is committed before the read below is applied
// here; one committed later belongs to a Forget whose delete starts after these inserts and
// waits for them.
func writeRows(tx *gorm.DB, rows []eventRow) error {
	ignore := clause.Insert{Modifier: "IGNORE"}
	if err := tx.Clauses(ignore).Create(&rows).Error; err != nil {
		return err
	}
	var links []linkRow
	var users, anons []string // anons: of the rows without a user
	for _, r := range rows {
		switch {
		case r.UserID == "" && r.AnonID != "":
			anons = append(anons, r.AnonID)
		case r.UserID != "":
			users = append(users, r.UserID)
			if r.AnonID != "" {
				links = append(links, linkRow{AnonID: r.AnonID, UserID: r.UserID, Scope: r.Scope, CreatedAt: r.ReceivedAt})
			}
		}
	}
	// Sorted, so that two writers with the same links do not deadlock; the earliest of a pair stays.
	pair := func(a, b linkRow) int {
		return cmp.Or(strings.Compare(a.AnonID, b.AnonID), strings.Compare(a.UserID, b.UserID))
	}
	slices.SortStableFunc(links, pair)
	links = slices.CompactFunc(links, func(a, b linkRow) bool { return pair(a, b) == 0 })
	if len(links) > 0 {
		if err := tx.Clauses(ignore).Create(&links).Error; err != nil {
			return err
		}
	}
	var entries []forgottenRow
	if err := tx.Where("(user_id IN ? AND anon_id = '') OR (anon_id IN ? AND anon_id <> '')", users, anons).
		Find(&entries).Error; err != nil {
		return err
	}
	_, err := deleteCovered(tx, entries)
	return err
}

// Close writes everything queued so far; a batch that cannot be written is dropped and
// counted. Call it from the application's shutdown path, after the HTTP server and the
// workers have stopped: Track still works afterwards, but what it queues is lost at exit.
func Close(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	startOnce.Do(func() { go loop() })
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
