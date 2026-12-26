package growth

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/wordgate/qtoolkit/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrNoUserID is returned by Forget for an empty user id, which would match
// every anonymous row.
var ErrNoUserID = errors.New("growth: empty user id")

const (
	// An entry covers rows received this long after it: the hosts' clocks agree within it.
	forgottenSkew = time.Second
	// How long entries are kept. A row waits in a queue for minutes at most: a full queue
	// against a stalled database is empty after queueCap/batchSize write timeouts.
	forgottenKeep = 24 * time.Hour
)

// At READ COMMITTED a statement sees what was committed before it, not before its
// transaction, and locks only the rows it matches.
var readCommitted = &sql.TxOptions{Isolation: sql.LevelReadCommitted}

// Forget erases a user's events, the anonymous events of browsers linked only to them,
// and their links, in every scope. A browser shared with another user keeps its anonymous
// events and that user's events. It returns the number of events it deleted.
//
// Once it has returned without an error, no process brings the data back: an event received
// up to a second after the call began is erased too, a later one is recorded as usual. After
// an error (the database, ctx, a deadlock with a write) call it again.
func Forget(ctx context.Context, userID string) (int64, error) {
	if userID == "" {
		return 0, ErrNoUserID
	}
	if err := Close(ctx); err != nil { // so that links queued here are known
		return 0, err
	}
	if err := enterForgotten(ctx, userID); err != nil {
		return 0, err
	}
	return deleteForgotten(ctx, userID)
}

// enterForgotten tells every writer, in one transaction, what to delete from now on: the
// user, and the browsers linked to this user and to no one else, whose anonymous events
// are the user's. A repeat also moves the time of the browsers that earlier calls entered:
// their links may be gone.
func enterForgotten(ctx context.Context, userID string) error {
	at := time.Now()
	return db.Get().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		upsert := clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"at"})}
		if err := tx.Clauses(upsert).Create(&forgottenRow{UserID: userID, At: at}).Error; err != nil {
			return err
		}
		var anons []string
		own := tx.Model(&linkRow{}).Select("anon_id").Where("user_id = ?", userID)
		shared := tx.Model(&linkRow{}).Select("anon_id").Where("user_id <> ?", userID)
		if err := tx.Model(&linkRow{}).Distinct("anon_id").
			Where("anon_id <> '' AND anon_id IN (?) AND anon_id NOT IN (?)", own, shared).
			Pluck("anon_id", &anons).Error; err != nil {
			return err
		}
		var earlier []string
		if err := tx.Model(&forgottenRow{}).Where("user_id = ? AND anon_id <> ''", userID).
			Pluck("anon_id", &earlier).Error; err != nil {
			return err
		}
		for _, anon := range earlier {
			// One by one with a parameter: the two tables may differ in collation.
			var others int64
			if err := tx.Model(&linkRow{}).Where("anon_id = ? AND user_id <> ?", anon, userID).
				Count(&others).Error; err != nil {
				return err
			}
			if others == 0 {
				anons = append(anons, anon)
			}
		}
		if len(anons) == 0 {
			return nil
		}
		entries := make([]forgottenRow, len(anons))
		for i, anon := range anons {
			entries[i] = forgottenRow{UserID: userID, AnonID: anon, At: at}
		}
		return tx.Clauses(upsert).Create(&entries).Error
	}, readCommitted)
}

// deleteForgotten deletes what the user's entries cover and returns the number of events.
// It reads the entries back instead of using the links: after a failed call a writer may
// have removed the links, and only the entries still name the browsers.
func deleteForgotten(ctx context.Context, userID string) (deleted int64, err error) {
	err = db.Get().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var entries []forgottenRow
		if err := tx.Where("user_id = ?", userID).Find(&entries).Error; err != nil {
			return err
		}
		deleted, err = deleteCovered(tx, entries)
		return err
	}, readCommitted)
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

// deleteCovered deletes the rows the entries cover and returns the number of events.
// SQL compares the ids, because the collation decides which are equal. Some collations take
// a blank id for the empty one, which every event without a user has: hence the user_id check.
func deleteCovered(tx *gorm.DB, entries []forgottenRow) (int64, error) {
	var deleted int64
	for _, e := range entries {
		until := e.At.Add(forgottenSkew)
		events := tx.Where("anon_id = ? AND user_id = '' AND received_at <= ?", e.AnonID, until)
		if e.AnonID == "" {
			events = tx.Where("user_id = ? AND user_id <> '' AND received_at <= ?", e.UserID, until)
		}
		res := events.Delete(&eventRow{})
		if res.Error != nil {
			return 0, res.Error
		}
		deleted += res.RowsAffected
		if e.AnonID == "" {
			if err := tx.Where("user_id = ? AND created_at <= ?", e.UserID, until).Delete(&linkRow{}).Error; err != nil {
				return 0, err
			}
		}
	}
	return deleted, nil
}
